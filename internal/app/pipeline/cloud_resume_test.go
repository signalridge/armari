package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/platform/store"
)

func TestCloudResumeStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := cloudResumeStore{db: db}
	if _, ok, err := s.LoadRemoteJob(ctx, "mineru-cloud:vlm", "abc"); err != nil || ok {
		t.Fatalf("empty store: ok=%v err=%v", ok, err)
	}
	if err := s.SaveRemoteJob(ctx, "mineru-cloud:vlm", "abc", "b-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveRemoteJob(ctx, "mineru-cloud:vlm", "abc", "b-2"); err != nil {
		t.Fatal(err)
	}
	if id, ok, _ := s.LoadRemoteJob(ctx, "mineru-cloud:vlm", "abc"); !ok || id != "b-2" {
		t.Fatalf("id = %q ok=%v, want b-2", id, ok)
	}
	if _, ok, _ := s.LoadRemoteJob(ctx, "paddleocr-cloud:m", "abc"); ok {
		t.Fatal("ids are per engine")
	}
	if err := s.ClearRemoteJob(ctx, "mineru-cloud:vlm", "abc"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.LoadRemoteJob(ctx, "mineru-cloud:vlm", "abc"); ok {
		t.Fatal("cleared id still there")
	}
}

func TestCloudResumeStorePrunesOldEntries(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir(), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	old := time.Now().Add(-2 * cloudResumeTTL).UnixMilli()
	if _, err := db.Writer().ExecContext(ctx, `INSERT INTO cloud_parse_jobs(engine, file_sha256, remote_id, created_at) VALUES ('e','old','x',?)`, old); err != nil {
		t.Fatal(err)
	}
	s := cloudResumeStore{db: db}
	if err := s.SaveRemoteJob(ctx, "e", "new", "y"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.LoadRemoteJob(ctx, "e", "old"); ok {
		t.Fatal("an entry older than the TTL must be pruned")
	}
}
