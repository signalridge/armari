package gitremote

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

func TestVisibilityPolicyBlocksPublicPDFPushAndUnconfirmedUnknown(t *testing.T) {
	t.Parallel()
	requireTools(t)
	ctx := context.Background()
	remoteURL := synctest.NewBareGitRemote(t)

	// Case 1: Public repository blocks PDF push by default.
	devPub := newTestDevice(t, "pub-dev")
	devPub.Engine.SetVisibilityCheckerForTest(synctest.StaticVisibility{Vis: armsync.VisibilityPublic})
	paperID := synctest.NewUUIDv7(t)
	pdfBytes := []byte("%PDF-1.4\npublic-check\n%%EOF\n")
	synctest.SeedPaperWithPDF(t, devPub, paperID, "Copyrighted Paper", time.Now().UTC().UnixMilli(), false, pdfBytes)

	remPub, err := devPub.Engine.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindGit,
		URL:     remoteURL,
		Branch:  armsync.DefaultBranch,
		Enabled: true,
	}, "")
	if err != nil {
		t.Fatalf("AddRemote pub: %v", err)
	}
	if _, err := devPub.Engine.Sync(ctx, remPub.ID); !errors.Is(err, armsync.ErrPublicRepoPDFRefused) {
		t.Fatalf("Sync to public repo: err = %v, want ErrPublicRepoPDFRefused", err)
	}

	// Case 2: Public repository with AllowPublicMetadataOnly pushes metadata only, no PDFs.
	remMetaOnly, err := devPub.Engine.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindGit,
		URL:     remoteURL,
		Branch:  armsync.DefaultBranch,
		Enabled: true,
		Options: armsync.RemoteOptions{AllowPublicMetadataOnly: true},
	}, "")
	if err != nil {
		t.Fatalf("AddRemote meta-only: %v", err)
	}
	resMeta, err := devPub.Engine.Sync(ctx, remMetaOnly.ID)
	if err != nil {
		t.Fatalf("Sync AllowPublicMetadataOnly: %v", err)
	}
	if !resMeta.Pushed {
		t.Fatalf("expected metadata-only push to succeed: %+v", resMeta)
	}
	lsOut, err := exec.Command("git", "-C", synctest.GitRepoDir(devPub, remMetaOnly.ID), "ls-tree", "-r", "--name-only", "HEAD").CombinedOutput()
	if err != nil {
		t.Fatalf("git ls-tree: %v (%s)", err, lsOut)
	}
	if strings.Contains(string(lsOut), ".pdf") {
		t.Fatalf("public metadata-only repo must not contain PDFs, got:\n%s", lsOut)
	}
	if !strings.Contains(string(lsOut), "paper.json") {
		t.Fatalf("expected paper.json in metadata-only commit, got:\n%s", lsOut)
	}

	// Case 3: Unknown visibility on remote URL requires ConfirmedNotPublic.
	devUnk := newTestDevice(t, "unk-dev")
	devUnk.Engine.SetVisibilityCheckerForTest(synctest.StaticVisibility{Vis: armsync.VisibilityUnknown})
	remUnk, err := devUnk.Engine.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindGit,
		URL:     "https://git.example.com/alice/lib.git",
		Branch:  armsync.DefaultBranch,
		Enabled: true,
	}, "")
	if err != nil {
		t.Fatalf("AddRemote unk: %v", err)
	}
	if _, err := devUnk.Engine.Sync(ctx, remUnk.ID); !errors.Is(err, armsync.ErrUnconfirmedVisibility) {
		t.Fatalf("Sync unconfirmed unknown host: err = %v, want ErrUnconfirmedVisibility", err)
	}

	// Case 4: Known hosting provider (GitHub) with Unknown visibility cannot bypass
	// via ConfirmedNotPublic; only unknown/self-hosted hosts accept ConfirmedNotPublic.
	remGH, err := devUnk.Engine.AddRemote(ctx, armsync.Remote{
		Kind:    armsync.KindGit,
		URL:     "https://github.com/alice/lib.git",
		Branch:  armsync.DefaultBranch,
		Enabled: true,
		Options: armsync.RemoteOptions{ConfirmedNotPublic: true},
	}, "")
	if err != nil {
		t.Fatalf("AddRemote github: %v", err)
	}
	if _, err := devUnk.Engine.Sync(ctx, remGH.ID); !errors.Is(err, armsync.ErrUnconfirmedVisibility) {
		t.Fatalf("Sync known host with ConfirmedNotPublic and unknown visibility: err = %v, want ErrUnconfirmedVisibility", err)
	}
}
