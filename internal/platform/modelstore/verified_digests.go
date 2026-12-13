package modelstore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

const verifiedDigestsFileName = ".armari-verified-digests.json"

type verifiedDigestEntry struct {
	SHA256      string `json:"sha256"`
	Size        int64  `json:"size"`
	ModifiedNs  string `json:"modified_ns"`
	Device      uint64 `json:"device"`
	Inode       uint64 `json:"inode"`
	ChangedSec  int64  `json:"changed_sec"`
	ChangedNsec int64  `json:"changed_nsec"`
}

type verifiedDigestMemo struct {
	Version  int                            `json:"version"`
	CacheDir *dirIdentity                   `json:"cache_dir,omitempty"`
	Digests  map[string]verifiedDigestEntry `json:"digests"`
}

func verifiedDigestsPath(cacheDir string) string {
	return filepath.Join(cacheDir, verifiedDigestsFileName)
}

func loadVerifiedDigestMemo(cacheDir string) verifiedDigestMemo {
	empty := verifiedDigestMemo{Version: 1, Digests: map[string]verifiedDigestEntry{}}
	if !trustworthyFileIdentity {
		return empty
	}
	dirID, err := getDirIdentity(cacheDir)
	if err != nil {
		return empty
	}
	data, _, err := readBoundedRegularFile(verifiedDigestsPath(cacheDir), MaxModelInstallJournalBytes)
	if err != nil {
		return empty
	}
	var memo verifiedDigestMemo
	if err := json.Unmarshal(data, &memo); err != nil || memo.Version != 1 || memo.Digests == nil {
		return empty
	}
	if memo.CacheDir == nil || memo.CacheDir.Device != dirID.Device || memo.CacheDir.Inode != dirID.Inode {
		return empty
	}
	return memo
}

func saveVerifiedDigestMemo(cacheDir string, digests map[string]verifiedDigestEntry) error {
	if !trustworthyFileIdentity {
		return nil
	}
	dirID, err := getDirIdentity(cacheDir)
	if err != nil {
		return err
	}
	memo := verifiedDigestMemo{
		Version:  1,
		CacheDir: &dirID,
		Digests:  digests,
	}
	raw, err := json.MarshalIndent(memo, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicRegularFile(verifiedDigestsPath(cacheDir), raw, 0o644)
}

func (e verifiedDigestEntry) matchesInfo(info os.FileInfo, expectedSHA256 string) bool {
	if !trustworthyFileIdentity {
		return false
	}
	if !strings.EqualFold(e.SHA256, expectedSHA256) {
		return false
	}
	m, ok := statStableMeta(info)
	if !ok || m.Nlink != 1 {
		return false
	}
	return e.Size == m.Size &&
		e.ModifiedNs == formatModifiedNs(info.ModTime()) &&
		e.Device == m.Device &&
		e.Inode == m.Inode &&
		e.ChangedSec == m.ChangedSec &&
		e.ChangedNsec == m.ChangedNsec
}

func makeVerifiedDigestEntry(info os.FileInfo, sha256Hex string) (verifiedDigestEntry, bool) {
	m, ok := statStableMeta(info)
	if !ok || m.Nlink != 1 {
		return verifiedDigestEntry{}, false
	}
	return verifiedDigestEntry{
		SHA256:      strings.ToLower(sha256Hex),
		Size:        m.Size,
		ModifiedNs:  formatModifiedNs(info.ModTime()),
		Device:      m.Device,
		Inode:       m.Inode,
		ChangedSec:  m.ChangedSec,
		ChangedNsec: m.ChangedNsec,
	}, true
}
