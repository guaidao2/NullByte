package timeline

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/store"
)

// newGenesisTimeline creates a run through the normal creation path, which is
// the only place that records a genesis anchor.
func newGenesisTimeline(t *testing.T) (*Store, string) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	run, _, err := st.CreateRun(store.Run{
		Mode: "ctf", Target: "http://chal", Scope: "scope-A", Authorization: "auth-A",
		Objective: "get flag",
	})
	if err != nil {
		t.Fatal(err)
	}
	tl, err := New(st)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureGoalForRun(context.Background(), tl, run); err != nil {
		t.Fatal(err)
	}
	return tl, run.ID
}

// The run_started hash is anchored in timeline_meta at creation. Rewriting its
// scope/authorization and even recomputing the row's own chain hash must fail
// verification: the row is no longer the chain head the run was created with.
func TestGenesisAnchorDetectsRunStartedRewrite(t *testing.T) {
	tl, runID := newGenesisTimeline(t)
	ctx := context.Background()
	origin, err := tl.Origin(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	genesis, err := tl.GenesisHash(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if genesis == "" || genesis != origin.Hash {
		t.Fatalf("genesis = %q, run_started hash = %q", genesis, origin.Hash)
	}
	if err := tl.VerifyHashChain(ctx, runID); err != nil {
		t.Fatalf("fresh run must verify: %v", err)
	}

	// Simulate a writer who edits the origin body and recomputes its chain
	// hash, and drops the rest of the run so only the rewritten origin remains.
	rewritten := origin
	rewritten.Body = "scope: EVIL\n\nAuthorization: forged"
	newHash := hashEvent("", rewritten)
	if _, err := tl.st.DB.Exec(`UPDATE timeline_events SET body=?, hash=? WHERE id=?`,
		rewritten.Body, newHash, origin.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.st.DB.Exec(`DELETE FROM timeline_events WHERE run_id=? AND id<>?`, runID, origin.ID); err != nil {
		t.Fatal(err)
	}

	events, err := tl.List(ctx, runID, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyChain(events); err != nil {
		t.Fatalf("the rewritten single-row chain should be self-consistent: %v", err)
	}
	err = tl.VerifyHashChain(ctx, runID)
	if err == nil || !strings.Contains(err.Error(), "genesis") {
		t.Fatalf("rewritten run_started passed verification: %v", err)
	}
}

// A run created before genesis anchors existed has no anchor. Verification must
// skip the anchor check instead of reporting a false tamper, and re-opening the
// store must not backfill an anchor.
func TestLegacyRunWithoutGenesisIsNotFlagged(t *testing.T) {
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
	// An old-style origin written directly, with no anchor.
	if _, err := tl.Append(context.Background(), Event{
		RunID: run.ID, Actor: "human", Kind: EventRunStarted,
		Target: run.Target, Summary: "起点", Body: "scope: legacy",
	}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	genesis, err := tl.GenesisHash(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if genesis != "" {
		t.Fatalf("legacy run got a genesis anchor: %q", genesis)
	}
	if err := tl.VerifyHashChain(ctx, run.ID); err != nil {
		t.Fatalf("legacy run was flagged: %v", err)
	}
	// A later EnsureGoalForRun sees the existing origin and must not backfill.
	if _, err := EnsureGoalForRun(ctx, tl, run); err != nil {
		t.Fatal(err)
	}
	if genesis, _ := tl.GenesisHash(ctx, run.ID); genesis != "" {
		t.Fatalf("EnsureGoalForRun backfilled a legacy anchor: %q", genesis)
	}
	// Re-opening (schema ensure + migration) must not recompute or backfill.
	if _, err := New(st); err != nil {
		t.Fatal(err)
	}
	if genesis, _ := tl.GenesisHash(ctx, run.ID); genesis != "" {
		t.Fatalf("re-open backfilled a legacy anchor: %q", genesis)
	}
	if err := tl.VerifyHashChain(ctx, run.ID); err != nil {
		t.Fatalf("legacy run was flagged after re-open: %v", err)
	}
}

// The worker constructor only ensures the schema; it must not migrate or
// recompute the genesis anchor.
func TestWorkerConstructorDoesNotTouchGenesis(t *testing.T) {
	tl, runID := newGenesisTimeline(t)
	ctx := context.Background()
	genesis, _ := tl.GenesisHash(ctx, runID)
	if genesis == "" {
		t.Fatal("new run has no genesis anchor")
	}
	if _, err := NewWorker(tl.st); err != nil {
		t.Fatal(err)
	}
	after, err := tl.GenesisHash(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if after != genesis {
		t.Fatalf("worker constructor changed genesis: %q -> %q", genesis, after)
	}
	if err := tl.VerifyHashChain(ctx, runID); err != nil {
		t.Fatalf("worker constructor broke verification: %v", err)
	}
}

// OperatorSecrets must cover the common MCP credential names that the earlier
// exact allowlist missed, plus userinfo embedded in a URL value. Public
// identifiers and ordinary settings must stay out.
func TestOperatorSecretsCoversMissingCredentialKeys(t *testing.T) {
	const (
		signing = "signing-secret-value"
		encrypt = "encryption-secret-value"
	)
	cfg := config.Config{MCP: []config.MCPServer{{
		Env: map[string]string{
			"GITHUB_PAT":     "ghp-mcp-pat-value",
			"SIGNING_KEY":    signing,
			"ENCRYPTION_KEY": encrypt,
			"AUTH":           "bare-auth-secret",
			"PGPASSWORD":     "pgpass-secret",
			"REDIS_URL":      "redis://user:redispass@cache:6379/0",
			"MCP_SERVER_URL": "https://mcpuser:mcp-pass@mcp.example",
			"AUTH_MODE":      "auto",
			"PUBLIC_KEY":     "ssh-ed25519 AAAA-public",
			"KEY_ID":         "kid-public-1",
		},
		Headers: map[string]string{"X-Signing-Key": "header-signing-value"},
	}}}

	secrets := cfg.OperatorSecrets()
	joined := strings.Join(secrets, "\n")
	for _, want := range []string{
		"ghp-mcp-pat-value", signing, encrypt, "bare-auth-secret", "pgpass-secret",
		"redispass", "user:redispass", "mcp-pass", "mcpuser:mcp-pass",
		"header-signing-value",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("credential %q missing from OperatorSecrets: %q", want, joined)
		}
	}
	for _, unwanted := range []string{"auto", "ssh-ed25519 AAAA-public", "kid-public-1"} {
		if strings.Contains(joined, unwanted) {
			t.Fatalf("non-secret value %q entered the secret set: %q", unwanted, joined)
		}
	}

	redactor := NewSecretRedactor(secrets...)
	b64 := base64.StdEncoding.EncodeToString([]byte(signing))
	echoed := "SIGNING_KEY=" + signing + " b64=" + b64 +
		" redis=redis://user:redispass@cache:6379/0 key=ghp-mcp-pat-value"
	got := redactor.Sanitize(echoed, 2000)
	for _, leaked := range []string{signing, b64, "redispass", "ghp-mcp-pat-value"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("operator secret %q leaked: %q", leaked, got)
		}
	}

	// Target loot stays visible: JWT, Cookie and Basic credentials are the
	// product, not operator secrets.
	loot := `Authorization: Basic dXNlcjpwYXNz; Cookie: session=abc123; jwt=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJhZG1pbiJ9.sig`
	if sanitized := redactor.Sanitize(loot, 2000); sanitized != loot {
		t.Fatalf("target loot was redacted: %q", sanitized)
	}
}

// side-channel files are 0600 under a per-run directory. That is hygiene, not
// isolation, but it should not regress to world-readable scratch files.
func TestTeamScratchFilesArePrivateAndRunScoped(t *testing.T) {
	tl, runID := newTimeline(t)
	session, err := startTeamSession(context.Background(), tl, TeamConfig{Enabled: true}, runID, "w-test", "a-test")
	if err != nil {
		t.Fatal(err)
	}
	if session == nil {
		t.Fatal("team session not started")
	}
	defer session.Close(false)

	channel := session.Input()
	runDir := filepath.Join(os.TempDir(), "nullbyte-team", safeTeamPathComponent(runID))
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	if !strings.HasPrefix(channel.InboxPath, runDir+string(os.PathSeparator)) {
		t.Fatalf("inbox %q is not under the per-run dir %q", channel.InboxPath, runDir)
	}
	for _, path := range []string{channel.InboxPath, channel.PublishPath} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %o, want 0600", filepath.Base(path), info.Mode().Perm())
		}
	}
}
