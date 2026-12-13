package event

import (
	"slices"
	"sync"
	"testing"
)

func TestBusSequenceGenerationsAndGapDetection(t *testing.T) {
	bus := NewBus(Options{Epoch: 42, HistoryCap: 8})
	snap := bus.Snapshot()
	tracker := NewGapTracker(snap)

	sub := bus.Subscribe(16)
	defer sub.Close()

	ev1 := bus.Publish(DomainPaper, "p1", "p2", "p1")
	if ev1.Seq != 1 || ev1.Generation.Paper != 1 || ev1.Generation.Job != 0 {
		t.Fatalf("unexpected ev1: %+v", ev1)
	}
	if !slices.Equal(ev1.IDs, []string{"p1", "p2"}) {
		t.Fatalf("ev1 IDs = %v, want [p1 p2]", ev1.IDs)
	}

	ev2 := bus.Publish(DomainJob, "j1")
	if ev2.Seq != 2 || ev2.Generation.Paper != 1 || ev2.Generation.Job != 1 {
		t.Fatalf("unexpected ev2: %+v", ev2)
	}

	got1 := <-sub.C()
	obs1 := tracker.Observe(got1)
	if obs1.Gap || !slices.Equal(obs1.ChangedDomains, []Domain{DomainPaper}) {
		t.Fatalf("obs1 = %+v", obs1)
	}

	got2 := <-sub.C()
	obs2 := tracker.Observe(got2)
	if obs2.Gap || !slices.Equal(obs2.ChangedDomains, []Domain{DomainJob}) {
		t.Fatalf("obs2 = %+v", obs2)
	}

	// Simulate missed seq 3 (e.g. from another bus or dropped message) and epoch change.
	bus.Publish(DomainConfig) // seq 3
	ev4 := bus.Publish(DomainPaper, "p3")
	<-sub.C() // discard seq 3
	got4 := <-sub.C()
	obs4 := tracker.Observe(got4)
	if !obs4.Gap {
		t.Fatalf("expected gap on seq jump 2 -> 4, got %+v", obs4)
	}
	if !slices.Contains(obs4.ChangedDomains, DomainConfig) || !slices.Contains(obs4.ChangedDomains, DomainPaper) {
		t.Fatalf("expected both config and paper in changed domains, got %v", obs4.ChangedDomains)
	}
	if ev4.Seq != 4 {
		t.Fatalf("ev4.Seq = %d, want 4", ev4.Seq)
	}

	// epoch jump resets seq and generations so subsequent gaps are detected.
	t2 := NewGapTracker(Snapshot{Epoch: 1, Seq: 100, Generation: Generation{Paper: 50}})
	obsE2 := t2.Observe(Envelope{Epoch: 2, Seq: 1, Domain: DomainPaper, Generation: Generation{Paper: 1}})
	if !obsE2.Gap {
		t.Fatalf("expected gap on epoch 1 -> 2, got %+v", obsE2)
	}
	obsE2Seq3 := t2.Observe(Envelope{Epoch: 2, Seq: 3, Domain: DomainPaper, Generation: Generation{Paper: 3}})
	if !obsE2Seq3.Gap {
		t.Fatalf("expected gap on epoch 2 seq 1 -> 3 after epoch reset, got %+v", obsE2Seq3)
	}
}

func TestBusDropOnOverflowDoesNotBlockAndSignalsGap(t *testing.T) {
	bus := NewBus(Options{Epoch: 7})
	slowSub := bus.Subscribe(2)
	defer slowSub.Close()
	fastSub := bus.Subscribe(64)
	defer fastSub.Close()

	tracker := NewGapTracker(bus.Snapshot())

	const total = 50
	for i := range total {
		bus.Publish(DomainPaper, "p-common")
		if i%2 == 0 {
			bus.Publish(DomainJob, "j-common")
		}
	}

	if slowSub.Dropped() == 0 {
		t.Fatal("expected slow subscriber to drop events on overflow")
	}

	coalesced := slowSub.Drain()
	if len(coalesced) == 0 {
		t.Fatal("expected at least latest coalesced events from slow subscriber")
	}

	sawGap := false
	for _, ev := range coalesced {
		obs := tracker.Observe(ev)
		if obs.Gap {
			sawGap = true
		}
	}
	if !sawGap {
		t.Fatalf("slow subscriber should detect gap after overflow, got %+v", coalesced)
	}

	// Fast subscriber receives the full non-overflowed stream and coalesces cleanly.
	fastCoalesced := fastSub.Drain()
	if len(fastCoalesced) != 2 {
		t.Fatalf("expected 2 coalesced domain events (paper, job), got %d", len(fastCoalesced))
	}
}

func TestBusSinceAndEpochMismatch(t *testing.T) {
	bus := NewBus(Options{Epoch: 100, HistoryCap: 4})
	for range 6 {
		bus.Publish(DomainPaper, "p1")
	}

	// Seq 0 was evicted from 4-item ring -> gap.
	resGap := bus.Since(100, 0)
	if !resGap.Gap {
		t.Fatalf("expected gap for evicted seq, got %+v", resGap)
	}

	// Epoch mismatch -> gap.
	resEpoch := bus.Since(99, 5)
	if !resEpoch.Gap {
		t.Fatalf("expected gap for epoch mismatch, got %+v", resEpoch)
	}

	// Within window -> coalesced events, no gap.
	resOK := bus.Since(100, 3)
	if resOK.Gap || len(resOK.Events) != 1 || resOK.Events[0].Seq != 6 {
		t.Fatalf("unexpected Since(100, 3): %+v", resOK)
	}
}

func TestBusConcurrentPublishAndCloseRace(t *testing.T) {
	bus := NewBus(Options{Epoch: 1})
	var wg sync.WaitGroup

	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sub := bus.Subscribe(4)
			for range 50 {
				_ = sub.Drain()
			}
			sub.Close()
			sub.Close() // idempotent
		}()
	}

	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				bus.Publish(DomainPaper, "p1")
				bus.Publish(DomainJob, "j1")
			}
		}()
	}

	wg.Wait()
}

func TestScopedBusTagsEnvelopesWithLibraryID(t *testing.T) {
	bus := NewBus(Options{})
	sub := bus.Subscribe(8)
	defer sub.Close()

	a := bus.Scoped("lib-a")
	late := bus.Scoped("")
	a.Publish(DomainPaper, "p1")
	late.Publish(DomainJob) // id not bound yet: untagged
	late.BindLibrary("lib-b")
	late.Publish(DomainJob)
	bus.Publish(DomainConfig)

	want := []string{"lib-a", "", "lib-b", ""}
	for i, lib := range want {
		env := <-sub.C()
		if env.LibraryID != lib {
			t.Fatalf("envelope %d library = %q, want %q", i, env.LibraryID, lib)
		}
		if env.Seq != uint64(i+1) {
			t.Fatalf("scoped views must share one sequence: envelope %d seq = %d", i, env.Seq)
		}
	}
}

func TestCoalesceKeepsLibrariesApart(t *testing.T) {
	bus := NewBus(Options{})
	bus.Scoped("lib-a").Publish(DomainPaper, "p1")
	bus.Scoped("lib-b").Publish(DomainPaper, "p2")
	bus.Scoped("lib-a").Publish(DomainPaper, "p3")

	got := bus.Since(bus.Snapshot().Epoch, 0).Events
	if len(got) != 2 {
		t.Fatalf("coalesced = %+v, want one envelope per library", got)
	}
	ids := map[string][]string{}
	for _, env := range got {
		ids[env.LibraryID] = env.IDs
	}
	if len(ids["lib-a"]) != 2 || len(ids["lib-b"]) != 1 {
		t.Fatalf("ids by library = %v", ids)
	}
}

func TestPrivateEnvelopesStayLocalAndNeverMergeWithPublicOnes(t *testing.T) {
	bus := NewBus(Options{Epoch: 7, HistoryCap: 16}).Scoped("lib")
	bus.SetPrivacyClassifier(func(_ Domain, ids []string) map[string]bool {
		out := map[string]bool{}
		for _, id := range ids {
			if id == "priv" || id == "river:1" {
				out[id] = true
			}
		}
		return out
	})
	sub := bus.Subscribe(16)
	defer sub.Close()

	bus.Publish(DomainPaper, "pub")                  // public
	bus.Publish(DomainPaper, "priv")                 // private only
	bus.Publish(DomainPaper, "priv", "pub2")         // mixed: splits
	bus.PublishAbout(DomainJob, []string{"river:1"}) // id-less, private subject
	bus.PublishAbout(DomainJob, []string{"river:2"}) // id-less, public subject
	bus.PublishPrivate(DomainPaper)                  // unattributable tick

	var got []Envelope
	for len(got) < 7 {
		got = append(got, <-sub.C())
	}
	wantPrivate := []bool{false, true, true, false, true, false, true}
	for i, env := range got {
		if env.Private != wantPrivate[i] {
			t.Fatalf("envelope %d (%s %v) Private=%v, want %v", i, env.Domain, env.IDs, env.Private, wantPrivate[i])
		}
	}
	if !slices.Equal(got[2].IDs, []string{"priv"}) || !slices.Equal(got[3].IDs, []string{"pub2"}) {
		t.Fatalf("mixed publish did not split ids: %v / %v", got[2].IDs, got[3].IDs)
	}

	since := bus.Since(7, 0)
	var pubIDs, privIDs []string
	for _, env := range since.Events {
		if env.Domain != DomainPaper {
			continue
		}
		if env.Private {
			privIDs = append(privIDs, env.IDs...)
		} else {
			pubIDs = append(pubIDs, env.IDs...)
		}
	}
	slices.Sort(pubIDs)
	if !slices.Equal(pubIDs, []string{"pub", "pub2"}) || slices.Contains(pubIDs, "priv") {
		t.Fatalf("coalesced public ids = %v, private ids leaked in or lost; private=%v", pubIDs, privIDs)
	}
	if !slices.Contains(privIDs, "priv") {
		t.Fatalf("local consumers lost the private envelope: %v", privIDs)
	}
}
