package embedlife

import (
	"context"
	"errors"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signalridge/armari/internal/domain/embed"
	"github.com/signalridge/armari/internal/domain/privacy"
	"github.com/signalridge/armari/internal/domain/search"
)

type fakeEmb struct {
	id     string
	closed atomic.Bool
	calls  atomic.Int32
}

func (f *fakeEmb) ModelID() string { return f.id }
func (f *fakeEmb) Dim() int        { return 2 }
func (f *fakeEmb) EmbedDocuments(context.Context, []string) ([][]float32, error) {
	return [][]float32{{1, 2}}, nil
}
func (f *fakeEmb) EmbedQuery(context.Context, string) ([]float32, error) {
	f.calls.Add(1)
	if f.closed.Load() {
		return nil, embed.ErrEmbedderClosed
	}
	return []float32{1, 2}, nil
}
func (f *fakeEmb) Close() error { f.closed.Store(true); return nil }

type fakeLookup struct{ cur embed.Embedder }

func (l *fakeLookup) ServingEmbedderForModel(string) embed.Embedder { return l.cur }
func (l *fakeLookup) RerankerForModel(string) search.Reranker       { return nil }

func TestRetireDefersCloseUntilLeaseReleased(t *testing.T) {
	var reg Registry
	f := &fakeEmb{id: "m"}
	me, ok := UnwrapEmbedder(WrapEmbedder(nil, &reg, f))
	if !ok {
		t.Fatal("expected managed embedder")
	}
	if !me.Closer().Acquire() {
		t.Fatal("acquire before retire must succeed")
	}
	CloseRetired(nil, nil, me)
	if f.closed.Load() {
		t.Fatal("closed while lease held")
	}
	if reg.Pending() != 1 {
		t.Fatalf("pending = %d, want 1", reg.Pending())
	}
	if me.Closer().Acquire() {
		t.Fatal("acquire after retire must fail")
	}
	if _, err := me.EmbedDocuments(context.Background(), nil); !errors.Is(err, ErrRetired) {
		t.Fatalf("EmbedDocuments after retire = %v, want ErrRetired", err)
	}
	me.Closer().Release()
	if !f.closed.Load() || reg.Pending() != 0 {
		t.Fatalf("closed=%v pending=%d after release", f.closed.Load(), reg.Pending())
	}
	if err := reg.Wait(context.Background()); err != nil {
		t.Fatalf("Wait: %v", err)
	}
}

func TestRegistryWaitTimesOutWhileLeaseHeld(t *testing.T) {
	var reg Registry
	f := &fakeEmb{id: "m"}
	me, _ := UnwrapEmbedder(WrapEmbedder(nil, &reg, f))
	me.Closer().Acquire()
	CloseRetired(nil, nil, me)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := reg.Wait(ctx); !errors.Is(err, ErrDrainTimeout) {
		t.Fatalf("Wait = %v, want ErrDrainTimeout", err)
	}
	me.Closer().Release()
}

func TestEmbedQueryFollowsReplacement(t *testing.T) {
	var reg Registry
	oldE, newE := &fakeEmb{id: "m"}, &fakeEmb{id: "m"}
	lk := &fakeLookup{}
	oldW := WrapEmbedder(lk, &reg, oldE)
	lk.cur = WrapEmbedder(lk, &reg, newE)
	CloseRetired(lk.cur, nil, oldW)
	if _, err := oldW.EmbedQuery(context.Background(), "q"); err != nil {
		t.Fatalf("EmbedQuery on retired = %v, want success on replacement", err)
	}
	if newE.calls.Load() != 1 {
		t.Fatalf("replacement calls = %d, want 1", newE.calls.Load())
	}
}

func TestEmbedQueryWithoutLookupReturnsRetired(t *testing.T) {
	f := &fakeEmb{id: "m"}
	w := WrapEmbedder(nil, nil, f)
	CloseRetired(nil, nil, w)
	if _, err := w.EmbedQuery(context.Background(), "q"); !errors.Is(err, ErrRetired) {
		t.Fatalf("EmbedQuery = %v, want ErrRetired", err)
	}
}

func TestCloseRetiredKeepsAndDedupes(t *testing.T) {
	keep, drop := &fakeEmb{id: "k"}, &fakeEmb{id: "d"}
	CloseRetired(keep, nil, keep, drop, drop, nil)
	if keep.closed.Load() || !drop.closed.Load() {
		t.Fatalf("keep closed=%v drop closed=%v", keep.closed.Load(), drop.closed.Load())
	}
}

type denyChecker struct{ err error }

func (d denyChecker) Check(privacy.RequestMeta, *url.URL) error { return d.err }

func (d denyChecker) CheckContext(context.Context, privacy.RequestMeta, *url.URL) error {
	return d.err
}

func TestPrivacyEmbedderBlocksBeforeInner(t *testing.T) {
	f := &fakeEmb{id: "r"}
	block := errors.New("blocked")
	pe := NewPrivacyEmbedder(f, "openai", denyChecker{err: block}, &url.URL{Scheme: "https", Host: "example.com"})
	if _, err := pe.EmbedQuery(context.Background(), "q"); !errors.Is(err, block) {
		t.Fatalf("EmbedQuery = %v, want blocked", err)
	}
	if f.calls.Load() != 0 {
		t.Fatal("inner reached despite privacy block")
	}
	open := NewPrivacyEmbedder(f, "openai", nil, nil)
	if _, err := open.EmbedQuery(context.Background(), "q"); err != nil {
		t.Fatalf("EmbedQuery without checker: %v", err)
	}
}
