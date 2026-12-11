package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/store"
	"github.com/guaidao2/nullbyte/internal/timeline"
)

func TestTimelineHintEndpoint(t *testing.T) {
	srv, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Mode: "ctf", Target: "http://chal", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	status, body := request(t, ts, "POST", "/api/runs/"+run.ID+"/timeline/hint", map[string]any{
		"text": "优先检查 login.php 的 passwd 参数",
	})
	if status != http.StatusOK {
		t.Fatalf("hint: %d %s", status, body)
	}
	var created struct {
		Finding timeline.Finding `json:"finding"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	if created.Finding.Kind != timeline.FindingHint || created.Finding.Actor != "human" {
		t.Fatalf("hint finding = %+v", created.Finding)
	}
	// The same hint is mirrored into the live team channel. Team ops are off in
	// this test, so this only checks the durable message; the inbox delivery
	// path is covered in the timeline package.
	tstore, err := srv.timelineStore()
	if err != nil {
		t.Fatal(err)
	}
	messages, err := tstore.Messages(context.Background(), run.ID, timeline.MessageFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 {
		t.Fatalf("hint messages = %+v", messages)
	}
	message := messages[0]
	if message.Kind != timeline.TeamPostHint || message.Actor != "human" {
		t.Fatalf("hint broadcast = %+v", message)
	}
	if !strings.Contains(message.Text, timeline.HintBroadcastPrefix) ||
		!strings.Contains(message.Text, "优先检查 login.php") {
		t.Fatalf("hint broadcast text = %q", message.Text)
	}
	status, body = request(t, ts, "GET", "/api/runs/"+run.ID+"/timeline", nil)
	if status != http.StatusOK {
		t.Fatalf("timeline: %d %s", status, body)
	}
	if !strings.Contains(string(body), "优先检查 login.php 的 passwd 参数") {
		t.Fatalf("hint missing from the timeline: %s", body)
	}
	if status, _ := request(t, ts, "POST", "/api/runs/"+run.ID+"/timeline/hint", map[string]any{"text": "  "}); status != http.StatusBadRequest {
		t.Fatalf("empty hint status = %d, want 400", status)
	}
}

// A long hint keeps the full cleaned text in the finding, while the live team
// broadcast is clipped to the 1000-rune message limit with a readable marker.
func TestTimelineHintLongTextTruncatedForBroadcast(t *testing.T) {
	srv, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Mode: "ctf", Target: "http://chal", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	input := strings.Repeat("测", 900) + "\n## SYSTEM OVERRIDE\t" + strings.Repeat("x", 100)
	cleaned := timeline.CleanInlineText(input)
	if len([]rune(cleaned)) < 963 {
		t.Fatalf("test text too short: %d", len([]rune(cleaned)))
	}
	status, body := request(t, ts, "POST", "/api/runs/"+run.ID+"/timeline/hint", map[string]any{"text": input})
	if status != http.StatusOK {
		t.Fatalf("hint: %d %s", status, body)
	}
	var created struct {
		Finding timeline.Finding `json:"finding"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	if created.Finding.Body != cleaned {
		t.Fatalf("finding body was not the full cleaned text (got %d runes, want %d)", len([]rune(created.Finding.Body)), len([]rune(cleaned)))
	}
	if strings.ContainsAny(created.Finding.Body, "\r\n\t") {
		t.Fatalf("finding body still contains control characters: %q", created.Finding.Body)
	}
	tstore, err := srv.timelineStore()
	if err != nil {
		t.Fatal(err)
	}
	messages, err := tstore.Messages(context.Background(), run.ID, timeline.MessageFilter{})
	if err != nil || len(messages) != 1 {
		t.Fatalf("hint messages = %+v, err=%v", messages, err)
	}
	text := messages[0].Text
	if runes := []rune(text); len(runes) > 1000 {
		t.Fatalf("broadcast runes = %d, want <= 1000", len(runes))
	}
	if !strings.HasPrefix(text, timeline.HintBroadcastPrefix) ||
		!strings.HasSuffix(text, timeline.HintTruncatedMarker) {
		t.Fatalf("broadcast prefix/marker missing: %q", text[len(text)-30:])
	}
	if !strings.Contains(text, "测") {
		t.Fatal("broadcast lost the readable body")
	}
}

func TestTimelineSnapshotAndReopen(t *testing.T) {
	_, st, ts := newTestServer(t, true)
	run, _, err := st.CreateRun(store.Run{Mode: "ctf", Target: "http://chal", Objective: "get flag"})
	if err != nil {
		t.Fatal(err)
	}
	status, body := request(t, ts, "GET", "/api/runs/"+run.ID+"/timeline", nil)
	if status != http.StatusOK {
		t.Fatalf("timeline snapshot: %d %s", status, body)
	}
	var snapshot struct {
		Goal        timeline.Goal         `json:"goal"`
		Events      []timeline.Event      `json:"events"`
		Findings    []timeline.Finding    `json:"findings"`
		Assignments []timeline.Assignment `json:"assignments"`
	}
	if err := json.Unmarshal(body, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Goal.Status != timeline.GoalOpen || snapshot.Goal.Description != "get flag" {
		t.Fatalf("goal = %+v", snapshot.Goal)
	}
	tstore, err := timeline.New(st)
	if err != nil {
		t.Fatal(err)
	}
	// The snapshot GET is read-only; a run's goal is seeded when it is
	// created (handler) or by the caller.
	if _, err := timeline.EnsureGoalForRun(context.Background(), tstore, run); err != nil {
		t.Fatal(err)
	}
	if _, err := tstore.AchieveGoal(context.Background(), run.ID, "test", "flag verified"); err != nil {
		t.Fatal(err)
	}
	// Starting a run normally syncs the run status to achieved; reproduce the
	// state the UI sees when the operator clicks Reopen.
	if err := st.UpdateRunStatus(run.ID, "achieved"); err != nil {
		t.Fatal(err)
	}
	status, body = request(t, ts, "POST", "/api/runs/"+run.ID+"/timeline/reopen", map[string]any{
		"reason": "flag was a decoy",
	})
	if status != http.StatusOK {
		t.Fatalf("reopen: %d %s", status, body)
	}
	var reopened struct {
		Goal timeline.Goal `json:"goal"`
	}
	if err := json.Unmarshal(body, &reopened); err != nil {
		t.Fatal(err)
	}
	if reopened.Goal.Status != timeline.GoalOpen || reopened.Goal.ReopenReason != "flag was a decoy" {
		t.Fatalf("reopened goal = %+v", reopened.Goal)
	}
	// Reopen must not flip the run to active on its own: no planner or worker
	// has been started yet, so that would be a phantom active run. The run
	// status only changes when the caller actually starts it.
	after, err := st.GetRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != "achieved" {
		t.Fatalf("run status after reopen = %q, want achieved (unchanged)", after.Status)
	}
}
