package timeline

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/guaidao2/nullbyte/internal/llm"
)

// A tool-less conclusion can only write asset/lead/negative/correction without
// evidence. Its text may mention a flag-shaped string, but that string is an
// unverified lead: it must not appear in CapturedFlags, must not create a
// goal_candidate, and the planner must see it marked as unverified.
func TestConcludeAssetFlagIsNotCaptured(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "capture the flag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "http://chal", Objective: "recon"}); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := tl.ClaimAssignment(ctx, runID, "w1")
	if err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	provider := &fakeProvider{responses: []llm.Response{{Content: `{
		"evidence":[],
		"findings":[
			{"kind":"asset","title":"stack + goal flag","summary":"nginx; goal flag{FORGED_BY_CONCLUDE}","factKind":"flag","data":{"flag":"flag{FORGED_BY_CONCLUDE}"}},
			{"kind":"lead","title":"next","summary":"maybe alpha{FORGED_LEAD} in admin"}
		],
		"note":"inventory only","done":false
	}`}}}
	worker := &AgentWorker{Provider: provider, Model: "test"}
	conclusion, err := worker.Conclude(ctx, WorkerInput{
		Goal:       Goal{Description: "capture the flag"},
		Assignment: claimed,
	}, "assignment soft budget exceeded")
	if err != nil {
		t.Fatal(err)
	}
	service := &WorkerService{Store: tl}
	if _, err := service.applyConcluded(ctx, runID, "w1", claimed, conclusion, "assignment soft budget exceeded"); err != nil {
		t.Fatal(err)
	}

	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 2 {
		t.Fatalf("findings = %+v, want the two concluded findings", findings)
	}
	for _, finding := range findings {
		if !findingIsUnverifiedConclusion(finding) {
			t.Fatalf("concluded finding is not marked unverified: %+v", finding)
		}
		if !finding.Unverified {
			t.Fatalf("concluded finding reads verified: %+v", finding)
		}
	}
	flags, err := tl.CapturedFlags(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	for _, flag := range flags {
		if strings.Contains(flag, "FORGED") {
			t.Fatalf("conclude-forged flag was listed as captured: %v", flags)
		}
	}
	// The planner may read the text, but only as an unverified lead.
	plannerText := planInputText(PlanInput{
		Goal: Goal{Description: "capture the flag"}, Findings: findings,
	})
	if !strings.Contains(plannerText, findingUnverifiedLabel) {
		t.Fatalf("planner text did not mark the conclusion as unverified: %s", plannerText)
	}
	candidates, err := tl.List(ctx, runID, Filter{Kinds: []string{EventGoalCandidate}})
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 0 {
		t.Fatalf("conclude created a goal candidate: %+v", candidates)
	}

	// A genuinely evidence-backed result still counts.
	evidence, err := tl.Append(ctx, Event{
		RunID: runID, Actor: "w2", Kind: EventEvidence,
		Summary: "console output", Body: "the real one: flag{REAL_CAPTURE}",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tl.AddFinding(ctx, Finding{
		RunID: runID, Actor: "w2", Kind: FindingResult, Title: "solved",
		Summary: "flag{REAL_CAPTURE}", Target: "http://chal", FactKind: "flag",
		EvidenceIDs: []string{evidence.ID},
	}); err != nil {
		t.Fatal(err)
	}
	flags, err = tl.CapturedFlags(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(flags, ",")
	if !strings.Contains(joined, "flag{REAL_CAPTURE}") {
		t.Fatalf("evidence-backed flag missing: %v", flags)
	}
	if strings.Contains(joined, "FORGED") {
		t.Fatalf("forged flag leaked into captured flags: %v", flags)
	}
}

// Conclude and repairResult must use the streaming transport policy, so a dead
// provider fails on the stream retry budget instead of the legacy 10 x 300s
// Chat path.
func TestConcludeAndRepairUseStreamRetryBudget(t *testing.T) {
	newProvider := func(attempts *atomic.Int32) *llm.OpenAI {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(srv.Close)
		return llm.NewOpenAI(llm.Config{
			BaseURL: srv.URL, Model: "m",
			Stream: llm.StreamConfig{
				FirstTokenTimeout: time.Second,
				MaxRetries:        5,
				RetryBudget:       40 * time.Millisecond,
			},
		}, srv.Client())
	}

	var concludeAttempts atomic.Int32
	worker := &AgentWorker{Provider: newProvider(&concludeAttempts), Model: "m"}
	input := WorkerInput{
		Goal:       Goal{Description: "recon"},
		Assignment: Assignment{ID: "asg-1", RunID: "run-1", Target: "http://chal", Objective: "recon"},
	}
	_, err := worker.Conclude(context.Background(), input, "worker timed out")
	if err == nil {
		t.Fatal("conclude should fail when the provider is down")
	}
	if !strings.Contains(err.Error(), "stream retry budget") {
		t.Fatalf("conclude error = %v; want the streaming retry-budget path", err)
	}
	if got := concludeAttempts.Load(); got == 0 || got >= 10 {
		t.Fatalf("conclude attempts = %d; want stream retries, not the legacy 10-attempt path", got)
	}

	var repairAttempts atomic.Int32
	repairWorker := &AgentWorker{Provider: newProvider(&repairAttempts), Model: "m"}
	_, err = repairWorker.repairResult(context.Background(), input, "", "not json", errors.New("bad json"))
	if err == nil {
		t.Fatal("repair should fail when the provider is down")
	}
	if !strings.Contains(err.Error(), "stream retry budget") {
		t.Fatalf("repair error = %v; want the streaming retry-budget path", err)
	}
	if got := repairAttempts.Load(); got == 0 || got >= 10 {
		t.Fatalf("repair attempts = %d; want stream retries, not the legacy 10-attempt path", got)
	}
}

// Upgrading a database that still has legacy read_private_evidence subtimeline
// rows must mark them private, and the conclude digest must skip them. New
// private rows are skipped by the same read filter.
func TestLegacyPrivateReadSubEventIsExcludedFromDigest(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "http://chal", Objective: "recon"}); err != nil {
		t.Fatal(err)
	}
	assignment, err := tl.Assignments(ctx, runID, "")
	if err != nil || len(assignment) != 1 {
		t.Fatalf("assignments = %+v, %v", assignment, err)
	}
	assignmentID := assignment[0].ID

	// Simulate a row written by an old build, before the private persistence
	// boundary existed: tool=read_private_evidence and the raw result visible.
	if _, err := tl.st.DB.Exec(`INSERT INTO timeline_sub_events
		(id, run_id, assignment_id, ts, tool, args_summary, result_summary,
		 exit_code, has_exit, stdout_bytes, stderr_bytes, duration_ms, raw_sha256, error)
		VALUES ('sub-legacy-private', ?, ?, ?, 'read_private_evidence', '{"ids":["pev-1"]}',
			'PRIVATE-RAW mysql://root:S3cr3t@db', 0, 0, 0, 0, 0, '', '')`,
		runID, assignmentID, now()); err != nil {
		t.Fatal(err)
	}
	// Re-open through New to run the upgrade migration.
	tl, err = New(tl.st)
	if err != nil {
		t.Fatal(err)
	}
	service := &WorkerService{Store: tl}
	if digest := service.concludeObservationDigest(ctx, runID, assignmentID); len(digest) != 0 {
		t.Fatalf("legacy private row entered the conclude digest: %+v", digest)
	}
	if events, err := tl.SubEvents(ctx, runID, assignmentID, 0); err != nil || len(events) != 0 {
		t.Fatalf("legacy private row is still readable: %+v, %v", events, err)
	}

	// A public row still reaches the digest.
	if _, err := tl.AppendSubEvent(ctx, SubEvent{
		RunID: runID, AssignmentID: assignmentID, Tool: "shell",
		ArgsSummary: "curl", ResultSummary: "HTTP/1.1 200 OK",
	}); err != nil {
		t.Fatal(err)
	}
	// A private row inserted directly is filtered by the read path too.
	if _, err := tl.AppendSubEvent(ctx, SubEvent{
		RunID: runID, AssignmentID: assignmentID, Tool: "read_private_evidence",
		ResultSummary: "SECOND-PRIVATE-RAW", Private: true,
	}); err != nil {
		t.Fatal(err)
	}
	digest := service.concludeObservationDigest(ctx, runID, assignmentID)
	if len(digest) != 1 || !strings.Contains(digest[0], "HTTP/1.1 200 OK") {
		t.Fatalf("digest = %+v, want only the public row", digest)
	}
	for _, line := range digest {
		if strings.Contains(line, "PRIVATE") {
			t.Fatalf("private raw leaked into the digest: %+v", digest)
		}
	}
}

// The observation budget is counted on the rendered prompt text (prefix and
// newlines included) in Unicode code points, and the newest lines win.
func TestConcludeObservationCapCountsRenderedRunes(t *testing.T) {
	// 40 multi-line observations whose rendered total is far above the cap:
	// the oldest ones must be dropped, the newest kept, in order.
	payload := strings.Repeat("a", 380)
	events := make([]SubEvent, 0, 40)
	for i := 0; i < 40; i++ {
		events = append(events, SubEvent{
			Tool: "shell", ArgsSummary: "cmd-" + itoa(i),
			ResultSummary: payload + "-" + itoa(i),
		})
	}
	lines := concludeObservationLines(events)
	if len(lines) == 0 || len(lines) >= 40 {
		t.Fatalf("lines = %d; want a bounded subset of 40", len(lines))
	}
	if !strings.Contains(lines[len(lines)-1], "-39") {
		t.Fatalf("newest line was dropped: %q", lines[len(lines)-1])
	}
	if strings.Contains(lines[0], "-0 ") || strings.HasSuffix(lines[0], "-0") {
		t.Fatalf("oldest line should have been dropped: %q", lines[0])
	}
	if got := renderedObservationRunes(lines); got > MaxConcludeObservationChars {
		t.Fatalf("rendered digest = %d runes, want <= %d", got, MaxConcludeObservationChars)
	}

	// CJK text counts per character, not per byte. 20 x 400 runes fits the
	// budget (about 8.4k runes) even though its byte length is ~25k.
	cjk := strings.Repeat("测", 400)
	cjkEvents := make([]SubEvent, 0, 20)
	for i := 0; i < 20; i++ {
		cjkEvents = append(cjkEvents, SubEvent{
			Tool: "shell", ArgsSummary: "cmd-" + itoa(i), ResultSummary: cjk,
		})
	}
	cjkLines := concludeObservationLines(cjkEvents)
	if len(cjkLines) != 20 {
		t.Fatalf("CJK lines = %d, want all 20 (rune budget, not byte budget)", len(cjkLines))
	}
	rawBytes := 0
	for _, line := range cjkLines {
		rawBytes += len(line)
	}
	if rawBytes <= MaxConcludeObservationChars {
		t.Fatalf("CJK fixture raw bytes = %d, want beyond the byte cap to prove rune semantics", rawBytes)
	}
	if got := renderedObservationRunes(cjkLines); got > MaxConcludeObservationChars {
		t.Fatalf("CJK rendered digest = %d runes, want <= %d", got, MaxConcludeObservationChars)
	}

	// A single oversized line is skipped; older lines are still kept.
	withOversized := append(append([]SubEvent{}, events[:3]...), SubEvent{
		Tool: "shell", ResultSummary: strings.Repeat("z", MaxConcludeObservationChars+100),
	})
	kept := concludeObservationLines(withOversized)
	if len(kept) != 3 {
		t.Fatalf("kept = %d; a single oversized newest line must not clear older lines", len(kept))
	}
	for _, line := range kept {
		if strings.Contains(line, strings.Repeat("z", 50)) {
			t.Fatalf("oversized line was not skipped: %q", line)
		}
	}

	// The final prompt text never exceeds the cap either.
	many := make([]string, 0, 40)
	for i := 0; i < 40; i++ {
		many = append(many, "[shell] args=cmd-"+itoa(i)+" -> "+payload+"-"+itoa(i))
	}
	rendered := observationDigestText(many)
	if got := utf8.RuneCountInString(rendered); got > MaxConcludeObservationChars {
		t.Fatalf("rendered prompt digest = %d runes, want <= %d", got, MaxConcludeObservationChars)
	}
	if !strings.Contains(rendered, "-39") {
		t.Fatalf("rendered digest dropped the newest line: %q", rendered)
	}
}

// renderedObservationRunes is the exact prompt cost of a set of lines as
// observationDigestText renders them: "- " + text + "\n" per line, with the
// final newline omitted by the join.
func renderedObservationRunes(lines []string) int {
	total := 0
	for _, line := range lines {
		total += observationLineCost(line)
	}
	if total > 0 {
		total-- // the last line has no trailing newline
	}
	return total
}
