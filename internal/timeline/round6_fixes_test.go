package timeline

import (
	"context"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/store"
)

// The operator allowlist must cover common password slots without turning
// mode/boolean values into secrets. AUTH=none previously put the literal
// "none" into the redactor, so ordinary target output was masked.
func TestOperatorSecretsCoversPasswordKeysAndRejectsModeValues(t *testing.T) {
	cfg := config.Config{MCP: []config.MCPServer{{
		Env: map[string]string{
			"MYSQL_PWD":       "mysql-pwd-value",
			"DB_PASS":         "db-pass-value",
			"SECRET_KEY_BASE": "rails-secret-base",
			"AUTH":            "none",
			"TOKEN":           "false",
			"SECRET":          "off",
			"MCP_SERVER_URL":  "https://jane@example.com",
		},
	}}}

	secrets := cfg.OperatorSecrets()
	joined := strings.Join(secrets, "\n")
	for _, want := range []string{"mysql-pwd-value", "db-pass-value", "rails-secret-base"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("credential %q missing from OperatorSecrets: %q", want, joined)
		}
	}
	for _, unwanted := range []string{"none", "false", "off", "jane", "https://jane@example.com"} {
		for _, secret := range secrets {
			if secret == unwanted {
				t.Fatalf("non-secret value %q entered the secret set: %q", unwanted, joined)
			}
		}
	}

	redactor := NewSecretRedactor(secrets...)
	const ordinary = "auth mode: none; enabled=false; secret=off; user=jane"
	if got := redactor.Sanitize(ordinary, 2000); got != ordinary {
		t.Fatalf("mode/boolean values or a bare username were redacted: %q", got)
	}
	if got := redactor.Sanitize("MYSQL_PWD=mysql-pwd-value DB_PASS=db-pass-value", 2000); strings.Contains(got, "mysql-pwd-value") || strings.Contains(got, "db-pass-value") {
		t.Fatalf("operator password leaked: %q", got)
	}
}

// Deleting a run must remove its genesis anchor; otherwise an imported/reused
// run ID would inherit a stale anchor and fail verification forever.
func TestDeleteRunRemovesGenesisAnchor(t *testing.T) {
	tl, runID := newGenesisTimeline(t)
	ctx := context.Background()
	genesis, err := tl.GenesisHash(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if genesis == "" {
		t.Fatal("fresh run has no genesis anchor")
	}
	if err := tl.st.DeleteRun(runID); err != nil {
		t.Fatalf("delete run: %v", err)
	}
	var count int
	if err := tl.st.DB.QueryRow(`SELECT COUNT(*) FROM timeline_meta WHERE key=?`, genesisKey(runID)).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("%d genesis anchor row(s) survived DeleteRun", count)
	}
}

// Deleting a project removes the anchors of every run under it.
func TestDeleteProjectRemovesGenesisAnchors(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	tl, err := New(st)
	if err != nil {
		t.Fatal(err)
	}
	project, err := st.CreateProject(store.Project{Name: "disposable"})
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := st.CreateRun(store.Run{
		ProjectID: project.ID, Mode: "ctf", Target: "http://chal", Objective: "get flag",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureGoalForRun(context.Background(), tl, run); err != nil {
		t.Fatal(err)
	}
	var before int
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM timeline_meta WHERE key=?`, genesisKey(run.ID)).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if before != 1 {
		t.Fatalf("genesis anchor rows before delete = %d, want 1", before)
	}
	if err := st.DeleteProject(project.ID); err != nil {
		t.Fatalf("delete project: %v", err)
	}
	var after int
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM timeline_meta WHERE key=?`, genesisKey(run.ID)).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != 0 {
		t.Fatalf("%d genesis anchor row(s) survived DeleteProject", after)
	}
}
