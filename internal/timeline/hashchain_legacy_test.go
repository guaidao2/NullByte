package timeline

import (
	"context"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/store"
)

// resetHashMigration simulates a database written before the one-time upgrade:
// the schema exists, but the migration marker has not been written yet.
func resetHashMigration(t *testing.T, tl *Store) {
	t.Helper()
	if _, err := tl.st.DB.Exec(`DELETE FROM timeline_meta WHERE key=?`, hashMigrationMetaKey); err != nil {
		t.Fatalf("reset hash migration marker: %v", err)
	}
}

// A pre-chain DB row could carry a model-authored (non-hex) hash. Migration
// must move it to legacy_hash and clear hash/prev_hash, so the chain starts at
// the first system-computed digest and VerifyChain does not report tampering.
func TestLegacyModelHashIsMigratedOutOfChain(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	run, _, err := st.CreateRun(store.Run{Mode: "ctf", Target: "http://chal", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	tl, err := New(st)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an old worker result: the model-supplied hash was stored verbatim.
	if _, err := st.DB.Exec(`INSERT INTO timeline_events
		(id, run_id, ts, actor, kind, target, summary, body, evidence_ids, finding_id, hash, prev_hash)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		"legacy-event", run.ID, now(), "old-worker", EventEvidence, "", "legacy evidence",
		"raw body", "[]", "", "model-controlled-hash", ""); err != nil {
		t.Fatal(err)
	}
	// Re-open through New to run the upgrade migration.
	resetHashMigration(t, tl)
	tl, err = New(st)
	if err != nil {
		t.Fatal(err)
	}
	events, err := tl.List(context.Background(), run.ID, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("events = %+v", events)
	}
	if events[0].Hash != "" || events[0].PrevHash != "" {
		t.Fatalf("legacy hash stayed in the chain fields: %+v", events[0])
	}
	if events[0].LegacyHash != "model-controlled-hash" {
		t.Fatalf("legacy hash was not preserved for audit: %+v", events[0])
	}
	// The next real event starts a fresh chain at prev_hash="".
	appended, err := tl.Append(context.Background(), Event{
		RunID: run.ID, Actor: "worker", Kind: EventEvidence, Summary: "new", Body: "new body",
	})
	if err != nil {
		t.Fatal(err)
	}
	if appended.PrevHash != "" {
		t.Fatalf("chain started from a legacy hash: %+v", appended)
	}
	if err := tl.VerifyHashChain(context.Background(), run.ID); err != nil {
		t.Fatalf("upgraded chain failed verification: %v", err)
	}
}

// VerifyChain tolerates legacy rows (empty hash, or a hash preserved in
// legacy_hash) only before the chain starts. A legacy value inside the hashed
// region is a real gap.
func TestVerifyChainSkipsLegacyPrefixOnly(t *testing.T) {
	newEvent := Event{
		ID: "e2", RunID: "r1", TS: "t2", Actor: "worker", Kind: EventEvidence,
		Summary: "new", Body: "body", EvidenceIDs: []string{},
	}
	newEvent.Hash = hashEvent("", newEvent)
	if err := VerifyChain([]Event{
		{ID: "e1", RunID: "r1", TS: "t1", Actor: "old", Kind: EventEvidence, LegacyHash: "legacy-model-hash"},
		newEvent,
	}); err != nil {
		t.Fatalf("legacy prefix rejected: %v", err)
	}
	if err := VerifyChain([]Event{
		newEvent,
		{ID: "e3", RunID: "r1", TS: "t3", Actor: "old", Kind: EventEvidence, LegacyHash: "legacy-model-hash"},
	}); err == nil {
		t.Fatal("a legacy hash after the chain started must be a gap")
	}
}

// The old worker accepted a model-supplied hash verbatim. A model may return a
// real-looking 64-char lowercase sha256, so migration cannot decide by shape:
// the row must fail hashEvent validation, move to legacy_hash, and leave a
// verifiable chain behind.
func TestLegacy64HexModelHashIsMigratedOutOfChain(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	run, _, err := st.CreateRun(store.Run{Mode: "ctf", Target: "http://chal", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	tl, err := New(st)
	if err != nil {
		t.Fatal(err)
	}
	modelHash := strings.Repeat("ab", 32)
	if _, err := st.DB.Exec(`INSERT INTO timeline_events
		(id, run_id, ts, actor, kind, target, summary, body, evidence_ids, finding_id, hash, prev_hash)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		"legacy64", run.ID, now(), "old-worker", EventEvidence, "", "legacy evidence",
		"raw body", "[]", "", modelHash, ""); err != nil {
		t.Fatal(err)
	}
	resetHashMigration(t, tl)
	tl, err = New(st)
	if err != nil {
		t.Fatal(err)
	}
	events, err := tl.List(context.Background(), run.ID, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("events = %+v", events)
	}
	if events[0].Hash != "" || events[0].PrevHash != "" {
		t.Fatalf("64-hex legacy hash stayed in the chain fields: %+v", events[0])
	}
	if events[0].LegacyHash != modelHash {
		t.Fatalf("64-hex legacy hash was not preserved: %+v", events[0])
	}
	appended, err := tl.Append(context.Background(), Event{
		RunID: run.ID, Actor: "worker", Kind: EventEvidence, Summary: "new", Body: "new body",
	})
	if err != nil {
		t.Fatal(err)
	}
	if appended.PrevHash != "" {
		t.Fatalf("chain started from the 64-hex legacy hash: %+v", appended)
	}
	if err := tl.VerifyHashChain(context.Background(), run.ID); err != nil {
		t.Fatalf("upgraded chain failed verification: %v", err)
	}
}

// A DB upgraded while the bug was live can have system events chained onto a
// legacy 64-hex origin. Migration must demote the origin and re-anchor the real
// chain instead of leaving every later event unverifiable.
func TestLegacy64HexOriginReanchorsFollowingChain(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	run, _, err := st.CreateRun(store.Run{Mode: "ctf", Target: "http://chal", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	tl, err := New(st)
	if err != nil {
		t.Fatal(err)
	}
	modelHash := strings.Repeat("cd", 32)
	if _, err := st.DB.Exec(`INSERT INTO timeline_events
		(id, run_id, ts, actor, kind, target, summary, body, evidence_ids, finding_id, hash, prev_hash)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		"legacy-origin", run.ID, now(), "old-worker", EventEvidence, "", "legacy evidence",
		"raw body", "[]", "", modelHash, ""); err != nil {
		t.Fatal(err)
	}
	// Simulate 87290fa appending system events on top of the unmigrated origin.
	linked := Event{
		ID: "event-linked", RunID: run.ID, TS: now(), Actor: "worker",
		Kind: EventEvidence, Summary: "after upgrade", Body: "linked body", EvidenceIDs: []string{},
	}
	linked.PrevHash = modelHash
	linked.Hash = hashEvent(modelHash, linked)
	insertLinked := func(event Event) {
		t.Helper()
		if _, err := st.DB.Exec(`INSERT INTO timeline_events
			(id, run_id, ts, actor, kind, target, summary, body, evidence_ids, finding_id, hash, prev_hash)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			event.ID, event.RunID, event.TS, event.Actor, event.Kind, event.Target,
			event.Summary, event.Body, "[]", event.FindingID, event.Hash, event.PrevHash); err != nil {
			t.Fatal(err)
		}
	}
	insertLinked(linked)
	// A second real link proves the repaired chain stays contiguous.
	linked2 := Event{
		ID: "event-linked-2", RunID: run.ID, TS: now(), Actor: "worker",
		Kind: EventEvidence, Summary: "after upgrade 2", Body: "linked body 2", EvidenceIDs: []string{},
	}
	linked2.PrevHash = linked.Hash
	linked2.Hash = hashEvent(linked.Hash, linked2)
	insertLinked(linked2)
	resetHashMigration(t, tl)
	tl, err = New(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := tl.VerifyHashChain(context.Background(), run.ID); err != nil {
		t.Fatalf("re-anchored chain failed verification: %v", err)
	}
	events, err := tl.List(context.Background(), run.ID, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 {
		t.Fatalf("events = %+v", events)
	}
	if events[0].Hash != "" || events[0].LegacyHash != modelHash {
		t.Fatalf("origin was not demoted: %+v", events[0])
	}
	for i, want := range []string{linked.Hash, linked2.Hash} {
		event := events[i+1]
		if event.Hash == want {
			t.Fatalf("re-anchored row %d kept its old chain hash: %+v", i+1, event)
		}
		if event.LegacyHash != want {
			t.Fatalf("re-anchored row %d did not preserve its old hash in legacy_hash: %+v", i+1, event)
		}
	}
	if events[1].PrevHash != "" {
		t.Fatalf("first real link prev_hash = %q, want empty", events[1].PrevHash)
	}
	if events[2].PrevHash != events[1].Hash {
		t.Fatalf("second real link prev_hash = %q, want %q", events[2].PrevHash, events[1].Hash)
	}
}
