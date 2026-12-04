package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/store"
)

func enablePassword(t *testing.T, ts *httptest.Server, password string) {
	t.Helper()
	status, body := request(t, ts, "POST", "/api/auth/password", map[string]any{
		"username": "bot", "newPassword": password,
	})
	if status != http.StatusOK {
		t.Fatalf("set password: %d %s", status, body)
	}
}

func loginSession(t *testing.T, ts *httptest.Server, password string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/login", strings.NewReader(`{"password":"`+password+`"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	for _, cookie := range resp.Cookies() {
		if cookie.Name == sessionCookie {
			return resp.StatusCode, cookie.Value
		}
	}
	return resp.StatusCode, ""
}

func requestWithCookie(t *testing.T, ts *httptest.Server, method, path, cookie string) int {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, nil)
	req.Header.Set("Cookie", sessionCookie+"="+cookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// Logout must revoke the signed cookie, not just delete the browser's copy.
func TestLogoutRevokesOldCookie(t *testing.T) {
	_, _, ts := newTestServer(t, true)
	enablePassword(t, ts, "secret123")
	status, cookie := loginSession(t, ts, "secret123")
	if status != http.StatusOK || cookie == "" {
		t.Fatalf("login = %d cookie=%q", status, cookie)
	}
	if status := requestWithCookie(t, ts, http.MethodGet, "/api/projects", cookie); status != http.StatusOK {
		t.Fatalf("cookie should work before logout: %d", status)
	}
	if status := requestWithCookie(t, ts, http.MethodPost, "/api/auth/logout", cookie); status != http.StatusOK {
		t.Fatalf("logout: %d", status)
	}
	if status := requestWithCookie(t, ts, http.MethodGet, "/api/projects", cookie); status != http.StatusUnauthorized {
		t.Fatalf("replayed cookie after logout = %d, want 401", status)
	}
}

func TestLoginRateLimited(t *testing.T) {
	_, _, ts := newTestServer(t, true)
	enablePassword(t, ts, "secret123")
	for i := 0; i < loginMaxFailures; i++ {
		if status, _ := request(t, ts, "POST", "/api/auth/login", map[string]any{"password": "wrong"}); status != http.StatusUnauthorized {
			t.Fatalf("attempt %d = %d, want 401", i+1, status)
		}
	}
	// Wrong passwords stay throttled...
	status, body := request(t, ts, "POST", "/api/auth/login", map[string]any{"password": "wrong"})
	if status != http.StatusTooManyRequests {
		t.Fatalf("throttled attempt = %d %s, want 429", status, body)
	}
	// ...but the correct password still works, so an attacker cannot lock the
	// only account out by guessing.
	if status, body := request(t, ts, "POST", "/api/auth/login", map[string]any{"password": "secret123"}); status != http.StatusOK {
		t.Fatalf("correct password after lockout = %d %s, want 200", status, body)
	}
}

// A browser page on attacker.example reaches 127.0.0.1 after DNS rebinding but
// still sends Host/Origin = attacker.example. That must be refused even when
// the server listens on a wildcard address.
func TestHostGuardBlocksDNSRebindingOrigin(t *testing.T) {
	srv, _, ts := newTestServer(t, true)

	rebound := httptest.NewRequest(http.MethodGet, ts.URL+"/api/auth/status", nil)
	rebound.Host = "rebind.example"
	rebound.Header.Set("Origin", "http://rebind.example")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, rebound)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("rebinding origin = %d, want 403", rec.Code)
	}

	ipOrigin := httptest.NewRequest(http.MethodGet, ts.URL+"/api/auth/status", nil)
	ipOrigin.Host = "127.0.0.1:8787"
	ipOrigin.Header.Set("Origin", "http://127.0.0.1:8787")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, ipOrigin)
	if rec.Code != http.StatusOK {
		t.Fatalf("ip origin = %d, want 200", rec.Code)
	}

	// A same-origin fetch after rebinding sends no Origin header; the Host
	// check alone must still reject it.
	bare := httptest.NewRequest(http.MethodGet, ts.URL+"/api/auth/status", nil)
	bare.Host = "rebind.example"
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, bare)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("origin-less rebinding host = %d, want 403", rec.Code)
	}
}

func TestAllowedUIAccessHost(t *testing.T) {
	cases := []struct {
		host, configured string
		uiHosts          []string
		want             bool
	}{
		{"evil.example", "", nil, false},
		{"192.168.1.5", "", nil, true},
		{"localhost", "", nil, true},
		{"box.lan", "box.lan", nil, true},
		{"other.lan", "box.lan", nil, false},
		{"ui.example", "", []string{"ui.example"}, true},
	}
	for _, c := range cases {
		if got := allowedUIAccessHost(c.host, c.configured, c.uiHosts); got != c.want {
			t.Fatalf("allowedUIAccessHost(%q,%q,%v) = %v, want %v", c.host, c.configured, c.uiHosts, got, c.want)
		}
	}
}

// A stale settings save (the browser cached the config before logging out) must
// not roll the session epoch back and revive a revoked cookie.
func TestConfigSaveCannotRollBackLogout(t *testing.T) {
	srv, _, ts := newTestServer(t, true)
	enablePassword(t, ts, "secret123")
	_, old := loginSession(t, ts, "secret123")
	if status := requestWithCookie(t, ts, http.MethodPost, "/api/auth/logout", old); status != http.StatusOK {
		t.Fatalf("logout = %d", status)
	}
	if status := requestWithCookie(t, ts, http.MethodGet, "/api/projects", old); status != http.StatusUnauthorized {
		t.Fatalf("cookie after logout = %d, want 401", status)
	}
	cfg := srv.Config()
	cfg.Auth.SessionEpoch = 0
	if err := srv.ApplyConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if status := requestWithCookie(t, ts, http.MethodGet, "/api/projects", old); status != http.StatusUnauthorized {
		t.Fatalf("stale config save revived the revoked cookie: %d", status)
	}
	if got := srv.Config().Public().Auth.SessionEpoch; got != 0 {
		t.Fatalf("public config exposes the session epoch: %d", got)
	}
}

// Wildcard listeners must accept LAN IPs and explicitly allowed UI hostnames
// (domain / reverse-proxy deployments) while still rejecting rebinding names.
func TestWildcardListenHostAllowlist(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NULLBYTE_CONFIG", filepath.Join(dir, "config.json"))
	cfg := config.Default()
	cfg.DataDir = filepath.Join(dir, "data")
	cfg.Workspace = filepath.Join(dir, "workspace")
	cfg.Listen = "0.0.0.0:8787"
	cfg.UIHosts = []string{"nullbyte.lan"}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, st, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Shutdown(context.Background()) })

	statusFor := func(host string) int {
		req := httptest.NewRequest(http.MethodGet, "/api/auth/status", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	if got := statusFor("192.168.1.5:8787"); got != http.StatusOK {
		t.Fatalf("lan ip = %d, want 200", got)
	}
	if got := statusFor("nullbyte.lan"); got != http.StatusOK {
		t.Fatalf("allowed ui host = %d, want 200", got)
	}
	if got := statusFor("evil.example"); got != http.StatusForbidden {
		t.Fatalf("rebinding host = %d, want 403", got)
	}
}

// A saved uiHosts take effect immediately, and a stale tab's config save must
// not drop a host that another save already added.
func TestUIHostsApplyWithoutRestart(t *testing.T) {
	srv, _, _ := newTestServer(t, true)
	statusFor := func(host string) int {
		req := httptest.NewRequest(http.MethodGet, "/api/auth/status", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	if got := statusFor("ui.example"); got != http.StatusForbidden {
		t.Fatalf("unlisted host = %d, want 403", got)
	}
	cfg := srv.Config()
	cfg.UIHosts = append(cfg.UIHosts, "ui.example")
	if err := srv.ApplyConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if got := statusFor("ui.example"); got != http.StatusOK {
		t.Fatalf("saved uiHosts did not apply: %d", got)
	}
	stale := srv.Config()
	stale.UIHosts = nil
	if err := srv.ApplyConfig(stale); err != nil {
		t.Fatal(err)
	}
	if got := statusFor("ui.example"); got != http.StatusOK {
		t.Fatalf("stale config save dropped the uiHosts entry: %d", got)
	}
}
