package server

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"tessera/internal/crypto"
	"tessera/internal/netinfo"
	"tessera/internal/store"
)

func (s *Server) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	hasOwner, err := s.store.HasOwner(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to query system state.")
		return
	}

	_, oauthErr := s.resolveOAuthCredentials(ctx, r)
	hasOAuth := oauthErr == nil
	hasBuiltin := s.hasBuiltinOAuth()

	mesh := netinfo.Detect(s.cfg.ListenAddr, s.cfg.TailscaleOnly)

	resp := map[string]any{
		"hasOwner":        hasOwner,
		"authenticated":   false,
		"hasOAuthConfig":  hasOAuth,
		"hasBuiltinOAuth": hasBuiltin,
		"version":         s.updater.Status().CurrentVersion,
		"tailscale":       mesh,
	}

	if hasOwner {
		if sess, err := s.currentSession(r); err == nil {
			owner, _ := s.store.GetOwner(ctx)
			resp["authenticated"] = true
			resp["csrfToken"] = sess.CSRFToken
			if owner != nil {
				resp["username"] = owner.Username
			}
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAuthSetup(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r.RemoteAddr)
	if !s.limiter.Allow(ip) {
		writeErr(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many attempts. Please wait a minute.")
		return
	}

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_JSON", "Invalid JSON payload.")
		return
	}
	username := strings.TrimSpace(req.Username)
	if len(username) < 2 || len(username) > 64 {
		writeErr(w, http.StatusBadRequest, "INVALID_USERNAME", "Username must be between 2 and 64 characters.")
		return
	}
	if len(req.Password) < 8 || len(req.Password) > 256 {
		writeErr(w, http.StatusBadRequest, "WEAK_PASSWORD", "Password must be at least 8 characters.")
		return
	}

	hasOwner, err := s.store.HasOwner(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Database check failed.")
		return
	}
	if hasOwner {
		writeErr(w, http.StatusForbidden, "SETUP_LOCKED", "Vault owner is already initialized.")
		return
	}

	pwHash, err := crypto.HashPassword(req.Password)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "HASH_ERROR", "Failed to hash password.")
		return
	}

	owner, err := s.store.CreateOwner(r.Context(), username, pwHash)
	if errors.Is(err, store.ErrAlreadyExists) {
		writeErr(w, http.StatusForbidden, "SETUP_LOCKED", "Vault owner is already initialized.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to save vault owner.")
		return
	}

	csrf, err := s.issueSessionCookie(w, r)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "SESSION_ERROR", "Failed to create session.")
		return
	}
	_ = s.store.LogActivity(r.Context(), "VAULT_INITIALIZED", "Initialized Tessera vault owner "+owner.Username, "")

	writeJSON(w, http.StatusCreated, map[string]any{
		"username":  owner.Username,
		"csrfToken": csrf,
	})
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r.RemoteAddr)
	if !s.limiter.Allow(ip) {
		writeErr(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many login attempts. Please wait a minute.")
		return
	}

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_JSON", "Invalid JSON payload.")
		return
	}

	owner, err := s.store.GetOwner(r.Context())
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusPreconditionRequired, "SETUP_REQUIRED", "Initialize the vault owner first.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to read owner.")
		return
	}

	userMatch := strings.EqualFold(strings.TrimSpace(req.Username), owner.Username)
	pwMatch := crypto.VerifyPassword(owner.PasswordHash, req.Password)
	if !userMatch || !pwMatch {
		writeErr(w, http.StatusUnauthorized, "INVALID_CREDENTIALS", "Invalid username or password.")
		return
	}

	_ = s.store.PruneExpiredSessions(r.Context(), time.Now().UTC())
	csrf, err := s.issueSessionCookie(w, r)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "SESSION_ERROR", "Failed to create session.")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"username":  owner.Username,
		"csrfToken": csrf,
	})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookieName); err == nil && cookie.Value != "" {
		_ = s.store.DeleteSessionByTokenHash(r.Context(), crypto.HashToken(cookie.Value))
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		MaxAge:   -1,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) issueSessionCookie(w http.ResponseWriter, r *http.Request) (string, error) {
	rawToken, err := crypto.RandomToken(32)
	if err != nil {
		return "", err
	}
	csrfToken, err := crypto.RandomToken(24)
	if err != nil {
		return "", err
	}
	sessID, err := crypto.RandomToken(12)
	if err != nil {
		return "", err
	}

	now := time.Now().UTC()
	exp := now.Add(s.cfg.SessionTTL)
	err = s.store.CreateSession(r.Context(), store.Session{
		ID:        sessID,
		TokenHash: crypto.HashToken(rawToken),
		CSRFToken: csrfToken,
		IPAddress: clientIP(r.RemoteAddr),
		UserAgent: r.UserAgent(),
		ExpiresAt: exp,
		CreatedAt: now,
	})
	if err != nil {
		return "", err
	}

	isHTTPS := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    rawToken,
		Path:     "/",
		HttpOnly: true,
		Secure:   isHTTPS,
		SameSite: http.SameSiteLaxMode,
		Expires:  exp,
	})
	return csrfToken, nil
}
