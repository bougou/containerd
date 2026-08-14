//go:build linux

/*
   Copyright The containerd Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package overlay

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"unsafe"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/log"
	"golang.org/x/sys/unix"
)

const (
	quotaSizeLabel = "containerd.io/snapshot/overlay.quota.size"
	backingFsDev   = "backingFsBlockDev"

	// ioctl(FS_IOC_FSGETXATTR / FS_IOC_FSSETXATTR), equivalent to
	// xfs_quota -x -c 'project -s -p <dir> <id>'.
	fsIocFsGetXAttr    = 0x801c581f
	fsIocFsSetXAttr    = 0x401c5820
	fsXFlagProjInherit = 0x00000200

	// quotactl(QCMD(Q_XSETQLIM, PRJQUOTA)), equivalent to
	// xfs_quota -x -c 'limit -p bsoft=<size>b bhard=<size>b <id>'.
	// Q_XSETQLIM is XQM_CMD(4) from linux/dqblk_xfs.h, not the 0x400004
	// value that some VFS quota headers historically documented.
	fsDquotVersion = 1
	fsProjQuota    = 1 << 1
	fsDqBSoft      = 1 << 2
	fsDqBHard      = 1 << 3
	qXSetQLim      = ('X' << 8) + 4
	prjQuota       = 2
	qXSetPQLim     = (qXSetQLim << 8) | prjQuota
)

var (
	lookupMount       = mount.Lookup
	setQuotaProjectID = setXFSProjectID
	setQuotaLimit     = setXFSProjectQuota
)

type fsxattr struct {
	Xflags     uint32
	Extsize    uint32
	Nextents   uint32
	Projid     uint32
	Cowextsize uint32
	Pad        [8]byte
}

// fsDiskQuota matches linux/dqblk_xfs.h fs_disk_quota.
type fsDiskQuota struct {
	Version      int8
	Flags        int8
	FieldMask    uint16
	ID           uint32
	BlkHardlimit uint64
	BlkSoftlimit uint64
	InoHardlimit uint64
	InoSoftlimit uint64
	Bcount       uint64
	Icount       uint64
	Itimer       int32
	Btimer       int32
	Iwarns       uint16
	Bwarns       uint16
	Padding2     int32
	RtbHardlimit uint64
	RtbSoftlimit uint64
	Rtbcount     uint64
	Rtbtimer     int32
	Rtbwarns     uint16
	Padding3     int16
	Padding4     [8]byte
}

func (o *snapshotter) applyQuota(ctx context.Context, dir, id string, kind snapshots.Kind, info snapshots.Info) error {
	if kind != snapshots.KindActive {
		return nil
	}

	sizeValue := info.Labels[quotaSizeLabel]
	if sizeValue == "" {
		return nil
	}
	size, err := strconv.ParseUint(sizeValue, 10, 64)
	if err != nil || size == 0 {
		log.G(ctx).WithField("size", sizeValue).Warn("skipping quota with invalid size")
		return nil
	}
	projectID, err := strconv.ParseUint(id, 10, 32)
	if err != nil || projectID == 0 {
		log.G(ctx).WithField("project_id", id).Warn("skipping quota with invalid project ID")
		return nil
	}

	mnt, err := lookupMount(dir)
	if err != nil {
		log.G(ctx).WithError(err).WithField("path", dir).Warn("failed to detect snapshot filesystem, skipping quota")
		return nil
	}
	if mnt.FSType != "xfs" {
		log.G(ctx).WithField("filesystem", mnt.FSType).Warn("skipping quota with unsupported filesystem")
		return nil
	}

	if err := setQuotaProjectID(dir, uint32(projectID)); err != nil {
		log.G(ctx).WithError(err).WithField("path", dir).Warn("failed to assign XFS project, skipping quota")
		return nil
	}
	if err := setQuotaLimit(dir, mnt.Source, o.root, uint32(projectID), size); err != nil {
		log.G(ctx).WithError(err).WithField("path", dir).Warn("failed to set XFS project quota")
		return nil
	}
	log.G(ctx).WithFields(log.Fields{
		"path":       dir,
		"project_id": projectID,
		"size":       size,
	}).Info("applied XFS project quota")
	return nil
}

// setXFSProjectID recursively assigns a project ID, matching `xfs_quota project -s`.
func setXFSProjectID(root string, projectID uint32) error {
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		return setXFSProjectIDAt(path, projectID, d.IsDir())
	})
}

func setXFSProjectIDAt(path string, projectID uint32, isDir bool) error {
	flags := unix.O_RDONLY | unix.O_CLOEXEC
	if isDir {
		flags |= unix.O_DIRECTORY
	}
	fd, err := unix.Open(path, flags, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer unix.Close(fd)

	var fsx fsxattr
	if err := ioctlPtr(fd, fsIocFsGetXAttr, unsafe.Pointer(&fsx)); err != nil {
		return fmt.Errorf("get projid for %s: %w", path, err)
	}
	fsx.Projid = projectID
	if isDir {
		fsx.Xflags |= fsXFlagProjInherit
	}
	if err := ioctlPtr(fd, fsIocFsSetXAttr, unsafe.Pointer(&fsx)); err != nil {
		return fmt.Errorf("set projid for %s: %w", path, err)
	}
	return nil
}

func setXFSProjectQuota(dir, source, root string, projectID uint32, size uint64) error {
	d := fsDiskQuota{
		Version:      fsDquotVersion,
		ID:           projectID,
		Flags:        fsProjQuota,
		FieldMask:    fsDqBHard | fsDqBSoft,
		BlkHardlimit: (size + 511) / 512,
	}
	d.BlkSoftlimit = d.BlkHardlimit

	if err := quotactlFd(dir, projectID, &d); err == nil {
		return nil
	} else if !errors.Is(err, unix.ENOSYS) {
		return err
	}

	device, err := resolveQuotaDevice(dir, source, root)
	if err != nil {
		return err
	}
	return quotactlDev(device, projectID, &d)
}

func quotactlFd(dir string, projectID uint32, d *fsDiskQuota) error {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)

	_, _, errno := unix.Syscall6(unix.SYS_QUOTACTL_FD, uintptr(fd), qXSetPQLim, uintptr(projectID), uintptr(unsafe.Pointer(d)), 0, 0)
	runtime.KeepAlive(d)
	if errno != 0 {
		return fmt.Errorf("quotactl_fd projid %d: %w", projectID, errno)
	}
	return nil
}

func quotactlDev(device string, projectID uint32, d *fsDiskQuota) error {
	devBytes, err := unix.ByteSliceFromString(device)
	if err != nil {
		return err
	}
	_, _, errno := unix.Syscall6(unix.SYS_QUOTACTL, qXSetPQLim, uintptr(unsafe.Pointer(&devBytes[0])), uintptr(projectID), uintptr(unsafe.Pointer(d)), 0, 0)
	runtime.KeepAlive(devBytes)
	runtime.KeepAlive(d)
	if errno != 0 {
		return fmt.Errorf("quotactl %s projid %d: %w", device, projectID, errno)
	}
	return nil
}

func resolveQuotaDevice(dir, source, root string) (string, error) {
	if isBlockDevice(source) {
		return source, nil
	}

	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		return "", fmt.Errorf("stat %s: %w", dir, err)
	}
	if root == "" {
		return "", fmt.Errorf("unable to create quota device for %s: snapshotter root is empty", dir)
	}

	path := filepath.Join(root, backingFsDev)
	var existing unix.Stat_t
	if err := unix.Stat(path, &existing); err == nil {
		if existing.Mode&unix.S_IFMT == unix.S_IFBLK && existing.Rdev == st.Dev {
			return path, nil
		}
		_ = unix.Unlink(path)
	}
	if err := unix.Mknod(path, unix.S_IFBLK|0o600, int(st.Dev)); err != nil {
		return "", fmt.Errorf("mknod %s: %w", path, err)
	}
	return path, nil
}

func isBlockDevice(path string) bool {
	if path == "" {
		return false
	}
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return false
	}
	return st.Mode&unix.S_IFMT == unix.S_IFBLK
}

func ioctlPtr(fd int, req uintptr, arg unsafe.Pointer) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
	if errno != 0 {
		return errno
	}
	return nil
}
