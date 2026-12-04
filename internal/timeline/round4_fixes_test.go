package timeline

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/llm"
	"github.com/guaidao2/nullbyte/internal/store"
)

// A recipient reading private raw must not leave it in the shared subtimeline,
// and no worker may read another assignment's console: together those are the
// two halves of the private-evidence leak.
func TestPrivateEvidenceReadIsNotPersistedAndSubtimelineIsScoped(t *testing.T) {
	tl, runID, _, private := newPrivateEvidenceFixture(t)
	ctx := context.Background()
	call := llm.ToolCall{
		Name:      "read_private_evidence",
		Arguments: json.RawMessage(`{"ids":["` + private.ID + `"]}`),
	}

	var observed []ToolEvent
	recipient := &workerExecutor{
		ownAssignmentID: "asg-b",
		onTool:          func(event ToolEvent) { observed = append(observed, event) },
		privateRead: func(callCtx context.Context, ids []string) ([]PrivateEvidence, error) {
			return tl.PrivateEvidenceForWorker(callCtx, runID, "worker-b", "asg-b", ids)
		},
	}
	out, err := recipient.Execute(ctx, call)
	if err != nil {
		t.Fatalf("recipient read failed: %v", err)
	}
	if !strings.Contains(out, "PRIVATE-RAW-BODY") {
		t.Fatalf("recipient did not receive the private raw: %s", out)
	}
	if len(observed) != 1 {
		t.Fatalf("tool observations = %+v", observed)
	}
	if !observed[0].Private {
		t.Fatalf("private read observation was not marked private: %+v", observed[0])
	}
	if observed[0].ResultSummary != "" || strings.Contains(observed[0].ArgsSummary, "PRIVATE-RAW-BODY") {
		t.Fatalf("private read leaked a summary into the console event: %+v", observed[0])
	}
	if _, written, err := persistToolObservation(ctx, tl, runID, "asg-b", observed[0], nil); err != nil || written {
		t.Fatalf("private observation was persisted: written=%v err=%v", written, err)
	}
	count, err := tl.SubEventCount(ctx, runID, "asg-b")
	if err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("private read left %d subtimeline rows", count)
	}

	// Another worker cannot read the recipient's console even with its
	// assignment id from the war room or a finding.
	other := &workerExecutor{ownAssignmentID: "asg-c"}
	other.readSub = func(assignmentID string, lastN int) (string, error) {
		events, err := tl.SubEvents(ctx, runID, assignmentID, lastN)
		if err != nil {
			return "", err
		}
		raw, err := json.Marshal(events)
		return string(raw), err
	}
	if _, err := other.Execute(ctx, callReadSubtimeline(`{"assignmentId":"asg-b","lastN":20}`)); err == nil {
		t.Fatal("another worker was allowed to read the recipient's assignment console")
	}
	raw, err := other.Execute(ctx, callReadSubtimeline(`{"lastN":20}`))
	if err != nil {
		t.Fatalf("own console read failed: %v", err)
	}
	if strings.Contains(raw, "PRIVATE-RAW-BODY") {
		t.Fatalf("private raw leaked through the console: %s", raw)
	}

	// The planner has no read_subtimeline tool at all.
	planner := NewTimelineTool(tl, runID, Goal{})
	for _, spec := range planner.Specs() {
		if spec.Name == "read_subtimeline" || spec.Name == "read_private_evidence" {
			t.Fatalf("planner was offered %q", spec.Name)
		}
	}
}

// A tampered middle event with a recomputed self-hash must still fail the chain
// after the one-time migration runs: migration may repair only a legacy prefix.
func TestTamperedMiddleEventIsNotLaunderedByMigration(t *testing.T) {
	for _, recompute := range []bool{false, true} {
		name := "stale-hash"
		if recompute {
			name = "recomputed-hash"
		}
		t.Run(name, func(t *testing.T) {
			tl, runID := newTimeline(t)
			ctx := context.Background()
			for _, body := range []string{"one", "two", "three"} {
				if _, err := tl.Append(ctx, Event{RunID: runID, Actor: "worker", Kind: EventEvidence, Body: body}); err != nil {
					t.Fatal(err)
				}
			}
			events, err := tl.List(ctx, runID, Filter{})
			if err != nil {
				t.Fatal(err)
			}
			if len(events) != 3 {
				t.Fatalf("events = %+v", events)
			}
			middle := events[1]
			middle.Body = "tampered"
			newHash := middle.Hash
			if recompute {
				newHash = hashEvent(middle.PrevHash, middle)
			}
			if _, err := tl.st.DB.Exec(`UPDATE timeline_events SET body=?, hash=? WHERE id=?`,
				middle.Body, newHash, middle.ID); err != nil {
				t.Fatal(err)
			}
			if err := tl.VerifyHashChain(ctx, runID); err == nil {
				t.Fatal("pre-migration verification should already fail")
			}
			// Simulate a DB that has not run the upgrade yet.
			resetHashMigration(t, tl)
			reopened, err := New(tl.st)
			if err != nil {
				t.Fatal(err)
			}
			if err := reopened.VerifyHashChain(ctx, runID); err == nil {
				t.Fatal("migration laundered the tampered middle event")
			}
			reopenedEvents, err := reopened.List(ctx, runID, Filter{})
			if err != nil {
				t.Fatal(err)
			}
			if len(reopenedEvents) != 3 || reopenedEvents[1].Hash != newHash {
				t.Fatalf("migration rewrote the hashed region: %+v", reopenedEvents)
			}
		})
	}
}

// The migration is one-time: after the marker commits, New never rescans or
// rewrites, a later legacy-looking row is not migrated, and a worker child
// process skips it entirely.
func TestHashMigrationRunsOnceAndIsIdempotent(t *testing.T) {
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
	if _, err := st.DB.Exec(`INSERT INTO timeline_events
		(id, run_id, ts, actor, kind, target, summary, body, evidence_ids, finding_id, hash, prev_hash)
		VALUES ('legacy-a', ?, '2026-01-01T00:00:00Z', 'old', 'evidence', '', '', 'raw', '[]', '', 'model-hash-a', '')`,
		run.ID); err != nil {
		t.Fatal(err)
	}
	resetHashMigration(t, tl)
	if _, err := New(st); err != nil {
		t.Fatal(err)
	}
	// Marker committed.
	var marker string
	if err := st.DB.QueryRow(`SELECT value FROM timeline_meta WHERE key=?`, hashMigrationMetaKey).Scan(&marker); err != nil {
		t.Fatalf("migration did not record its marker: %v", err)
	}
	// A row inserted after the marker is not migrated: the scan really ran once.
	if _, err := st.DB.Exec(`INSERT INTO timeline_events
		(id, run_id, ts, actor, kind, target, summary, body, evidence_ids, finding_id, hash, prev_hash)
		VALUES ('legacy-b', ?, '2026-01-01T00:00:01Z', 'old', 'evidence', '', '', 'raw2', '[]', '', 'model-hash-b', '')`,
		run.ID); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(st)
	if err != nil {
		t.Fatal(err)
	}
	events, err := reopened.List(context.Background(), run.ID, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[1].Hash != "model-hash-b" {
		t.Fatalf("second New migrated a row after the one-time marker: %+v", events)
	}
	// Re-running the upgrade (marker removed) is a no-op over migrated rows.
	if _, err := st.DB.Exec(`DELETE FROM timeline_events WHERE id='legacy-b'`); err != nil {
		t.Fatal(err)
	}
	events, err = reopened.List(context.Background(), run.ID, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	before := map[string]string{}
	for _, event := range events {
		before[event.ID] = event.Hash + "|" + event.PrevHash + "|" + event.LegacyHash
	}
	resetHashMigration(t, reopened)
	if _, err := New(st); err != nil {
		t.Fatal(err)
	}
	again, err := reopened.List(context.Background(), run.ID, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range again {
		if got := event.Hash + "|" + event.PrevHash + "|" + event.LegacyHash; got != before[event.ID] {
			t.Fatalf("idempotent re-run changed %s: %q -> %q", event.ID, before[event.ID], got)
		}
	}
}

// A genuine chain is never recomputed by the upgrade, even when the marker is
// reset: old hashes stay exactly as written.
func TestMigrationDoesNotRewriteGenuineChain(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	for _, body := range []string{"one", "two", "three"} {
		if _, err := tl.Append(ctx, Event{RunID: runID, Actor: "worker", Kind: EventEvidence, Body: body}); err != nil {
			t.Fatal(err)
		}
	}
	before, err := tl.List(ctx, runID, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	resetHashMigration(t, tl)
	reopened, err := New(tl.st)
	if err != nil {
		t.Fatal(err)
	}
	after, err := reopened.List(ctx, runID, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != len(after) {
		t.Fatalf("event count changed: %d -> %d", len(before), len(after))
	}
	for i := range before {
		if before[i].Hash != after[i].Hash || before[i].PrevHash != after[i].PrevHash || after[i].LegacyHash != "" {
			t.Fatalf("genuine chain row %d was rewritten: %+v -> %+v", i, before[i], after[i])
		}
	}
	if err := reopened.VerifyHashChain(ctx, runID); err != nil {
		t.Fatalf("verify after no-op migration: %v", err)
	}
}

// Worker child processes must not run the full-table upgrade; the dispatcher
// owns it. A pending marker stays pending after NewWorker.
func TestWorkerStoreSkipsHashMigration(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	run, _, err := st.CreateRun(store.Run{Mode: "ctf", Target: "http://chal", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := New(st)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`INSERT INTO timeline_events
		(id, run_id, ts, actor, kind, target, summary, body, evidence_ids, finding_id, hash, prev_hash)
		VALUES ('legacy-worker', ?, '2026-01-01T00:00:00Z', 'old', 'evidence', '', '', 'raw', '[]', '', 'model-hash', '')`,
		run.ID); err != nil {
		t.Fatal(err)
	}
	resetHashMigration(t, parent)
	workerStore, err := NewWorker(st)
	if err != nil {
		t.Fatal(err)
	}
	events, err := workerStore.List(context.Background(), run.ID, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Hash != "model-hash" {
		t.Fatalf("worker constructor ran the dispatcher migration: %+v", events)
	}
}

// Operator-key whitelist: ordinary MCP settings and paths must not be treated
// as credentials; a DSN credential and a header bearer token must be.
func TestOperatorSecretsKeyAllowlist(t *testing.T) {
	cfg := config.Config{
		MCP: []config.MCPServer{{
			Env: map[string]string{
				"AUTH_MODE":              "auto",
				"MONKEY":                 "banana",
				"KEYBOARD_LAYOUT":        "dvorak",
				"TOKENIZERS_PARALLELISM": "false",
				"PASSWORD_STORE_DIR":     "/home/op/.pwd",
				"GIT_AUTHOR_NAME":        "Jane",
				"DATABASE_URL":           "postgres://user:pass@host/db",
				"ANTHROPIC_API_KEY":      "sk-mcp-credential",
			},
			Headers: map[string]string{
				"Authorization": "Bearer mcp-header-token",
				"Content-Type":  "application/json",
			},
		}},
	}
	secrets := strings.Join(cfg.OperatorSecrets(), "\n")
	for _, unwanted := range []string{"auto", "banana", "dvorak", "false", "/home/op/.pwd", "Jane", "application/json"} {
		if strings.Contains(secrets, unwanted) {
			t.Fatalf("ordinary MCP value %q entered the secret set: %q", unwanted, secrets)
		}
	}
	for _, want := range []string{
		"postgres://user:pass@host/db", "sk-mcp-credential",
		"Bearer mcp-header-token", "mcp-header-token",
	} {
		if !strings.Contains(secrets, want) {
			t.Fatalf("credential %q missing from OperatorSecrets: %q", want, secrets)
		}
	}

	redactor := NewSecretRedactor(cfg.OperatorSecrets()...)
	ordinary := "AUTH_MODE=auto MONKEY=banana KEYBOARD_LAYOUT=dvorak TOKENIZERS_PARALLELISM=false path=/home/op/.pwd author=Jane"
	if got := redactor.Sanitize(ordinary, 500); got != ordinary {
		t.Fatalf("ordinary values were redacted: %q", got)
	}
	dsn := "db=postgres://user:pass@host/db"
	if got := redactor.Sanitize(dsn, 500); strings.Contains(got, "pass@host") {
		t.Fatalf("DSN credential leaked: %q", got)
	}
	if got := redactor.Sanitize("echoed mcp-header-token", 500); strings.Contains(got, "mcp-header-token") {
		t.Fatalf("bare bearer token leaked: %q", got)
	}

	// Target loot stays visible: JWT, Cookie and Basic credentials.
	loot := `Authorization: Basic dXNlcjpwYXNz; Cookie: session=abc123; jwt=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJhZG1pbiJ9.sig`
	if got := redactor.Sanitize(loot, 500); got != loot {
		t.Fatalf("target loot was redacted: %q", got)
	}
}

// Only long secrets get encoded variants, and those variants must still catch
// real-world URL/base64 renderings.
func TestEncodedVariantsAreLongOnly(t *testing.T) {
	long := "sk-operator/with+chars"
	redactor := NewSecretRedactor(long)
	for _, variant := range []string{
		long,
		url.QueryEscape(long),
		base64.StdEncoding.EncodeToString([]byte(long)),
	} {
		if got := redactor.Sanitize("value="+variant, 500); strings.Contains(got, variant) {
			t.Fatalf("encoded operator value %q leaked: %q", variant, got)
		}
	}
	// A short secret keeps a literal match but gets no variants that could
	// mangle unrelated base64 loot.
	short := NewSecretRedactor("abcd")
	if got := short.Sanitize("abcd", 100); strings.Contains(got, "abcd") {
		t.Fatalf("short secret literal was not redacted: %q", got)
	}
}
