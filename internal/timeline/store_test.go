package timeline

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/guaidao2/nullbyte/internal/store"
)

func newTimeline(t *testing.T) (*Store, string) {
	t.Helper()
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
	return tl, run.ID
}

func TestEnsureSchemaAddsPhaseToLegacyAssignments(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	// Simulate a database created before the phase column existed.
	if _, err := st.DB.Exec(`CREATE TABLE timeline_assignments (
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		id TEXT UNIQUE,
		run_id TEXT NOT NULL,
		target TEXT NOT NULL DEFAULT '',
		objective TEXT NOT NULL,
		context TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'pending',
		worker TEXT NOT NULL DEFAULT '',
		claimed_at TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`); err != nil {
		t.Fatal(err)
	}
	run, _, err := st.CreateRun(store.Run{Mode: "ctf", Target: "http://chal", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	// A row written before the migration must be backfilled with the default
	// phase, not left empty.
	if _, err := st.DB.Exec(`INSERT INTO timeline_assignments
		(id, run_id, target, objective, context, status, worker, claimed_at, created_at, updated_at)
		VALUES ('assign-legacy', ?, 'legacy', 'old work', '', 'done', 'w', '', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
		run.ID); err != nil {
		t.Fatal(err)
	}
	tl, err := New(st)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	assignment, err := tl.Assign(ctx, run.ID, AssignmentDraft{
		Target: "workspace", Objective: "inventory", Phase: AssignmentPhaseBootstrap,
	})
	if err != nil {
		t.Fatal(err)
	}
	if assignment.Phase != AssignmentPhaseBootstrap {
		t.Fatalf("phase = %q, want bootstrap", assignment.Phase)
	}
	stored, err := tl.Assignments(ctx, run.ID, "")
	if err != nil || len(stored) != 2 {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
	for _, item := range stored {
		if item.ID == "assign-legacy" && item.Phase != AssignmentPhaseSolve {
			t.Fatalf("legacy phase = %q, want solve", item.Phase)
		}
		if item.Phase != AssignmentPhaseSolve && item.Phase != AssignmentPhaseBootstrap {
			t.Fatalf("unexpected phase on %+v", item)
		}
	}
}

func TestReleaseOrphanedAssignments(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "finish", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "workspace", Objective: "work"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := tl.ClaimAssignment(ctx, runID, "dead-worker"); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	if err := tl.st.PauseRun(runID, store.PauseReasonRestart); err != nil {
		t.Fatal(err)
	}
	released, err := tl.ReleaseOrphanedAssignments(ctx)
	if err != nil || released != 1 {
		t.Fatalf("released = %d, %v", released, err)
	}
	pending, err := tl.Assignments(ctx, runID, AssignmentPending)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	if pending[0].Worker != "" || pending[0].ClaimedAt != "" {
		t.Fatalf("release did not clear the claim: %+v", pending[0])
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventAssignmentReleased}})
	if err != nil || len(events) != 1 {
		t.Fatalf("released events = %+v, %v", events, err)
	}
}

func TestTimelineAppendAndFilter(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.Append(ctx, Event{RunID: runID, Actor: "worker-a", Kind: EventMessage, Summary: "hello"}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Append(ctx, Event{RunID: runID, Actor: "worker-b", Kind: EventEvidence, Target: "http://chal/login", Summary: "200 OK"}); err != nil {
		t.Fatal(err)
	}
	all, err := tl.List(ctx, runID, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[0].Actor != "worker-a" || all[1].Kind != EventEvidence {
		t.Fatalf("timeline = %+v", all)
	}
	only, err := tl.List(ctx, runID, Filter{Kinds: []string{EventEvidence}})
	if err != nil {
		t.Fatal(err)
	}
	if len(only) != 1 || only[0].Target != "http://chal/login" {
		t.Fatalf("filtered = %+v", only)
	}
}

func TestListLimitReturnsNewest(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		if _, err := tl.Append(ctx, Event{RunID: runID, Actor: "w", Kind: EventMessage, Summary: fmt.Sprintf("e%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := tl.List(ctx, runID, Filter{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Summary != "e3" || got[1].Summary != "e4" {
		t.Fatalf("limit returned wrong slice: %+v", got)
	}
}

func TestListOrdersByInsertionSeqNotTimestamp(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	// Timestamps run backwards on purpose: insertion order (seq) must win.
	if _, err := tl.Append(ctx, Event{RunID: runID, Kind: EventMessage, Summary: "first", TS: "2020-01-01T00:00:02Z"}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Append(ctx, Event{RunID: runID, Kind: EventMessage, Summary: "second", TS: "2020-01-01T00:00:01Z"}); err != nil {
		t.Fatal(err)
	}
	got, err := tl.List(ctx, runID, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Summary != "first" || got[1].Summary != "second" {
		t.Fatalf("order should follow insertion seq, got %+v", got)
	}
}

func TestFindingsLimitReturnsNewest(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		if _, err := tl.AddFinding(ctx, Finding{
			RunID: runID, Kind: FindingLead, Title: fmt.Sprintf("f%d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := tl.Findings(ctx, runID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Title != "f2" || got[1].Title != "f3" {
		t.Fatalf("findings limit should return newest two in order, got %+v", got)
	}
}

func TestEnsureGoalIsIdempotent(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	first, err := tl.EnsureGoal(ctx, runID, "get flag", "verified")
	if err != nil {
		t.Fatal(err)
	}
	second, err := tl.EnsureGoal(ctx, runID, "get flag", "verified")
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID {
		t.Fatalf("EnsureGoal created two goals: %s vs %s", first.ID, second.ID)
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventGoal}})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("goal event count = %d, want 1", len(events))
	}
}

func TestFindingIsOnTimeline(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	evidence, err := tl.Append(ctx, Event{
		RunID: runID, Actor: "worker-a", Kind: EventEvidence, Target: "http://chal/upload",
		Summary: "upload accepted", Body: "HTTP 200, file reflected", Hash: "abc123",
	})
	if err != nil {
		t.Fatal(err)
	}
	finding, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "worker-a", Kind: FindingLead, Title: "possible upload bypass",
		Target: "http://chal/upload", Body: "extension filter may be bypassable",
		EvidenceIDs: []string{evidence.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	findings, err := tl.Findings(ctx, runID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].ID != finding.ID || len(findings[0].EvidenceIDs) != 1 {
		t.Fatalf("findings = %+v", findings)
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventFinding}})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].FindingID != finding.ID {
		t.Fatalf("finding event = %+v", events)
	}
}

func TestGoalAchieveAndReopenKeepsFindings(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", "flag{...} found and verified"); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "worker-a", Kind: FindingResult, Title: "parser mismatch",
		Target: "http://chal/render", Status: StatusConfirmed,
	}); err != nil {
		t.Fatal(err)
	}
	goal, err := tl.AchieveGoal(ctx, runID, "orchestrator", "flag verified")
	if err != nil {
		t.Fatal(err)
	}
	if goal.Status != GoalAchieved {
		t.Fatalf("goal = %+v", goal)
	}
	if _, err := tl.ReopenGoal(ctx, runID, "human", "flag was a decoy"); err != nil {
		t.Fatal(err)
	}
	reopened, err := tl.Goal(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.Status != GoalOpen || reopened.ReopenReason != "flag was a decoy" {
		t.Fatalf("reopened = %+v", reopened)
	}
	findings, err := tl.Findings(ctx, runID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 2 || findings[1].Kind != FindingCorrection {
		t.Fatalf("findings after reopen = %+v", findings)
	}
	events, err := tl.List(ctx, runID, Filter{Kinds: []string{EventGoalAchieved, EventGoalReopened}})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Kind != EventGoalAchieved || events[1].Kind != EventGoalReopened {
		t.Fatalf("goal events = %+v", events)
	}
}

func TestReopenRequiresAchievedGoal(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "get flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.ReopenGoal(ctx, runID, "human", "not done"); !errors.Is(err, ErrConflict) {
		t.Fatalf("reopen open goal = %v, want conflict", err)
	}
}
