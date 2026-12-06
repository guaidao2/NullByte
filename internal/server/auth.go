package server

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/guaidao2/nullbyte/internal/config"
)

const sessionCookie = "nullbyte_session"

type authStatus struct {
	Enabled       bool   `json:"enabled"`
	Authenticated bool   `json:"authenticated"`
	Username      string `json:"username"`
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	cfg := s.Config()
	status := authStatus{Enabled: cfg.Auth.Enabled, Username: cfg.Auth.Username}
	status.Authenticated = !cfg.Auth.Enabled || s.validSession(r)
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	client := clientAddr(r)
	cfg := s.Config()
	status := authStatus{Enabled: cfg.Auth.Enabled, Username: cfg.Auth.Username}
	if cfg.Auth.Enabled {
		if bcrypt.CompareHashAndPassword([]byte(cfg.Auth.PasswordHash), []byte(req.Password)) != nil {
			// Only wrong passwords are throttled. Checking the lock before the
			// password would let anyone lock the single account out.
			if wait, blocked := s.loginBlocked(client); blocked {
				w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
				writeErr(w, http.StatusTooManyRequests, fmt.Errorf("尝试过于频繁，请 %d 秒后再试", int(wait.Seconds())+1))
				return
			}
			s.recordLoginFailure(client)
			writeErr(w, http.StatusUnauthorized, fmt.Errorf("密码不正确"))
			return
		}
		s.clearLoginFailures(client)
		s.setSession(w, r, cfg.Auth.Username, cfg.Auth.Secret, cfg.Auth.SessionDays, cfg.Auth.SessionEpoch)
		status.Authenticated = true
	} else {
		status.Authenticated = true
	}
	writeJSON(w, http.StatusOK, status)
}

// Login throttling. Five failures inside five minutes lock that client address
// out for five minutes; the lock is keyed by the socket address, not by a
// spoofable header.
const (
	loginWindow      = 5 * time.Minute
	loginMaxFailures = 5
	loginBlockFor    = 5 * time.Minute
)

type loginAttempt struct {
	failures  int
	firstFail time.Time
	blockedTo time.Time
}

func clientAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *Server) loginBlocked(client string) (time.Duration, bool) {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	entry, ok := s.loginAttempts[client]
	if !ok {
		return 0, false
	}
	if wait := time.Until(entry.blockedTo); wait > 0 {
		return wait, true
	}
	return 0, false
}

func (s *Server) recordLoginFailure(client string) {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	if s.loginAttempts == nil {
		s.loginAttempts = map[string]*loginAttempt{}
	}
	now := time.Now()
	entry, ok := s.loginAttempts[client]
	if !ok || now.Sub(entry.firstFail) > loginWindow {
		entry = &loginAttempt{firstFail: now}
		s.loginAttempts[client] = entry
	}
	entry.failures++
	if entry.failures >= loginMaxFailures {
		entry.blockedTo = now.Add(loginBlockFor)
	}
	// Bound the map: drop entries that are neither recent nor blocked.
	if len(s.loginAttempts) > 1024 {
		for key, value := range s.loginAttempts {
			if now.Sub(value.firstFail) > loginWindow && !now.Before(value.blockedTo) {
				delete(s.loginAttempts, key)
			}
		}
	}
}

func (s *Server) clearLoginFailures(client string) {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	delete(s.loginAttempts, client)
}

// handleLogout clears the browser cookie and bumps the session epoch so a
// copied cookie cannot be replayed after the user logs out.
func (s *Server) handleLogout(w http.ResponseWriter, _ *http.Request) {
	if err := s.invalidateSessions(); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// invalidateSessions rotates the epoch without a full config apply (which
// would reconnect every MCP server on a logout).
func (s *Server) invalidateSessions() error {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	s.mu.RLock()
	cfg := s.cfg
	s.mu.RUnlock()
	cfg.Auth.SessionEpoch++
	if err := config.Save(cfg); err != nil {
		return err
	}
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
	return nil
}

func (s *Server) handleSetPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username        string `json:"username"`
		CurrentPassword string `json:"currentPassword"`
		NewPassword     string `json:"newPassword"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if len(req.NewPassword) < 8 {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("新密码至少 8 位"))
		return
	}
	cfg := s.Config()
	if cfg.Auth.Enabled && bcrypt.CompareHashAndPassword([]byte(cfg.Auth.PasswordHash), []byte(req.CurrentPassword)) != nil {
		writeErr(w, http.StatusUnauthorized, fmt.Errorf("当前密码不正确"))
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	username := ""
	err = s.mutateConfig(func(cfg *config.Config) error {
		cfg.Auth.Secret = base64.RawURLEncoding.EncodeToString(secret)
		cfg.Auth.PasswordHash = string(hash)
		cfg.Auth.Enabled = true
		if strings.TrimSpace(req.Username) != "" {
			cfg.Auth.Username = strings.TrimSpace(req.Username)
		}
		if cfg.Auth.Username == "" {
			cfg.Auth.Username = "bot"
		}
		username = cfg.Auth.Username
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	writeJSON(w, http.StatusOK, authStatus{Enabled: true, Authenticated: false, Username: username})
}

func (s *Server) setSession(w http.ResponseWriter, r *http.Request, username, secret string, days int, epoch int64) {
	if days <= 0 {
		days = 7
	}
	expiry := time.Now().Add(time.Duration(days) * 24 * time.Hour).Unix()
	value := fmt.Sprintf("%s|%d|%d|%s", username, expiry, epoch, signSession(secret, username, expiry, epoch))
	secure := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: value, Path: "/", MaxAge: days * 24 * 3600,
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) validSession(r *http.Request) bool {
	cfg := s.Config()
	cookie, err := r.Cookie(sessionCookie)
	if err != nil || cookie.Value == "" {
		return false
	}
	parts := strings.Split(cookie.Value, "|")
	if len(parts) != 4 {
		return false
	}
	username, expiryText, epochText, signature := parts[0], parts[1], parts[2], parts[3]
	if username != cfg.Auth.Username {
		return false
	}
	expiry, err := strconv.ParseInt(expiryText, 10, 64)
	if err != nil || time.Now().Unix() > expiry {
		return false
	}
	epoch, err := strconv.ParseInt(epochText, 10, 64)
	if err != nil || epoch != cfg.Auth.SessionEpoch {
		// A logout bumped the epoch; cookies signed before it are revoked.
		return false
	}
	expected := signSession(cfg.Auth.Secret, username, expiry, epoch)
	return subtle.ConstantTimeCompare([]byte(signature), []byte(expected)) == 1
}

func signSession(secret, username string, expiry, epoch int64) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = fmt.Fprintf(mac, "%s|%d|%d", username, expiry, epoch)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// authMiddleware protects API calls when the personal account is enabled.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := s.Config()
		if !cfg.Auth.Enabled {
			// Known boundary: with authentication disabled, any process running
			// as the same OS user (including a worker's shell) can call the
			// local HTTP API. Hint creation relies on the dashboard being the
			// operator; full same-user isolation is out of scope here.
			next.ServeHTTP(w, r)
			return
		}
		switch r.URL.Path {
		case "/api/health", "/api/auth/status", "/api/auth/login":
			next.ServeHTTP(w, r)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/api/") || s.validSession(r) {
			next.ServeHTTP(w, r)
			return
		}
		writeErr(w, http.StatusUnauthorized, fmt.Errorf("需要登录"))
	})
}
