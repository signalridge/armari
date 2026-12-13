//go:build darwin

package store

import "golang.org/x/sys/unix"

func detectFilesystem(path string) (FilesystemInfo, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return FilesystemInfo{}, err
	}
	fsType := unix.ByteSliceToString(st.Fstypename[:])
	return FilesystemInfo{
		FSType:  fsType,
		Network: isNetworkFSType(fsType),
	}, nil
}
