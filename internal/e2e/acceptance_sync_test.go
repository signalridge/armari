//go:build acceptance && !windows

package e2e_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	xwebdav "golang.org/x/net/webdav"
)

// arXiv papers used as real PDFs for the sync scenarios.
var acArxivIDs = []string{"1706.03762", "1810.04805", "1412.6980"}

// acFetchArxiv downloads the public arXiv PDFs into dir. It shells out to curl
// because the e2e test binary imports testkit, which blocks non-loopback dials
// from Go's default transport (the acceptance scenarios are the one place that
// intentionally touches the public network).
func acFetchArxiv(t *testing.T, dir string) []string {
	t.Helper()
	var paths []string
	for _, id := range acArxivIDs {
		p := filepath.Join(dir, strings.ReplaceAll(id, ".", "_")+".pdf")
		var lastErr error
		ok := false
		for attempt := 0; attempt < 3 && !ok; attempt++ {
			cmd := exec.Command("curl", "-fsSL", "--max-time", "120", "-A", "armari-acceptance/1.0 (local test)", "-o", p, "https://arxiv.org/pdf/"+id)
			if out, err := cmd.CombinedOutput(); err != nil {
				lastErr = fmt.Errorf("%v: %s", err, out)
				time.Sleep(3 * time.Second)
				continue
			}
			b, err := os.ReadFile(p)
			if err != nil || !bytes.HasPrefix(b, []byte("%PDF-")) {
				lastErr = fmt.Errorf("not a PDF (err %v)", err)
				time.Sleep(3 * time.Second)
				continue
			}
			ok = true
			t.Logf("fetched arXiv %s (%d bytes)", id, len(b))
		}
		if !ok {
			t.Fatalf("fetch arXiv %s: %v", id, lastErr)
		}
		paths = append(paths, p)
	}
	return paths
}

// acSyncRemote abstracts the remote store of one sync scenario.
type acSyncRemote struct {
	name string
	// netMode is the library network mode the transport needs: file:// Git is
	// local I/O, but WebDAV over http(s) is network traffic and no_upstream
	// (like offline) denies it by design (M-R-13).
	netMode string
	// create registers the remote on device d.
	create func(t *testing.T, d *acDevice)
	// contains reports whether any needle appears anywhere in the remote store.
	contains func(t *testing.T, needles ...string) []string
}

func acGitRemote(t *testing.T) *acSyncRemote {
	bare := filepath.Join(t.TempDir(), "remote.git")
	for _, args := range [][]string{{"init", "--bare", "-q", bare}, {"-C", bare, "symbolic-ref", "HEAD", "refs/heads/main"}} {
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	gitOut := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", bare}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		out, _ := cmd.Output()
		return string(out)
	}
	return &acSyncRemote{
		name:    "git file:// bare repository",
		netMode: "no_upstream",
		create: func(t *testing.T, d *acDevice) {
			d.mustJSON(nil, "sync-remote", "create", "--kind", "git", "--url", "file://"+bare)
		},
		contains: func(t *testing.T, needles ...string) []string {
			var hits []string
			revs := strings.Fields(gitOut("rev-list", "--all"))
			listing := ""
			for _, rev := range revs {
				listing += gitOut("ls-tree", "-r", "--name-only", rev)
			}
			for _, n := range needles {
				found := strings.Contains(listing, n)
				for _, rev := range revs {
					if found {
						break
					}
					// git grep over every historical tree catches blobs and LFS pointers.
					if gitOut("grep", "-l", "-F", "-e", n, rev) != "" {
						found = true
					}
				}
				if !found {
					_ = filepath.WalkDir(bare, func(p string, de fs.DirEntry, err error) error {
						if err == nil && strings.Contains(p, n) {
							found = true
						}
						return nil
					})
				}
				if found {
					hits = append(hits, n)
				}
			}
			return hits
		},
	}
}

func acWebDAVRemote(t *testing.T) *acSyncRemote {
	root := filepath.Join(t.TempDir(), "dav")
	// The remote base collection (/dav/) must exist, as it does on a real
	// server (Nextcloud's files/<user>/ root); armari creates everything below it.
	if err := os.MkdirAll(filepath.Join(root, "dav"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := &xwebdav.Handler{FileSystem: xwebdav.Dir(root), LockSystem: xwebdav.NewMemLS()}
	const user, pass = "acceptance", "acceptance-secret-pw"
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, p, ok := r.BasicAuth()
			if !ok || u != user || p != pass {
				w.Header().Set("WWW-Authenticate", `Basic realm="armari-acceptance"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			h.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	url := "http://" + ln.Addr().String() + "/dav/"
	return &acSyncRemote{
		name:    "WebDAV (golang.org/x/net/webdav) on loopback with basic auth",
		netMode: "identifiers_only",
		create: func(t *testing.T, d *acDevice) {
			// http(s) sync origins need an explicit owner approval (purpose=sync).
			d.mustJSON(nil, "approval", "grant", "--purpose", "sync", "--target-url", url)
			d.mustJSON(nil, "sync-remote", "create", "--kind", "webdav", "--url", url, "--username", user, "--token", pass)
		},
		contains: func(t *testing.T, needles ...string) []string {
			var hits []string
			files := map[string][]byte{}
			_ = filepath.WalkDir(root, func(p string, de fs.DirEntry, err error) error {
				if err != nil || de.IsDir() {
					return nil
				}
				b, _ := os.ReadFile(p)
				files[p] = b
				return nil
			})
			for _, n := range needles {
				for p, b := range files {
					if strings.Contains(p, n) || bytes.Contains(b, []byte(n)) {
						t.Logf("remote store hit for %q in %s (%d bytes, by name: %v)", n, strings.TrimPrefix(p, root), len(b), strings.Contains(p, n))
						hits = append(hits, n)
						break
					}
				}
			}
			return hits
		},
	}
}

// acPaper is the comparable state of one paper.
type acPaper struct {
	Title   string
	Tags    []string
	Notes   []string
	Annots  []string
	Files   []string // sha256 of the attachment bytes found on disk
	Trashed bool
}

func (d *acDevice) paperIDs(trash bool) []string {
	d.t.Helper()
	args := []string{"paper", "list", "--limit", "200"}
	if trash {
		args = append(args, "--only-deleted")
	}
	var res struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	d.mustJSON(&res, args...)
	var ids []string
	for _, p := range res.Data {
		ids = append(ids, p.ID)
	}
	return ids
}

func (d *acDevice) snapshot() map[string]acPaper {
	d.t.Helper()
	out := map[string]acPaper{}
	for _, trash := range []bool{false, true} {
		for _, id := range d.paperIDs(trash) {
			args := []string{"paper", "get", "--id", id}
			if trash {
				args = append(args, "--include-trash")
			}
			var p struct {
				Title string `json:"title"`
				Tags  []struct {
					Name string `json:"name"`
				} `json:"tags"`
				Notes []struct {
					Body string `json:"bodyMd"`
				} `json:"notes"`
				Attachments []struct {
					Path   string `json:"path"`
					SHA256 string `json:"sha256"`
					State  string `json:"state"`
				} `json:"attachments"`
			}
			d.mustJSON(&p, args...)
			st := acPaper{Title: p.Title, Trashed: trash}
			for _, tg := range p.Tags {
				st.Tags = append(st.Tags, tg.Name)
			}
			for _, n := range p.Notes {
				st.Notes = append(st.Notes, n.Body)
			}
			for _, a := range p.Attachments {
				sum := "missing:" + a.SHA256
				if b, err := os.ReadFile(a.Path); err == nil {
					h := sha256.Sum256(b)
					sum = hex.EncodeToString(h[:])
				}
				st.Files = append(st.Files, sum)
			}
			if !trash {
				var an struct {
					Data []struct {
						Text    string `json:"text"`
						Comment string `json:"comment"`
					} `json:"data"`
				}
				d.mustJSON(&an, "annotation", "list", "--id", id)
				for _, a := range an.Data {
					st.Annots = append(st.Annots, a.Text+"|"+a.Comment)
				}
			}
			sort.Strings(st.Tags)
			sort.Strings(st.Notes)
			sort.Strings(st.Annots)
			sort.Strings(st.Files)
			out[id] = st
		}
	}
	return out
}

// sync runs one synchronization cycle and returns the elapsed time.
func (d *acDevice) sync() time.Duration {
	d.t.Helper()
	start := time.Now()
	b, err := d.run("sync", "run", "--wait", "--timeout", "180s", "--json")
	if err != nil {
		d.t.Fatalf("%v\nserve log:\n%s", err, d.serveLog())
	}
	if !bytes.Contains(b, []byte(`"status":"done"`)) || bytes.Contains(b, []byte(`"status":"failed"`)) {
		d.t.Fatalf("%s sync did not finish cleanly: %s\n%s", d.name, b, d.serveLog())
	}
	return time.Since(start)
}

// waitJobsIdle waits until no background job is queued or running.
func (d *acDevice) waitJobsIdle() {
	d.t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		var res struct {
			Data []struct {
				Status string `json:"status"`
				Kind   string `json:"kind"`
			} `json:"data"`
		}
		d.mustJSON(&res, "job", "list", "--limit", "200")
		busy := false
		var busyKinds []string
		for _, j := range res.Data {
			// retraction_check / preprint_recheck stay queued as deferred periodic
			// rechecks (they wait for network access); they do not change library state.
			if j.Kind == "retraction_check" || j.Kind == "preprint_recheck" {
				continue
			}
			if j.Status == "queued" || j.Status == "running" {
				busy = true
				busyKinds = append(busyKinds, j.Kind+"/"+j.Status)
			}
		}
		if !busy {
			return
		}
		if time.Until(deadline) < 75*time.Second {
			d.t.Logf("%s: still busy after 15s: %v", d.name, busyKinds)
		}
		time.Sleep(500 * time.Millisecond)
	}
	d.t.Fatalf("%s: background jobs did not go idle", d.name)
}

func acDiff(a, b map[string]acPaper) string {
	var sb strings.Builder
	ids := map[string]bool{}
	for id := range a {
		ids[id] = true
	}
	for id := range b {
		ids[id] = true
	}
	var keys []string
	for id := range ids {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	for _, id := range keys {
		pa, oka := a[id]
		pb, okb := b[id]
		ja, _ := json.Marshal(pa)
		jb, _ := json.Marshal(pb)
		if oka != okb || string(ja) != string(jb) {
			fmt.Fprintf(&sb, "paper %s\n  A: %s\n  B: %s\n", id, ja, jb)
		}
	}
	return sb.String()
}

func acHas(xs []string, s string) bool { return containsStr(xs, s) }

// TestAcceptanceSync is scenarios 3 and 4: two real armari installations
// (A and B) exchanging a library through a local Git bare repository and
// through a loopback WebDAV server.
func TestAcceptanceSync(t *testing.T) {
	pdfDir := t.TempDir()
	pdfs := acFetchArxiv(t, pdfDir)
	t.Run("git_local_bare", func(t *testing.T) { acRunSyncScenario(t, acGitRemote(t), pdfs) })
	t.Run("webdav_loopback", func(t *testing.T) { acRunSyncScenario(t, acWebDAVRemote(t), pdfs) })
}

func acRunSyncScenario(t *testing.T, remote *acSyncRemote, pdfs []string) {
	t.Logf("remote: %s", remote.name)
	env := []string{"ARMARI_FEATURE_REMOTE_SYNC=1"}
	A := newACDevice(t, "A", "", env...)
	B := newACDevice(t, "B", "", env...)
	A.initLibrary()
	B.initLibrary()
	A.startServe()
	B.startServe()
	for _, d := range []*acDevice{A, B} {
		d.setNetworkMode(remote.netMode)
		if remote.netMode != "no_upstream" {
			// Keep metadata scrapers and PDF fetchers off so background jobs
			// cannot touch the network or rewrite titles during the scenario.
			d.mustJSON(nil, "privacy", "set", "--scrape-identifier=false", "--scrape-title=false", "--download-pdf=false", "--update-check=false", "--layout-parse=false", "--embedding=false", "--extract=false")
		}
	}

	var ids []string
	var attachIDs []string
	var privID, privSHA string
	const privTitle = "PRIVATE-PAPER-TITLE-7f3a9c"
	const privNote = "PRIVATE-NOTE-BODY-51d2e8"

	acStep(t, "A_import_real_papers_notes_tags_annotations", func(t *testing.T) {
		var imp struct {
			Items []struct {
				PaperID      string `json:"paperId"`
				AttachmentID string `json:"attachmentId"`
				Outcome      string `json:"outcome"`
			} `json:"items"`
		}
		A.mustJSON(&imp, "import", "file", "--paths", strings.Join(pdfs, ","), "--tags", "arxiv")
		if len(imp.Items) != 3 {
			t.Fatalf("imported %d, want 3: %+v", len(imp.Items), imp)
		}
		for _, it := range imp.Items {
			if it.Outcome != "created" {
				t.Fatalf("import outcome %q", it.Outcome)
			}
			ids = append(ids, it.PaperID)
			attachIDs = append(attachIDs, it.AttachmentID)
		}
		A.mustJSON(nil, "note", "create", "--id", ids[0], "--body-md", "A note on paper 1")
		A.mustJSON(nil, "annotation", "create", "--attachment-id", attachIDs[0], "--page", "1", "--type", "highlight",
			"--text", "attention quote", "--comment", "from A", "--rects", "[[0.1,0.1,0.4,0.15]]")
		// A private paper (with a real PDF and a note) that must never leave A.
		var priv struct {
			Items []struct {
				PaperID string `json:"paperId"`
			} `json:"items"`
		}
		sample := filepath.Join(testRepoRoot(t), "testdata", "pdf", "sample_paper.pdf")
		A.mustJSON(&priv, "import", "file", "--path", sample, "--private")
		privID = priv.Items[0].PaperID
		A.mustJSON(nil, "paper", "update", "--selector-id", privID, "--title", privTitle)
		A.mustJSON(nil, "note", "create", "--id", privID, "--body-md", privNote)
		b, _ := os.ReadFile(sample)
		h := sha256.Sum256(b)
		privSHA = hex.EncodeToString(h[:])
		// A throwaway paper B will trash later.
		var tr struct {
			ID string `json:"id"`
		}
		A.mustJSON(&tr, "paper", "create", "--title", "To be trashed by B")
		ids = append(ids, tr.ID)
		A.waitJobsIdle()
	})

	acStep(t, "initial_sync_A_to_B", func(t *testing.T) {
		remote.create(t, A)
		remote.create(t, B)
		dA := A.sync()
		dB := B.sync()
		t.Logf("timings: A push %s, B pull %s", dA.Round(time.Millisecond), dB.Round(time.Millisecond))
		B.waitJobsIdle()
		sa, sb := A.snapshot(), B.snapshot()
		if len(sb) != len(sa)-1 {
			t.Fatalf("B has %d papers, A has %d (B must lack exactly the private one)", len(sb), len(sa))
		}
		delete(sa, privID)
		if d := acDiff(sa, sb); d != "" {
			t.Fatalf("A and B diverge after initial sync:\n%s", d)
		}
		for _, id := range ids[:3] {
			if len(sb[id].Files) != 1 || strings.HasPrefix(sb[id].Files[0], "missing:") {
				t.Fatalf("attachment bytes of %s did not reach B: %v", id, sb[id].Files)
			}
		}
		if !acHas(sb[ids[0]].Notes, "A note on paper 1") || len(sb[ids[0]].Annots) != 1 {
			t.Fatalf("note/annotation not replicated: %+v", sb[ids[0]])
		}
	})

	acStep(t, "private_paper_never_leaves_A", func(t *testing.T) {
		if _, ok := B.snapshot()[privID]; ok {
			t.Fatal("private paper present on B")
		}
		if hits := remote.contains(t, privTitle, privNote, privID, privSHA); len(hits) != 0 {
			t.Fatalf("private data found in the remote store: %v", hits)
		}
	})

	var titleA, titleB = "Title edited on A", "Title edited on B"
	acStep(t, "concurrent_edits_on_both_sides", func(t *testing.T) {
		// A and B both edit while neither has synced the other's change.
		A.mustJSON(nil, "tag", "set", "--id", ids[0], "--tags", "arxiv,common,a-only")
		A.mustJSON(nil, "note", "create", "--id", ids[1], "--body-md", "note from A on paper 2")
		A.mustJSON(nil, "paper", "update", "--selector-id", ids[2], "--title", titleA)
		A.mustJSON(nil, "note", "create", "--id", ids[0], "--body-md", "second note from A")

		B.mustJSON(nil, "tag", "set", "--id", ids[0], "--tags", "arxiv,common,b-only")
		B.mustJSON(nil, "note", "create", "--id", ids[1], "--body-md", "note from B on paper 2")
		B.mustJSON(nil, "paper", "update", "--selector-id", ids[2], "--title", titleB)
		var bAttach struct {
			Attachments []struct {
				ID string `json:"id"`
			} `json:"attachments"`
		}
		B.mustJSON(&bAttach, "paper", "get", "--id", ids[0])
		B.mustJSON(nil, "annotation", "create", "--attachment-id", bAttach.Attachments[0].ID, "--page", "2", "--type", "highlight",
			"--text", "bert quote", "--comment", "from B", "--rects", "[[0.2,0.2,0.5,0.25]]")
		B.mustJSON(nil, "paper", "delete", "--ids", ids[3], "--yes")
	})

	acStep(t, "sync_both_ways_converges", func(t *testing.T) {
		d1 := A.sync()
		d2 := B.sync()
		d3 := A.sync()
		d4 := B.sync()
		t.Logf("timings: A %s, B %s, A %s, B %s", d1.Round(time.Millisecond), d2.Round(time.Millisecond), d3.Round(time.Millisecond), d4.Round(time.Millisecond))
		A.waitJobsIdle()
		B.waitJobsIdle()
		sa, sb := A.snapshot(), B.snapshot()
		delete(sa, privID)
		if d := acDiff(sa, sb); d != "" {
			t.Fatalf("A and B diverge after concurrent edits:\n%s", d)
		}
		p1, p2, p3, p4 := sb[ids[0]], sb[ids[1]], sb[ids[2]], sb[ids[3]]
		if !acHas(p1.Tags, "a-only") || !acHas(p1.Tags, "b-only") || !acHas(p1.Tags, "common") {
			t.Errorf("tag additions from both sides not merged: %v", p1.Tags)
		}
		if !acHas(p1.Notes, "A note on paper 1") || !acHas(p1.Notes, "second note from A") {
			t.Errorf("paper 1 notes lost: %v", p1.Notes)
		}
		if len(p1.Annots) != 2 {
			t.Errorf("paper 1 annotations from both sides not merged: %v", p1.Annots)
		}
		if !acHas(p2.Notes, "note from A on paper 2") || !acHas(p2.Notes, "note from B on paper 2") {
			t.Errorf("paper 2 concurrent notes not both kept: %v", p2.Notes)
		}
		if p3.Title != titleA && p3.Title != titleB {
			t.Errorf("conflicting title resolved to neither side: %q", p3.Title)
		}
		t.Logf("conflicting title resolved to %q", p3.Title)
		if !p4.Trashed {
			t.Errorf("paper trashed on B is not in trash on A: %+v", p4)
		}
		var conflicts struct {
			Items []json.RawMessage `json:"items"`
		}
		A.mustJSON(&conflicts, "sync-conflict", "list", "--include-resolved")
		var conflictsB struct {
			Items []json.RawMessage `json:"items"`
		}
		B.mustJSON(&conflictsB, "sync-conflict", "list", "--include-resolved")
		t.Logf("recorded conflicts: A=%d B=%d", len(conflicts.Items), len(conflictsB.Items))
		if len(conflicts.Items)+len(conflictsB.Items) == 0 {
			t.Errorf("the title edit conflict was resolved silently, no conflict was recorded")
		}
	})

	acStep(t, "restore_from_trash_propagates", func(t *testing.T) {
		B.mustJSON(nil, "paper", "restore", "--ids", ids[3])
		B.sync()
		A.sync()
		sa := A.snapshot()
		if p, ok := sa[ids[3]]; !ok || p.Trashed {
			t.Fatalf("restored paper not visible on A: %+v", p)
		}
	})

	acStep(t, "private_data_still_absent_after_all_rounds", func(t *testing.T) {
		if hits := remote.contains(t, privTitle, privNote, privID, privSHA); len(hits) != 0 {
			t.Fatalf("private data found in the remote store: %v", hits)
		}
		if _, ok := B.snapshot()[privID]; ok {
			t.Fatal("private paper present on B")
		}
	})

	acStep(t, "idempotent_resync_noop", func(t *testing.T) {
		before := B.snapshot()
		A.sync()
		B.sync()
		if d := acDiff(before, B.snapshot()); d != "" {
			t.Fatalf("an extra sync changed state:\n%s", d)
		}
	})
}

func testRepoRoot(t *testing.T) string {
	t.Helper()
	root, err := findRepoRootDir()
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// TestAcceptanceSyncWebDAVSelfSignedTLS records how the product treats a
// WebDAV server with a self-signed certificate: the certificate must be
// rejected (there is no option to trust a private CA), and nothing may be sent.
func TestAcceptanceSyncWebDAVSelfSignedTLS(t *testing.T) {
	certPath, keyPath, _ := acGenTLS(t)
	root := filepath.Join(t.TempDir(), "dav")
	if err := os.MkdirAll(filepath.Join(root, "dav"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := &xwebdav.Handler{FileSystem: xwebdav.Dir(root), LockSystem: xwebdav.NewMemLS()}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.ServeTLS(ln, certPath, keyPath) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	url := "https://" + ln.Addr().String() + "/dav/"

	A := newACDevice(t, "A", "", "ARMARI_FEATURE_REMOTE_SYNC=1")
	A.initLibrary()
	A.startServe()
	A.setNetworkMode("identifiers_only")
	A.mustJSON(nil, "approval", "grant", "--purpose", "sync", "--target-url", url)
	A.mustJSON(nil, "paper", "create", "--title", "TLS probe paper")
	_, cerr := A.run("sync-remote", "create", "--kind", "webdav", "--url", url, "--username", "u", "--token", "p", "--json")
	if cerr == nil {
		_, serr := A.run("sync", "run", "--wait", "--timeout", "60s", "--json")
		cerr = serr
	}
	if cerr == nil {
		t.Fatal("sync against a self-signed WebDAV certificate unexpectedly succeeded")
	}
	t.Logf("self-signed WebDAV TLS is rejected as expected (no way to trust a private CA is offered): %.300v", cerr)
	var files int
	_ = filepath.WalkDir(filepath.Join(root, "dav"), func(p string, de fs.DirEntry, err error) error {
		if err == nil && !de.IsDir() {
			files++
		}
		return nil
	})
	if files != 0 {
		t.Fatalf("%d files reached the untrusted WebDAV server", files)
	}
}
