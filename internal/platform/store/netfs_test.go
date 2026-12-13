package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCheckNotNetworkFSLocalTempDir(t *testing.T) {
	dir := t.TempDir()
	if err := CheckNotNetworkFS(dir); err != nil {
		t.Fatalf("CheckNotNetworkFS(%q) unexpected error: %v", dir, err)
	}
	// Non-existent nested path should walk up to existing ancestor and pass on local FS.
	nested := filepath.Join(dir, "does", "not", "exist")
	if err := CheckNotNetworkFS(nested); err != nil {
		t.Fatalf("CheckNotNetworkFS(%q) unexpected error: %v", nested, err)
	}
}

func TestCheckNotNetworkFSEmptyPath(t *testing.T) {
	if err := CheckNotNetworkFS("   "); err == nil {
		t.Fatal("expected error for empty path")
	}
}

func TestClassifyNetworkFSType(t *testing.T) {
	for _, fsType := range []string{"nfs", "nfs4", "smbfs", "smb", "smb2", "smb3", "cifs", "afpfs", "webdav", "fuse.sshfs", "ceph", "glusterfs", "9p"} {
		if !isNetworkFSType(fsType) {
			t.Errorf("isNetworkFSType(%q) = false, want true", fsType)
		}
	}
	for _, fsType := range []string{"apfs", "ext4", "xfs", "btrfs", "zfs", "tmpfs", "overlay", "ntfs"} {
		if isNetworkFSType(fsType) {
			t.Errorf("isNetworkFSType(%q) = true, want false", fsType)
		}
	}
}

func TestClassifyLinuxFSMagic(t *testing.T) {
	for _, tc := range []struct {
		magic   uint64
		wantNet bool
	}{
		{0x6969, true},      // NFS
		{0x517B, true},      // SMB
		{0xFF534D42, true},  // CIFS
		{0xFE534D42, true},  // SMB2
		{0x5346414F, true},  // AFS
		{0x00C36400, true},  // Ceph
		{0xEF53, false},     // ext2/ext3/ext4
		{0x01021994, false}, // tmpfs
	} {
		_, gotNet := classifyLinuxFSMagic(tc.magic)
		if gotNet != tc.wantNet {
			t.Errorf("classifyLinuxFSMagic(0x%x) = %v, want %v", tc.magic, gotNet, tc.wantNet)
		}
	}
}

func TestCheckNotNetworkFSWithDetectorRejectsNetworkFS(t *testing.T) {
	dir := t.TempDir()
	err := checkNotNetworkFSWith(dir, func(string) (FilesystemInfo, error) {
		return FilesystemInfo{FSType: "nfs4", Network: true}, nil
	})
	if !errors.Is(err, ErrNetworkFilesystem) {
		t.Fatalf("err = %v, want ErrNetworkFilesystem", err)
	}

	errUnknown := checkNotNetworkFSWith(dir, func(string) (FilesystemInfo, error) {
		return FilesystemInfo{}, os.ErrPermission
	})
	if errUnknown == nil || errors.Is(errUnknown, ErrNetworkFilesystem) {
		t.Fatalf("expected wrapped probe error, got %v", errUnknown)
	}
}

func TestCheckNotNetworkFSSymlinkToUncreatedDir(t *testing.T) {
	base := t.TempDir()
	uncreatedTarget := filepath.Join(base, "mnt", "local-ssd", "armari-data")
	symlinkData := filepath.Join(base, "data-link")
	if err := os.Symlink(uncreatedTarget, symlinkData); err != nil {
		t.Skipf("symlink creation unsupported: %v", err)
	}
	if err := CheckNotNetworkFS(symlinkData); err != nil {
		t.Fatalf("CheckNotNetworkFS(%q) through dangling symlink failed: %v", symlinkData, err)
	}

	loopA := filepath.Join(base, "loop-a")
	loopB := filepath.Join(base, "loop-b")
	if err := os.Symlink(loopB, loopA); err == nil {
		if err := os.Symlink(loopA, loopB); err == nil {
			if err := CheckNotNetworkFS(loopA); err == nil {
				t.Fatalf("expected symlink loop error")
			}
		}
	}
}
