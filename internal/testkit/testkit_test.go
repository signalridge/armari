package testkit

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"testing"
)

func TestNewLibraryAndAttachments(t *testing.T) {
	lib := NewLibrary(t, LibraryConfig{
		NumPapers:           6,
		AttachmentsPerPaper: 2,
		PrivateEvery:        3,
		TrashCount:          1,
		WithTags:            true,
		WithCollections:     true,
		WithNotes:           true,
	})
	if len(lib.Papers) != 6 {
		t.Fatalf("len(Papers) = %d, want 6", len(lib.Papers))
	}
	for i, p := range lib.Papers {
		if len(p.Attachments) != 2 {
			t.Fatalf("paper %d attachments = %d, want 2", i, len(p.Attachments))
		}
		for _, att := range p.Attachments {
			if _, err := os.Stat(att.AbsPath); err != nil {
				t.Fatalf("missing attachment file %s: %v", att.AbsPath, err)
			}
		}
	}
	if !lib.Papers[2].Paper.Private || !lib.Papers[5].Paper.Private {
		t.Fatal("expected every 3rd paper to be private")
	}
	if lib.Papers[5].Paper.DeletedAt == nil {
		t.Fatal("expected last paper to be in trash")
	}
}

func TestVisibilityFixtureBytesConsistentWithDiskAndModel(t *testing.T) {
	fix := VisibilityFixture(t)
	for i := range 2 {
		att := fix.Papers[i].Attachments[0]
		raw, err := os.ReadFile(att.AbsPath)
		if err != nil {
			t.Fatalf("read fixture file %d: %v", i, err)
		}
		sum := sha256.Sum256(raw)
		gotSHA := hex.EncodeToString(sum[:])
		if gotSHA != att.SHA256 {
			t.Fatalf("paper %d disk sha256 = %s, attachment sha256 = %s", i, gotSHA, att.SHA256)
		}
		if fix.Papers[i].Paper.Attachments[0].SHA256 != gotSHA {
			t.Fatalf("paper %d nested model sha256 = %s, disk = %s", i, fix.Papers[i].Paper.Attachments[0].SHA256, gotSHA)
		}
	}
}

func TestOfflineHTTPClientBlocksOutboundWithoutMutatingDefault(t *testing.T) {
	orig := http.DefaultTransport
	client := NewOfflineHTTPClient()
	if http.DefaultTransport != orig {
		t.Fatal("NewOfflineHTTPClient must not mutate http.DefaultTransport")
	}
	if _, err := client.Get("https://example.com/"); err == nil {
		t.Fatal("expected offline client to reject outbound request")
	}
}
