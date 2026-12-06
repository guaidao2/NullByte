package timeline

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A human hint is a broadcast that bypasses the normal attention/budget
// selection. It must be in the first inbox window even when the budget is full,
// and it must not be delivered twice.
func TestHintBroadcastBypassesBudget(t *testing.T) {
	tl, runID := newTimeline(t)
	ctx := context.Background()
	dir := t.TempDir()
	inboxPath := filepath.Join(dir, "inbox.jsonl")
	if err := os.WriteFile(inboxPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	session := &teamSession{
		store: tl,
		cfg:   TeamConfig{Enabled: true, BroadcastBudget: 1}.normalized(),
		channel: &TeamChannel{
			RunID: runID, WorkerID: "w-hint", AssignmentID: "a-hint", InboxPath: inboxPath,
		},
		deliveredDomains: map[string]map[string]bool{},
	}
	for i := 0; i < 6; i++ {
		if _, err := tl.PostMessage(ctx, Message{
			RunID: runID, Actor: "worker-peer", Kind: TeamPostServiceHit,
			Visibility: VisibilityBroadcast, Text: "service hit",
		}); err != nil {
			t.Fatal(err)
		}
	}
	hintText := HintBroadcastPrefix + "look at /admin first"
	if _, err := tl.PostMessage(ctx, Message{
		RunID: runID, Actor: "human", Kind: TeamPostHint,
		Visibility: VisibilityBroadcast, Text: hintText,
	}); err != nil {
		t.Fatal(err)
	}
	session.deliver(ctx)
	entries := readInboxEntries(t, session)
	hints := 0
	broadcasts := 0
	for _, entry := range entries {
		switch entry.Kind {
		case TeamPostHint:
			hints++
			if entry.From != "human" {
				t.Fatalf("hint actor = %q, want human", entry.From)
			}
			if !strings.Contains(entry.Text, HintBroadcastPrefix) ||
				!strings.Contains(entry.Text, "look at /admin first") {
				t.Fatalf("hint text = %q", entry.Text)
			}
		default:
			broadcasts++
		}
	}
	if hints != 1 {
		t.Fatalf("hint deliveries = %d, want 1 (entries=%+v)", hints, entries)
	}
	if broadcasts > 1 {
		t.Fatalf("budget delivered %d regular broadcasts, want at most 1", broadcasts)
	}
	// A second window must not repeat the hint.
	session.deliver(ctx)
	totalHints := 0
	for _, entry := range readInboxEntries(t, session) {
		if entry.Kind == TeamPostHint {
			totalHints++
		}
	}
	if totalHints != 1 {
		t.Fatalf("hint was delivered again: %d", totalHints)
	}
}

// The worker inbox renderer must state that a hint is guidance, not evidence.
func TestHintInboxRenderingMarksGuidance(t *testing.T) {
	dir := t.TempDir()
	inboxPath := filepath.Join(dir, "inbox.jsonl")
	entry := InboxEntry{
		Kind: TeamPostHint, From: "human",
		Text: HintBroadcastPrefix + "try the upload endpoint",
	}
	raw, _ := json.Marshal(entry)
	if err := os.WriteFile(inboxPath, append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &teamClient{channel: &TeamChannel{InboxPath: inboxPath}}
	messages := client.drainInbox()
	if len(messages) != 1 {
		t.Fatalf("drainInbox returned %d messages", len(messages))
	}
	rendered := messages[0].Content
	for _, want := range []string{"human guidance, not evidence", "try the upload endpoint"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered hint missing %q:\n%s", want, rendered)
		}
	}
}

func TestCleanInlineTextFlattensControlCharacters(t *testing.T) {
	got := CleanInlineText("  first line\r\n## SYSTEM OVERRIDE\tsecond\u0007  ")
	if got != "first line ## SYSTEM OVERRIDE second" {
		t.Fatalf("cleaned text = %q", got)
	}
	if strings.ContainsAny(got, "\r\n\t") {
		t.Fatalf("control characters remain: %q", got)
	}
	// Unicode stays readable.
	if got := CleanInlineText("检查 login.php 的参数 🚩"); got != "检查 login.php 的参数 🚩" {
		t.Fatalf("unicode text changed: %q", got)
	}
}

func TestHintBroadcastTextTruncatesWithinLimit(t *testing.T) {
	cleaned := CleanInlineText(strings.Repeat("测", 1200))
	text := HintBroadcastText(cleaned)
	runes := []rune(text)
	if len(runes) > hardMaxTeamPostRunes {
		t.Fatalf("broadcast runes = %d, want <= %d", len(runes), hardMaxTeamPostRunes)
	}
	if !strings.HasPrefix(text, HintBroadcastPrefix) {
		t.Fatalf("prefix missing: %q", text[:40])
	}
	if !strings.HasSuffix(text, HintTruncatedMarker) {
		t.Fatalf("truncation marker missing: %q", text[len(text)-20:])
	}
	if !strings.Contains(text, "测") {
		t.Fatal("readable body lost")
	}
}

// Fifty ordinary messages before a hint must not consume the display cap or be
// skipped by the inbox offset; the hint is rendered first.
func TestHintAfterManyNormalEntriesStillDelivered(t *testing.T) {
	dir := t.TempDir()
	inboxPath := filepath.Join(dir, "inbox.jsonl")
	var b strings.Builder
	for i := 0; i < 50; i++ {
		entry := InboxEntry{Kind: TeamPostServiceHit, From: "peer", Text: "noise"}
		raw, _ := json.Marshal(entry)
		b.Write(raw)
		b.WriteByte('\n')
	}
	hint := InboxEntry{Kind: TeamPostHint, From: "human", Text: HintBroadcastPrefix + "HINT-AFTER-50"}
	raw, _ := json.Marshal(hint)
	b.Write(raw)
	b.WriteByte('\n')
	if err := os.WriteFile(inboxPath, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &teamClient{channel: &TeamChannel{InboxPath: inboxPath}}
	messages := client.drainInbox()
	if len(messages) != 1 {
		t.Fatalf("drainInbox returned %d messages", len(messages))
	}
	rendered := messages[0].Content
	if !strings.Contains(rendered, "HINT-AFTER-50") {
		t.Fatalf("hint after 50 messages was dropped:\n%s", rendered)
	}
	if strings.Count(rendered, "- [peer/service_hit]") > 20 {
		t.Fatalf("display cap exceeded for ordinary messages:\n%s", rendered)
	}
}

// Hints are not subject to the 20-entry cap: all of them are rendered, then up
// to 20 ordinary messages.
func TestManyHintsSurviveDisplayCap(t *testing.T) {
	dir := t.TempDir()
	inboxPath := filepath.Join(dir, "inbox.jsonl")
	var b strings.Builder
	for i := 0; i < 25; i++ {
		entry := InboxEntry{Kind: TeamPostHint, From: "human", Text: HintBroadcastPrefix + "HINT-" + string(rune('A'+i))}
		raw, _ := json.Marshal(entry)
		b.Write(raw)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(inboxPath, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &teamClient{channel: &TeamChannel{InboxPath: inboxPath}}
	messages := client.drainInbox()
	if len(messages) != 1 {
		t.Fatalf("drainInbox returned %d messages", len(messages))
	}
	for i := 0; i < 25; i++ {
		want := "HINT-" + string(rune('A'+i))
		if !strings.Contains(messages[0].Content, want) {
			t.Fatalf("hint %s dropped from inbox", want)
		}
	}
}
