//go:build windows

package store

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func detectFilesystem(path string) (FilesystemInfo, error) {
	cleaned := filepath.Clean(path)
	if strings.HasPrefix(cleaned, `\\?\UNC\`) || (strings.HasPrefix(cleaned, `\\`) && !strings.HasPrefix(cleaned, `\\?\`)) {
		return FilesystemInfo{FSType: "unc", Network: true}, nil
	}
	vol := filepath.VolumeName(cleaned)
	if vol == "" {
		return FilesystemInfo{FSType: "unknown", Network: false}, nil
	}
	root := vol + `\`
	rootPtr, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return FilesystemInfo{}, err
	}
	dt := windows.GetDriveType(rootPtr)
	switch dt {
	case windows.DRIVE_REMOTE:
		return FilesystemInfo{FSType: "remote", Network: true}, nil
	case windows.DRIVE_NO_ROOT_DIR, windows.DRIVE_UNKNOWN:
		return FilesystemInfo{FSType: "unknown", Network: false}, nil
	default:
		return FilesystemInfo{FSType: "local", Network: false}, nil
	}
}
