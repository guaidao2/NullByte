package timeline

import (
	"encoding/base64"
	"net/url"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/config"
)

// The redactor must hide the operator's own provider key before a tool summary
// is persisted to the subtimeline (and streamed to the console).
func TestProviderKeyNeverReachesSubtimeline(t *testing.T) {
	const key = "sk-operator-super-secret"
	redactor := NewSecretRedactor(key)
	event := ToolEvent{
		Tool:          "http_request",
		ArgsSummary:   `{"url":"https://api.example.test","headers":{"Authorization":"Bearer ` + key + `"}}`,
		ResultSummary: "upstream said: invalid key " + key,
		Error:         "provider rejected " + key,
	}
	persisted := subEventFromToolEvent("run-1", event, redactor)
	for field, value := range map[string]string{
		"args": persisted.ArgsSummary, "result": persisted.ResultSummary, "error": persisted.Error,
	} {
		if strings.Contains(value, key) {
			t.Fatalf("%s leaked the provider key: %q", field, value)
		}
	}
}

// Target loot is the product of this tool: a captured JWT, Cookie and admin
// token must stay visible in the console and subtimeline. Only operator-owned
// secrets are redacted.
func TestTargetTokensRemainVisibleInSubtimeline(t *testing.T) {
	const key = "sk-operator-super-secret"
	loot := `Cookie: session=abc123; jwt=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJhZG1pbiJ9.sig; admin_token=admin-abcdef`
	redactor := NewSecretRedactor(key)
	persisted := subEventFromToolEvent("run-1", ToolEvent{
		Tool: "shell", ArgsSummary: "curl -H 'Authorization: Bearer " + key + "' http://target",
		ResultSummary: loot,
	}, redactor)
	for _, needle := range []string{"eyJhbGciOiJIUzI1NiJ9", "session=abc123", "admin_token=admin-abcdef"} {
		if !strings.Contains(persisted.ResultSummary, needle) {
			t.Fatalf("target loot %q was hidden: %q", needle, persisted.ResultSummary)
		}
	}
	if strings.Contains(persisted.ArgsSummary, key) {
		t.Fatalf("provider key leaked while preserving loot: %q", persisted.ArgsSummary)
	}
}

// The generic credential regex is gone: Basic auth and shell-password shapes in
// target output are not operator secrets and must not be silently mangled.
func TestGenericCredentialShapesAreNotGuessed(t *testing.T) {
	redactor := NewSecretRedactor()
	text := `Authorization: Basic dXNlcjpwYXNz; mysql --password hunter2; curl -u admin:hunter2`
	if got := redactor.Sanitize(text, 300); got != text {
		t.Fatalf("generic sanitizer changed target text: %q", got)
	}
}

// OperatorSecrets must cover every place this instance keeps a credential:
// provider keys, the host auth secret, and secret-looking MCP env/header
// values. Non-secret MCP settings (PATH, Content-Type) must stay out.
func TestOperatorSecretsCoverProvidersMCPAndAuth(t *testing.T) {
	cfg := config.Config{
		Providers: []config.Provider{{APIKey: "sk-provider-key"}},
		Auth:      config.AuthConfig{Secret: "auth-session-secret"},
		MCP: []config.MCPServer{{
			Env: map[string]string{
				"GITHUB_TOKEN": "ghp-mcp-env-token",
				"PATH":         "/usr/local/bin",
			},
			Headers: map[string]string{
				"Authorization": "Bearer mcp-header-token",
				"Content-Type":  "application/json",
			},
		}},
	}
	secrets := strings.Join(cfg.OperatorSecrets(), "\n")
	for _, want := range []string{"sk-provider-key", "auth-session-secret", "ghp-mcp-env-token", "Bearer mcp-header-token"} {
		if !strings.Contains(secrets, want) {
			t.Fatalf("OperatorSecrets missing %q: %q", want, secrets)
		}
	}
	for _, unwanted := range []string{"/usr/local/bin", "application/json"} {
		if strings.Contains(secrets, unwanted) {
			t.Fatalf("non-secret MCP value %q was treated as a credential: %q", unwanted, secrets)
		}
	}
}

// An operator key appears encoded in real traffic (query strings, base64 auth
// blobs). Exact-value replacement alone used to miss those forms.
func TestEncodedOperatorSecretsAreRedacted(t *testing.T) {
	const key = "sk-operator/with+chars"
	redactor := NewSecretRedactor(key)
	encoded := url.QueryEscape(key)
	lowerEncoded := lowerPercentEscapes(encoded)
	base64Key := base64.StdEncoding.EncodeToString([]byte(key))
	text := "url=" + encoded + " lower=" + lowerEncoded + " b64=" + base64Key + " raw=" + key
	got := redactor.Sanitize(text, 500)
	for _, form := range []string{key, encoded, lowerEncoded, base64Key} {
		if strings.Contains(got, form) {
			t.Fatalf("encoded operator key %q leaked: %q", form, got)
		}
	}
	// Target loot in the same text stays visible.
	loot := "Cookie: session=abc123; jwt=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJhZG1pbiJ9.sig"
	if got := redactor.Sanitize(loot, 500); got != loot {
		t.Fatalf("target loot was redacted: %q", got)
	}
}

// Short values below the floor are left alone so masking cannot corrupt every
// occurrence of a common two-letter string; an explicitly configured 4-char
// secret still gets masked.
func TestShortSecretFloorAndLootVisibility(t *testing.T) {
	short := NewSecretRedactor("ab")
	if got := short.Sanitize("ab is part of a normal word", 100); got != "ab is part of a normal word" {
		t.Fatalf("sub-floor secret was masked: %q", got)
	}
	configured := NewSecretRedactor("abcd")
	if got := configured.Sanitize("token=abcd", 100); strings.Contains(got, "abcd") {
		t.Fatalf("configured 4-char secret leaked: %q", got)
	}
	loot := "Authorization: Basic dXNlcjpwYXNz; session=abc123; flag{target_loot}"
	if got := configured.Sanitize(loot, 200); got != loot {
		t.Fatalf("target loot changed: %q", got)
	}
}
