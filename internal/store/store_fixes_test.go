package store_test

import (
	"context"
	"sync"
	"testing"

	"github.com/guaidao2/nullbyte/internal/store"
	"github.com/guaidao2/nullbyte/internal/timeline"
)

// Two first visitors of a run's conversation could both miss the SELECT and
// then collide on the unique session key. The loser must get the winner's row
// instead of a constraint error.
func TestEnsureSessionKeyConcurrent(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	run, _, err := st.CreateRun(store.Run{Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}

	const workers = 32
	ids := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			sess, err := st.EnsureSessionKey(run.ID, "run:"+run.ID)
			ids[index], errs[index] = sess.ID, err
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d: %v", i, err)
		}
	}
	for i := 1; i < workers; i++ {
		if ids[i] != ids[0] {
			t.Fatalf("session ids differ: %q vs %q", ids[0], ids[i])
		}
	}
}

// Deleting a project must take its timeline rows with it; otherwise findings,
// evidence bodies and credentials stay in the database after the UI said the
// project is gone.
func TestDeleteProjectRemovesTimelineRows(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	project, err := st.CreateProject(store.Project{Name: "keep-clean"})
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := st.CreateRun(store.Run{ProjectID: project.ID, Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tl, err := timeline.New(st)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Append(ctx, timeline.Event{RunID: run.ID, Kind: timeline.EventMessage, Summary: "secret output"}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, run.ID, timeline.AssignmentDraft{Objective: "probe"}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AddFinding(ctx, timeline.Finding{
		RunID: run.ID, Kind: timeline.FindingResult, Title: "flag", Body: "flag{secret}",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.EnsureGoal(ctx, run.ID, "get flag", ""); err != nil {
		t.Fatal(err)
	}

	if err := st.DeleteProject(project.ID); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`SELECT COUNT(*) FROM timeline_events WHERE run_id=?`,
		`SELECT COUNT(*) FROM timeline_findings WHERE run_id=?`,
		`SELECT COUNT(*) FROM timeline_assignments WHERE run_id=?`,
		`SELECT COUNT(*) FROM timeline_goals WHERE run_id=?`,
	} {
		var count int
		if err := st.DB.QueryRow(query, run.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("%s left %d row(s) after project delete", query, count)
		}
	}
}
