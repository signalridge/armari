package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrNetworkFilesystem indicates a SQLite data directory is hosted on a network
// filesystem (NFS, SMB/CIFS, etc.) where SQLite WAL locking is unsafe (M-H-06).
var ErrNetworkFilesystem = errors.New("store: network filesystem detected")

// FilesystemInfo describes the filesystem hosting a directory.
type FilesystemInfo struct {
	FSType  string
	Network bool
}

// CheckNotNetworkFS verifies that dir (or its nearest existing ancestor) does
// not reside on a network filesystem such as NFS or SMB/CIFS (spec.md §23.3, M-H-06).
func CheckNotNetworkFS(dir string) error {
	return checkNotNetworkFSWith(dir, detectFilesystem)
}

func checkNotNetworkFSWith(dir string, detect func(string) (FilesystemInfo, error)) error {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return errors.New("store: data directory path is required")
	}
	target, err := resolveExistingProbePath(trimmed)
	if err != nil {
		return fmt.Errorf("store: resolve data directory %q: %w", trimmed, err)
	}
	info, err := detect(target)
	if err != nil {
		return fmt.Errorf("store: inspect filesystem for %q: %w", target, err)
	}
	if info.Network {
		fsName := info.FSType
		if fsName == "" {
			fsName = "network"
		}
		return fmt.Errorf("%w (%s) at %q: SQLite WAL requires a local lockable filesystem (pass --allow-network-fs to override)", ErrNetworkFilesystem, fsName, target)
	}
	return nil
}

func resolveExistingProbePath(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	cur := filepath.Clean(abs)
	hops := 0
	for {
		fi, err := os.Lstat(cur)
		if err == nil {
			if resolved, evalErr := filepath.EvalSymlinks(cur); evalErr == nil {
				return resolved, nil
			}
			// If cur itself is a symlink whose target does not exist yet (e.g. a
			// symlinked data directory before `library init`), dereference the link
			// target and walk up from that target path.
			if fi.Mode()&os.ModeSymlink != 0 {
				if hops >= 40 {
					return "", errors.New("too many levels of symbolic links")
				}
				target, rerr := os.Readlink(cur)
				if rerr != nil {
					return "", rerr
				}
				if !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(cur), target)
				}
				cur = filepath.Clean(target)
				hops++
				continue
			}
			return cur, nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return cur, nil
		}
		cur = parent
	}
}

func isNetworkFSType(fsType string) bool {
	norm := strings.ToLower(strings.TrimSpace(fsType))
	switch norm {
	case "nfs", "nfs4", "nfs3",
		"smb", "smb2", "smb3", "smbfs", "cifs",
		"afpfs", "afs", "webdav",
		"9p", "ceph", "glusterfs", "lustre", "ncpfs",
		"fuse.sshfs", "sshfs", "macfuse_sshfs", "osxfuse_sshfs":
		return true
	default:
		return strings.HasPrefix(norm, "nfs") ||
			strings.HasPrefix(norm, "smb") ||
			strings.HasPrefix(norm, "cifs") ||
			strings.HasSuffix(norm, ".sshfs")
	}
}

func classifyLinuxFSMagic(fsMagic uint64) (name string, network bool) {
	switch fsMagic {
	case 0x6969: // NFS_SUPER_MAGIC
		return "nfs", true
	case 0x517B: // SMB_SUPER_MAGIC
		return "smbfs", true
	case 0xFF534D42: // CIFS_MAGIC_NUMBER
		return "cifs", true
	case 0xFE534D42: // SMB2_MAGIC_NUMBER
		return "smb2", true
	case 0x5346414F: // AFS_SUPER_MAGIC
		return "afs", true
	case 0x00C36400: // CEPH_SUPER_MAGIC
		return "ceph", true
	case 0x564C: // NCP_SUPER_MAGIC
		return "ncpfs", true
	case 0x01021997: // V9FS_MAGIC (9p)
		return "9p", true
	default:
		return fmt.Sprintf("0x%x", fsMagic), false
	}
}
