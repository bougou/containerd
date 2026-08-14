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
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
)

func TestXFSQuotaStructSizes(t *testing.T) {
	if unsafe.Sizeof(fsxattr{}) != 28 {
		t.Fatalf("sizeof fsxattr = %d, want 28", unsafe.Sizeof(fsxattr{}))
	}
	if unsafe.Sizeof(fsDiskQuota{}) != 112 {
		t.Fatalf("sizeof fsDiskQuota = %d, want 112", unsafe.Sizeof(fsDiskQuota{}))
	}
	if qXSetPQLim != 0x580402 {
		t.Fatalf("qXSetPQLim = %#x, want 0x580402 (QCMD(XQM_CMD(4), PRJQUOTA))", qXSetPQLim)
	}
}

func stubQuotaHooks(t *testing.T, lookup func(string) (mount.Info, error), setID func(string, uint32) error, setLimit func(string, string, string, uint32, uint64) error) {
	t.Helper()
	originalLookup := lookupMount
	originalSetID := setQuotaProjectID
	originalSetLimit := setQuotaLimit
	t.Cleanup(func() {
		lookupMount = originalLookup
		setQuotaProjectID = originalSetID
		setQuotaLimit = originalSetLimit
	})
	if lookup != nil {
		lookupMount = lookup
	}
	if setID != nil {
		setQuotaProjectID = setID
	}
	if setLimit != nil {
		setQuotaLimit = setLimit
	}
}

func TestApplyXFSQuota(t *testing.T) {
	var gotDir, gotSource, gotRoot string
	var gotID uint32
	var gotSize uint64
	stubQuotaHooks(t,
		func(dir string) (mount.Info, error) {
			gotDir = dir
			return mount.Info{FSType: "xfs", Source: "/dev/sda1", Mountpoint: "/var/lib/containerd"}, nil
		},
		func(dir string, projectID uint32) error {
			if dir != gotDir {
				t.Fatalf("project dir = %q, want %q", dir, gotDir)
			}
			gotID = projectID
			return nil
		},
		func(dir, source, root string, projectID uint32, size uint64) error {
			if dir != gotDir {
				t.Fatalf("quota dir = %q, want %q", dir, gotDir)
			}
			gotSource = source
			gotRoot = root
			if projectID != gotID {
				t.Fatalf("limit project ID = %d, want %d", projectID, gotID)
			}
			gotSize = size
			return nil
		},
	)

	o := &snapshotter{root: "/var/lib/containerd"}
	dir := "/var/lib/containerd/snapshots/new-123"
	info := snapshots.Info{Labels: map[string]string{quotaSizeLabel: "107374182400"}}
	if err := o.applyQuota(context.Background(), dir, "42", snapshots.KindActive, info); err != nil {
		t.Fatal(err)
	}
	if gotDir != dir {
		t.Fatalf("lookup dir = %q, want %q", gotDir, dir)
	}
	if gotSource != "/dev/sda1" {
		t.Fatalf("quota source = %q, want /dev/sda1", gotSource)
	}
	if gotRoot != o.root {
		t.Fatalf("quota root = %q, want %q", gotRoot, o.root)
	}
	if gotID != 42 {
		t.Fatalf("project ID = %d, want 42", gotID)
	}
	if gotSize != 107374182400 {
		t.Fatalf("quota size = %d, want 107374182400", gotSize)
	}
}

func TestApplyXFSQuotaIgnored(t *testing.T) {
	stubQuotaHooks(t,
		func(string) (mount.Info, error) {
			t.Fatal("lookupMount should not be called")
			return mount.Info{}, nil
		},
		func(string, uint32) error {
			t.Fatal("setQuotaProjectID should not be called")
			return nil
		},
		func(string, string, string, uint32, uint64) error {
			t.Fatal("setQuotaLimit should not be called")
			return nil
		},
	)

	tests := []struct {
		name string
		o    *snapshotter
		kind snapshots.Kind
		info snapshots.Info
	}{
		{name: "missing label", o: &snapshotter{}, kind: snapshots.KindActive},
		{name: "view", o: &snapshotter{}, kind: snapshots.KindView, info: snapshots.Info{Labels: map[string]string{quotaSizeLabel: "1"}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := test.o.applyQuota(context.Background(), "/snapshot", "1", test.kind, test.info); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestApplyXFSQuotaSkipsNonXFS(t *testing.T) {
	var lookedUp bool
	stubQuotaHooks(t,
		func(string) (mount.Info, error) {
			lookedUp = true
			return mount.Info{FSType: "ext4"}, nil
		},
		func(string, uint32) error {
			t.Fatal("setQuotaProjectID should not be called for a non-XFS filesystem")
			return nil
		},
		func(string, string, string, uint32, uint64) error {
			t.Fatal("setQuotaLimit should not be called for a non-XFS filesystem")
			return nil
		},
	)

	info := snapshots.Info{Labels: map[string]string{quotaSizeLabel: "1024"}}
	if err := (&snapshotter{}).applyQuota(context.Background(), "/snapshot", "1", snapshots.KindActive, info); err != nil {
		t.Fatal(err)
	}
	if !lookedUp {
		t.Fatal("lookupMount was not called")
	}
}

func TestApplyXFSQuotaProjectFailureSkipsLimit(t *testing.T) {
	var setLimitCalled bool
	stubQuotaHooks(t,
		func(string) (mount.Info, error) {
			return mount.Info{FSType: "xfs", Source: "/dev/sda1"}, nil
		},
		func(string, uint32) error {
			return errors.New("ioctl failed")
		},
		func(string, string, string, uint32, uint64) error {
			setLimitCalled = true
			return nil
		},
	)

	info := snapshots.Info{Labels: map[string]string{quotaSizeLabel: "1024"}}
	if err := (&snapshotter{}).applyQuota(context.Background(), "/snapshot", "1", snapshots.KindActive, info); err != nil {
		t.Fatal(err)
	}
	if setLimitCalled {
		t.Fatal("setQuotaLimit should not be called after project assignment fails")
	}
}

func TestApplyXFSQuotaValidation(t *testing.T) {
	stubQuotaHooks(t,
		func(string) (mount.Info, error) {
			t.Fatal("lookupMount should not be called")
			return mount.Info{}, nil
		},
		nil,
		nil,
	)

	o := &snapshotter{}
	tests := []struct {
		name string
		dir  string
		id   string
		size string
	}{
		{name: "invalid size", dir: "/snapshot", id: "1", size: "1GiB"},
		{name: "zero size", dir: "/snapshot", id: "1", size: "0"},
		{name: "invalid ID", dir: "/snapshot", id: "key", size: "1"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			info := snapshots.Info{Labels: map[string]string{quotaSizeLabel: test.size}}
			if err := o.applyQuota(context.Background(), test.dir, test.id, snapshots.KindActive, info); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPrepareQuotaFailureDoesNotFailSnapshot(t *testing.T) {
	var quotaPath string
	stubQuotaHooks(t,
		func(dir string) (mount.Info, error) {
			quotaPath = dir
			return mount.Info{}, errors.New("lookup failed")
		},
		nil,
		nil,
	)

	root := t.TempDir()
	sn, err := NewSnapshotter(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sn.Close() })
	_, err = sn.Prepare(context.Background(), "test", "", snapshots.WithLabels(map[string]string{quotaSizeLabel: "1024"}))
	if err != nil {
		t.Fatal(err)
	}
	expectedPath := filepath.Join(root, "snapshots", "1")
	if quotaPath != expectedPath {
		t.Fatalf("quota path = %q, want %q", quotaPath, expectedPath)
	}
	entries, err := os.ReadDir(filepath.Join(root, "snapshots"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "1" {
		t.Fatalf("unexpected snapshot directory entries: %#v", entries)
	}
	if _, err := sn.Stat(context.Background(), "test"); err != nil {
		t.Fatalf("snapshot metadata was not retained: %v", err)
	}
}

func TestPreparePersistentSnapshotDoesNotApplyQuota(t *testing.T) {
	stubQuotaHooks(t,
		func(string) (mount.Info, error) {
			t.Fatal("quota should not be applied for a persistent snapshot")
			return mount.Info{}, nil
		},
		nil,
		nil,
	)

	root := t.TempDir()
	persistentBase := t.TempDir()
	sn, err := NewSnapshotter(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sn.Close() })
	labels := map[string]string{
		quotaSizeLabel:                           "2048",
		"containerd.io/snapshot/persistent":      "true",
		"containerd.io/snapshot/persistent.base": persistentBase,
		"containerd.io/snapshot/pod.namespace":   "default",
		"containerd.io/snapshot/pod.name":        "pod",
		"containerd.io/snapshot/container.name":  "main",
	}
	mounts, err := sn.Prepare(context.Background(), "test", "", snapshots.WithLabels(labels))
	if err != nil {
		t.Fatal(err)
	}
	persistentDir := filepath.Join(persistentBase, "default_pod_main")
	if len(mounts) != 1 || mounts[0].Source != filepath.Join(root, "snapshots", "1", "fs") {
		t.Fatalf("unexpected mounts: %#v", mounts)
	}
	target, err := filepath.EvalSymlinks(filepath.Join(root, "snapshots", "1"))
	if err != nil {
		t.Fatal(err)
	}
	if target != persistentDir {
		t.Fatalf("symlink target = %q, want %q", target, persistentDir)
	}
	if _, err := os.Stat(filepath.Join(persistentDir, "fs")); err != nil {
		t.Fatalf("persistent fs directory was not prepared: %v", err)
	}
}

func TestPreparePersistentSnapshotReusesSymlink(t *testing.T) {
	root := t.TempDir()
	persistentBase := t.TempDir()
	target := t.TempDir()
	persistentDir := filepath.Join(persistentBase, "default_pod_main")
	if err := os.Symlink(target, persistentDir); err != nil {
		t.Fatal(err)
	}

	sn, err := NewSnapshotter(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sn.Close() })
	labels := map[string]string{
		quotaSizeLabel:                           "2048",
		"containerd.io/snapshot/persistent":      "true",
		"containerd.io/snapshot/persistent.base": persistentBase,
		"containerd.io/snapshot/pod.namespace":   "default",
		"containerd.io/snapshot/pod.name":        "pod",
		"containerd.io/snapshot/container.name":  "main",
	}
	if _, err := sn.Prepare(context.Background(), "test", "", snapshots.WithLabels(labels)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(target, "fs")); !os.IsNotExist(err) {
		t.Fatalf("symlink target was unexpectedly prepared: %v", err)
	}
	snapshotTarget, err := filepath.EvalSymlinks(filepath.Join(root, "snapshots", "1"))
	if err != nil {
		t.Fatal(err)
	}
	if snapshotTarget != target {
		t.Fatalf("snapshot target = %q, want %q", snapshotTarget, target)
	}
}
