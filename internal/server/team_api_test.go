package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/guaidao2/nullbyte/internal/store"
	"github.com/guaidao2/nullbyte/internal/timeline"
)

func TestTeamMessagesEndpointIsBoundedAndPrivateAware(t *testing.T) {
	srv, st, ts := newTestServer(t, false)
	run, _, err := st.CreateRun(store.Run{Target: "chal.test", Objective: "hold the service"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tstore, err := srv.timelineStore()
	if err != nil {
		t.Fatal(err)
	}
	assignment, err := tstore.Assign(ctx, run.ID, timeline.AssignmentDraft{
		Target: "chal.test", Objective: "probe", ObjectiveKind: timeline.ObjectiveKindAttack,
	})
	if err != nil {
		t.Fatal(err)
	}
	posts := []timeline.Message{
		{Actor: "worker-a", AssignmentID: assignment.ID, Kind: timeline.TeamPostExploitFound,
			Visibility: timeline.VisibilityBroadcast, IntelKind: timeline.IntelAttackVector,
			ExploitableOnPeer: true, Text: "reusable payload on 8080"},
		{Actor: "worker-b", Kind: timeline.TeamPostOpponentPatched,
			Visibility: timeline.VisibilityBroadcast, IntelKind: timeline.IntelPatch, Text: "peer patched"},
		{Actor: "worker-c", Kind: timeline.TeamPostCredential, Visibility: timeline.VisibilityPrivate,
			Recipient: "worker-a", IntelKind: timeline.IntelCredential, Text: "only for worker-a"},
	}
	for _, post := range posts {
		post.RunID = run.ID
		if _, err := tstore.PostMessage(ctx, post); err != nil {
			t.Fatal(err)
		}
	}

	status, body := request(t, ts, http.MethodGet, "/api/runs/"+run.ID+"/team/messages", nil)
	if status != http.StatusOK {
		t.Fatalf("all messages: %d %s", status, body)
	}
	var all struct {
		Messages  []timeline.TeamMessageView `json:"messages"`
		Total     int                        `json:"total"`
		Returned  int                        `json:"returned"`
		Limit     int                        `json:"limit"`
		Truncated bool                       `json:"truncated"`
		Scope     string                     `json:"scope"`
	}
	if err := json.Unmarshal(body, &all); err != nil {
		t.Fatal(err)
	}
	if all.Total != 3 || all.Returned != 3 || all.Truncated || all.Limit != timeline.DefaultTeamMessagesLimit {
		t.Fatalf("unexpected page: %+v", all)
	}
	// Newest first, and all three scopes are visible on the human console.
	if all.Messages[0].Text != "only for worker-a" || all.Messages[0].Scope != timeline.VisibilityPrivate {
		t.Fatalf("newest first / private visible: %+v", all.Messages[0])
	}
	if all.Messages[2].ObjectiveKind != timeline.ObjectiveKindAttack {
		t.Fatalf("objective kind join: %+v", all.Messages[2])
	}
	if all.Messages[2].Source != "worker-a" || !all.Messages[2].ExploitableOnPeer {
		t.Fatalf("source/exploitable missing: %+v", all.Messages[2])
	}

	status, body = request(t, ts, http.MethodGet, "/api/runs/"+run.ID+"/team/messages?scope=private", nil)
	if status != http.StatusOK {
		t.Fatalf("private: %d %s", status, body)
	}
	if err := json.Unmarshal(body, &all); err != nil {
		t.Fatal(err)
	}
	if all.Total != 1 || all.Messages[0].Text != "only for worker-a" {
		t.Fatalf("private filter: %+v", all)
	}

	status, body = request(t, ts, http.MethodGet, "/api/runs/"+run.ID+"/team/messages?kinds=attack_vector", nil)
	if status != http.StatusOK {
		t.Fatalf("intel filter: %d %s", status, body)
	}
	if err := json.Unmarshal(body, &all); err != nil {
		t.Fatal(err)
	}
	if all.Total != 1 || all.Messages[0].IntelKind != timeline.IntelAttackVector {
		t.Fatalf("intel kind filter: %+v", all)
	}

	status, body = request(t, ts, http.MethodGet, "/api/runs/"+run.ID+"/team/messages?limit=1", nil)
	if status != http.StatusOK {
		t.Fatalf("limit: %d %s", status, body)
	}
	if err := json.Unmarshal(body, &all); err != nil {
		t.Fatal(err)
	}
	if all.Returned != 1 || all.Total != 3 || !all.Truncated {
		t.Fatalf("truncation metadata: %+v", all)
	}

	if status, _ := request(t, ts, http.MethodGet, "/api/runs/"+run.ID+"/team/messages?scope=world", nil); status != http.StatusBadRequest {
		t.Fatalf("invalid scope status = %d", status)
	}
	if status, _ := request(t, ts, http.MethodGet, "/api/runs/"+run.ID+"/team/messages?kinds=bogus", nil); status != http.StatusBadRequest {
		t.Fatalf("invalid intel kind status = %d", status)
	}
	if status, _ := request(t, ts, http.MethodGet, "/api/runs/missing/team/messages", nil); status != http.StatusNotFound {
		t.Fatalf("missing run status = %d", status)
	}
}

func TestTeamMessagePostBroadcastsSSE(t *testing.T) {
	srv, st, _ := newTestServer(t, false)
	run, _, err := st.CreateRun(store.Run{Target: "chal.test", Objective: "watch the room"})
	if err != nil {
		t.Fatal(err)
	}
	tstore, err := srv.timelineStore()
	if err != nil {
		t.Fatal(err)
	}
	ch := srv.hub.Subscribe(run.ID)
	defer srv.hub.Unsubscribe(run.ID, ch)

	if _, err := tstore.PostMessage(context.Background(), timeline.Message{
		RunID: run.ID, Actor: "worker-a", Kind: timeline.TeamPostAsk,
		Visibility: timeline.VisibilityBroadcast, Text: "anyone see 8080?",
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case data := <-ch:
		var frame struct {
			Type    string           `json:"type"`
			Message timeline.Message `json:"message"`
		}
		if err := json.Unmarshal(data, &frame); err != nil {
			t.Fatal(err)
		}
		if frame.Type != "team.message" || frame.Message.Text != "anyone see 8080?" {
			t.Fatalf("unexpected frame: %s", data)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("team.message frame was not broadcast")
	}
}
