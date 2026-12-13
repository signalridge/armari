//go:build !linux && !darwin && !windows

package store

func detectFilesystem(_ string) (FilesystemInfo, error) {
	return FilesystemInfo{FSType: "unknown", Network: false}, nil
}
