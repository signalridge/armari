package sync

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/domain/model"
)

func TestLFSPointerSHA256AndSizeMismatchMarkedChanged(t *testing.T) {
	t.Parallel()
	libDir := t.TempDir()
	paperID := newUUIDv7(t)
	relDir := PaperRelDir(paperID)
	goodRel := path.Join(relDir, "good.pdf")
	badSHARel := path.Join(relDir, "badsha.pdf")
	badSizeRel := path.Join(relDir, "badsize.pdf")

	wantSHA := strings.Repeat("a", 64)
	wrongSHA := strings.Repeat("b", 64)
	writePtr := func(rel, sha string, size int64) {
		full := filepath.Join(libDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		ptr := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", sha, size)
		if err := os.WriteFile(full, []byte(ptr), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writePtr(goodRel, wantSHA, 4096)
	writePtr(badSHARel, wrongSHA, 4096)
	writePtr(badSizeRel, wantSHA, 9999)

	stGood, _ := resolveAttachmentDiskState(libDir, SyncAttachment{LinkMode: model.LinkManaged, Path: goodRel, SHA256: wantSHA, Size: 4096})
	if stGood != model.StateRemote {
		t.Fatalf("matching LFS pointer state = %q, want remote", stGood)
	}
	stBadSHA, _ := resolveAttachmentDiskState(libDir, SyncAttachment{LinkMode: model.LinkManaged, Path: badSHARel, SHA256: wantSHA, Size: 4096})
	if stBadSHA != model.StateChanged {
		t.Fatalf("mismatched SHA LFS pointer state = %q, want changed", stBadSHA)
	}
	stBadSize, _ := resolveAttachmentDiskState(libDir, SyncAttachment{LinkMode: model.LinkManaged, Path: badSizeRel, SHA256: wantSHA, Size: 4096})
	if stBadSize != model.StateChanged {
		t.Fatalf("mismatched size LFS pointer state = %q, want changed", stBadSize)
	}
}
