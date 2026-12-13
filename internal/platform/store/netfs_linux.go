//go:build linux

package store

import (
	"bufio"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func detectFilesystem(path string) (FilesystemInfo, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return FilesystemInfo{}, err
	}
	name, isNet := classifyLinuxFSMagic(uint64(st.Type))
	if isNet {
		return FilesystemInfo{FSType: name, Network: true}, nil
	}
	if mt := lookupLinuxMountType(path); mt != "" {
		if isNetworkFSType(mt) {
			return FilesystemInfo{FSType: mt, Network: true}, nil
		}
		return FilesystemInfo{FSType: mt, Network: false}, nil
	}
	return FilesystemInfo{FSType: name, Network: false}, nil
}

func lookupLinuxMountType(target string) string {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	defer f.Close()

	bestLen := -1
	bestType := ""
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		pre, post, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		fields := strings.Fields(pre)
		if len(fields) < 5 {
			continue
		}
		mountPoint := unescapeMountField(fields[4])
		if target == mountPoint || (mountPoint == "/" && strings.HasPrefix(target, "/")) || strings.HasPrefix(target, mountPoint+"/") {
			if len(mountPoint) > bestLen {
				postFields := strings.Fields(post)
				if len(postFields) > 0 {
					bestLen = len(mountPoint)
					bestType = postFields[0]
				}
			}
		}
	}
	return bestType
}

func unescapeMountField(s string) string {
	r := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return r.Replace(s)
}
