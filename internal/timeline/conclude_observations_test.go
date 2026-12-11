package timeline

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/guaidao2/nullbyte/internal/llm"
)

// TestConcludePromptCarriesSubtimelineDigest is the prompt-level half of the
// bootstrap-conclude fix: the tool-less conclusion must see what the timed-out
// run actually observed, not only the failure text.
func TestConcludePromptCarriesSubtimelineDigest(t *testing.T) {
	provider := &fakeProvider{responses: []llm.Response{{Content: `{
		"evidence":[],
		"findings":[
			{"kind":"asset","title":"stack","summary":"nginx 1.18 with PHP 7.4"},
			{"kind":"result","title":"invented solve","summary":"flag found"}
		],
		"note":"inventory only","done":false
	}`}}}
	worker := &AgentWorker{Provider: provider, Model: "test"}
	input := WorkerInput{
		Goal:       Goal{Description: "inventory the challenge"},
		Assignment: Assignment{ID: "asg-1", RunID: "run-1", Target: "http://chal", Objective: "recon"},
		Observations: []string{
			`[shell] args={"command":"curl -sI http://chal/"} -> HTTP/1.1 200 OK Server: nginx/1.18 (exit=0)`,
			`[shell] args={"command":"curl -s http://chal/index.php"} -> PHP/7.4.3 (exit=0)`,
		},
	}
	result, err := worker.Conclude(context.Background(), input, "assignment soft budget exceeded")
	if err != nil {
		t.Fatal(err)
	}
	if len(provider.requests) != 1 {
		t.Fatalf("provider calls = %d", len(provider.requests))
	}
	prompt := provider.requests[0].Messages[0].Content
	if !strings.Contains(prompt, "## Tool observations already made on this assignment") {
		t.Fatalf("conclude prompt missing observation section: %s", prompt)
	}
	for _, want := range []string{"curl -sI", "nginx/1.18", "PHP/7.4.3", "(exit=0)"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("conclude prompt missing %q: %s", want, prompt)
		}
	}
	system := provider.requests[0].System
	if !strings.Contains(system, `Never write kind "result"`) {
		t.Fatalf("conclude system prompt must forbid result findings: %s", system)
	}
	if !strings.Contains(system, "evidence ids are not required") {
		t.Fatalf("conclude system prompt must allow findings without evidence ids: %s", system)
	}
	// The asset survives; the invented result finding is filtered even though
	// the model emitted it.
	if len(result.Findings) != 1 || result.Findings[0].Kind != FindingAsset {
		t.Fatalf("findings = %+v, want only the asset", result.Findings)
	}
	if len(result.Evidence) != 0 {
		t.Fatalf("conclude must not produce evidence: %+v", result.Evidence)
	}
	if result.Done {
		t.Fatal("conclude must not claim the assignment solved")
	}
}

// TestConcludeWithoutObservationsKeepsOriginalBehavior pins the no-subtimeline
// case: the prompt says so explicitly and a note/negative conclusion still
// works exactly as before.
func TestConcludeWithoutObservationsKeepsOriginalBehavior(t *testing.T) {
	provider := &fakeProvider{responses: []llm.Response{{Content: `{
		"evidence":[],
		"findings":[{"kind":"negative","title":"此路不通: upload","summary":"endpoint never answered"}],
		"note":"no reachable target","done":false
	}`}}}
	worker := &AgentWorker{Provider: provider, Model: "test"}
	result, err := worker.Conclude(context.Background(), WorkerInput{
		Goal:       Goal{Description: "solve"},
		Assignment: Assignment{ID: "asg-2", RunID: "run-2", Target: "http://chal", Objective: "probe"},
	}, "worker timed out")
	if err != nil {
		t.Fatal(err)
	}
	prompt := provider.requests[0].Messages[0].Content
	if !strings.Contains(prompt, "(none recorded)") {
		t.Fatalf("prompt must state that no observations were recorded: %s", prompt)
	}
	if strings.Contains(prompt, "## Tool observations already made") {
		t.Fatalf("prompt must not pretend to have observations: %s", prompt)
	}
	if len(result.Findings) != 1 || result.Findings[0].Kind != FindingNegative {
		t.Fatalf("findings = %+v", result.Findings)
	}
	if result.Note != "no reachable target" {
		t.Fatalf("note = %q", result.Note)
	}
}

// TestConcludeObservationLinesAreBoundedAndChronological checks the digest
// helper: newest 40 kept, chronological order preserved, total text capped.
func TestConcludeObservationLinesAreBoundedAndChronological(t *testing.T) {
	events := make([]SubEvent, 0, 50)
	for i := 0; i < 50; i++ {
		events = append(events, SubEvent{
			Tool: "shell", ArgsSummary: "cmd-" + itoa(i), ResultSummary: "ok-" + itoa(i),
			ExitCode: i, HasExit: true,
		})
	}
	lines := concludeObservationLines(events)
	if len(lines) != MaxConcludeObservations {
		t.Fatalf("lines = %d, want %d", len(lines), MaxConcludeObservations)
	}
	if !strings.Contains(lines[0], "cmd-10") {
		t.Fatalf("oldest kept line = %q, want the event at index 10", lines[0])
	}
	if !strings.Contains(lines[len(lines)-1], "cmd-49") {
		t.Fatalf("newest line = %q", lines[len(lines)-1])
	}
	total := 0
	for _, line := range lines {
		total += len(line)
	}
	if total > MaxConcludeObservationChars {
		t.Fatalf("digest = %d chars, wants <= %d", total, MaxConcludeObservationChars)
	}

	// One oversized event must not push the digest past the cap.
	long := []SubEvent{{Tool: "shell", ArgsSummary: strings.Repeat("x", MaxConcludeObservationChars+100)}}
	if got := concludeObservationLines(long); len(got) != 0 {
		t.Fatalf("oversized event must be dropped, got %d lines", len(got))
	}
	if got := concludeObservationLines(nil); got != nil {
		t.Fatalf("empty subtimeline = %+v, want nil", got)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := make([]byte, 0, 4)
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

// capturingConcludingWorker records the WorkerInput the dispatcher hands to
// Conclude, so the test can assert the digest was collected from the
// subtimeline before the tool-less pass started.
type capturingConcludingWorker struct {
	input WorkerInput
}

func (w *capturingConcludingWorker) Run(_ context.Context, input WorkerInput) (WorkerResult, error) {
	if input.SoftBudgetRemaining == 0 {
		return WorkerResult{}, errors.New("soft deadline missing")
	}
	return WorkerResult{}, errors.New("wrap-up produced no result")
}

func (w *capturingConcludingWorker) Conclude(_ context.Context, input WorkerInput, _ string) (WorkerResult, error) {
	w.input = input
	return WorkerResult{Findings: []WorkerFinding{{
		Kind: FindingAsset, Title: "inventory", Target: input.Assignment.Target,
		Summary: "nginx + php",
	}}}, nil
}

// TestWorkerServiceCollectsSubtimelineBeforeConclude reproduces the failing
// shape: a run with tool observations whose assignment hits the soft budget.
// The conclusion must receive those observations, and its asset finding must
// land without any evidence row.
func TestWorkerServiceCollectsSubtimelineBeforeConclude(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "inventory the scope", ""); err != nil {
		t.Fatal(err)
	}
	assignment, err := tl.Assign(ctx, runID, AssignmentDraft{
		Target: "http://chal", Objective: "recon", Phase: AssignmentPhaseBootstrap,
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, tool := range []string{"shell", "http_request", "read_file"} {
		if _, err := tl.AppendSubEvent(ctx, SubEvent{
			RunID: runID, AssignmentID: assignment.ID, Tool: tool,
			ArgsSummary: "call-" + itoa(i), ResultSummary: "result-" + itoa(i),
			ExitCode: i, HasExit: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	worker := &capturingConcludingWorker{}
	service := &WorkerService{
		Store: tl, Worker: worker, BootstrapBudget: 20 * time.Millisecond,
		ConcludeTimeout: time.Second,
	}
	ran, err := service.RunOnce(ctx, runID, "bootstrap-worker")
	if err != nil || !ran {
		t.Fatalf("run once = %v, %v", ran, err)
	}
	if len(worker.input.Observations) != 3 {
		t.Fatalf("conclude observations = %+v, want 3 lines", worker.input.Observations)
	}
	if !strings.Contains(worker.input.Observations[0], "call-0") ||
		!strings.Contains(worker.input.Observations[2], "call-2") {
		t.Fatalf("observations are not chronological: %+v", worker.input.Observations)
	}
	if !strings.Contains(worker.input.Observations[1], "http_request") {
		t.Fatalf("observation lost its tool name: %+v", worker.input.Observations)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil || len(findings) != 1 {
		t.Fatalf("findings = %+v, %v", findings, err)
	}
	if findings[0].Kind != FindingAsset {
		t.Fatalf("finding kind = %q, want asset", findings[0].Kind)
	}
	evidence, err := tl.List(ctx, runID, Filter{Kinds: []string{EventEvidence}})
	if err != nil || len(evidence) != 0 {
		t.Fatalf("conclusion must not add evidence: %+v, %v", evidence, err)
	}
}

// TestConcludedAssetAndLeadWithoutEvidenceAreStored confirms the store does not
// reject evidence-less asset/lead conclusions, while a result finding (which
// does require evidence) is still dropped.
func TestConcludedAssetAndLeadWithoutEvidenceAreStored(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	if _, err := tl.EnsureGoal(ctx, runID, "finish", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Assign(ctx, runID, AssignmentDraft{Target: "http://chal", Objective: "probe"}); err != nil {
		t.Fatal(err)
	}
	worker := &fakeConcludingWorker{conclusion: WorkerResult{Findings: []WorkerFinding{
		{Kind: FindingAsset, Title: "stack", Summary: "nginx", Target: "http://chal"},
		{Kind: FindingLead, Title: "try /admin", Target: "http://chal"},
		{Kind: FindingResult, Title: "solved without evidence", Target: "http://chal"},
	}}}
	service := &WorkerService{Store: tl, Worker: worker}
	if ran, err := service.RunOnce(ctx, runID, "conclude-worker"); err != nil || !ran {
		t.Fatalf("run once = %v, %v", ran, err)
	}
	findings, err := tl.Findings(ctx, runID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 2 {
		t.Fatalf("findings = %+v, want asset+lead and no result", findings)
	}
	for _, finding := range findings {
		if finding.Kind == FindingResult {
			t.Fatalf("result finding without evidence was stored: %+v", finding)
		}
		if len(finding.EvidenceIDs) != 0 {
			t.Fatalf("concluded finding carries evidence ids: %+v", finding)
		}
	}
	evidence, err := tl.List(ctx, runID, Filter{Kinds: []string{EventEvidence}})
	if err != nil || len(evidence) != 0 {
		t.Fatalf("evidence = %+v, %v", evidence, err)
	}
}
