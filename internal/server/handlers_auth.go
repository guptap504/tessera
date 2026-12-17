package server

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"tessera/internal/crypto"
	"tessera/internal/netinfo"
	"tessera/internal/store"
)

func (s *Server) allowSignup() bool {
	return !s.cfg.DisallowSignup || !s.tenants.HasAnyUser()
}

func validateCredentialsInput(rawUser, rawPass string) (string, string, string) {
	username := strings.TrimSpace(rawUser)
	if len(username) < 2 || len(username) > 64 {
		return "", "INVALID_USERNAME", "Username must be between 2 and 64 characters."
	}
	for _, r := range username {
		if unicode.IsControl(r) {
			return "", "INVALID_USERNAME", "Username must not contain control characters."
		}
	}
	if len(rawPass) < 8 || len(rawPass) > 256 {
		return "", "WEAK_PASSWORD", "Password must be at least 8 characters."
	}
	return username, "", ""
}

func (s *Server) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	hasOwner := s.tenants.HasAnyUser()
	hasBuiltin := s.hasBuiltinOAuth()
	mesh := netinfo.Detect(s.cfg.ListenAddr, s.cfg.TailscaleOnly)

	resp := map[string]any{
		"hasOwner":        hasOwner,
		"allowSignup":     s.allowSignup(),
		"authenticated":   false,
		"hasOAuthConfig":  hasBuiltin,
		"hasBuiltinOAuth": hasBuiltin,
		"version":         s.updater.Status().CurrentVersion,
		"tailscale":       mesh,
	}

	if hasOwner {
		if ws, sess, err := s.currentSession(r); err == nil && ws != nil {
			_, oauthErr := ws.resolveOAuthCredentials(ctx, r)
			owner, _ := ws.store.GetOwner(ctx)
			resp["authenticated"] = true
			resp["csrfToken"] = sess.CSRFToken
			resp["userId"] = ws.userID
			resp["isAdmin"] = ws.isAdmin
			resp["hasOAuthConfig"] = oauthErr == nil
			if owner != nil {
				resp["username"] = owner.Username
			} else {
				resp["username"] = ws.username
			}
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAuthSetup(w http.ResponseWriter, r *http.Request) {
	s.registerUserAndIssueSession(w, r, true)
}

func (s *Server) handleAuthRegister(w http.ResponseWriter, r *http.Request) {
	if !s.allowSignup() {
		writeErr(w, http.StatusForbidden, "SIGNUP_DISABLED", "New user registration is disabled on this server.")
		return
	}
	s.registerUserAndIssueSession(w, r, false)
}

func (s *Server) registerUserAndIssueSession(w http.ResponseWriter, r *http.Request, setupOnly bool) {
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
	username, errCode, errMsg := validateCredentialsInput(req.Username, req.Password)
	if errCode != "" {
		writeErr(w, http.StatusBadRequest, errCode, errMsg)
		return
	}

	ws, owner, err := s.tenants.RegisterUser(r.Context(), username, req.Password, setupOnly)
	if errors.Is(err, errSetupLocked) {
		writeErr(w, http.StatusForbidden, "SETUP_LOCKED", "Vault owner is already initialized.")
		return
	}
	if errors.Is(err, store.ErrAlreadyExists) {
		writeErr(w, http.StatusConflict, "USERNAME_TAKEN", "That username is already taken.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to create isolated user database.")
		return
	}

	csrf, err := s.issueSessionCookie(w, r, ws)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "SESSION_ERROR", "Failed to create session.")
		return
	}
	_ = ws.store.LogActivity(r.Context(), "VAULT_INITIALIZED", "Initialized isolated SQLite vault for "+owner.Username, "")

	writeJSON(w, http.StatusCreated, map[string]any{
		"username":  owner.Username,
		"userId":    ws.userID,
		"isAdmin":   ws.isAdmin,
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

	if !s.tenants.HasAnyUser() {
		writeErr(w, http.StatusPreconditionRequired, "SETUP_REQUIRED", "Create an account first.")
		return
	}

	ws, err := s.tenants.LookupWorkspaceByUsername(req.Username)
	if errors.Is(err, store.ErrNotFound) || ws == nil {
		// Burn an equivalent Argon2id verification so response timing does not leak valid usernames
		_ = crypto.VerifyPassword(getDummyPasswordHash(), req.Password)
		writeErr(w, http.StatusUnauthorized, "INVALID_CREDENTIALS", "Invalid username or password.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to open user database.")
		return
	}

	owner, err := ws.store.GetOwner(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to read user credentials.")
		return
	}

	userMatch := strings.EqualFold(strings.TrimSpace(req.Username), owner.Username)
	pwMatch := crypto.VerifyPassword(owner.PasswordHash, req.Password)
	if !userMatch || !pwMatch {
		writeErr(w, http.StatusUnauthorized, "INVALID_CREDENTIALS", "Invalid username or password.")
		return
	}

	_ = ws.store.PruneExpiredSessions(r.Context(), time.Now().UTC())
	csrf, err := s.issueSessionCookie(w, r, ws)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "SESSION_ERROR", "Failed to create session.")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"username":  owner.Username,
		"userId":    ws.userID,
		"isAdmin":   ws.isAdmin,
		"csrfToken": csrf,
	})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	ws := s.workspaceFromCtx(r.Context())
	if cookie, err := r.Cookie(sessionCookieName); err == nil && cookie.Value != "" && ws != nil {
		if _, rawTok, ok := parseUserScopedToken(cookie.Value); ok {
			_ = ws.store.DeleteSessionByTokenHash(r.Context(), crypto.HashToken(rawTok))
		} else {
			_ = ws.store.DeleteSessionByTokenHash(r.Context(), crypto.HashToken(strings.TrimSpace(cookie.Value)))
		}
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

func (s *Server) issueSessionCookie(w http.ResponseWriter, r *http.Request, ws *userWorkspace) (string, error) {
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
	err = ws.store.CreateSession(r.Context(), store.Session{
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
		Value:    ws.userID + "." + rawToken,
		Path:     "/",
		HttpOnly: true,
		Secure:   isHTTPS,
		SameSite: http.SameSiteLaxMode,
		Expires:  exp,
	})
	return csrfToken, nil
}

// --- 1-Click Google OAuth App Login (Per-User SQLite Vault + Primary Drive Auto-Connect) ---

func (s *Server) issueGoogleLoginChallenge(w http.ResponseWriter, r *http.Request, forceConsent bool) (string, string, error) {
	if !s.hasBuiltinOAuth() {
		return "", "", store.ErrNotFound
	}
	nonce, err := crypto.RandomToken(32)
	if err != nil {
		return "", "", err
	}
	fullState := "login." + nonce

	verifier, err := crypto.RandomToken(32)
	if err != nil {
		return "", "", err
	}
	bindToken, err := crypto.RandomToken(24)
	if err != nil {
		return "", "", err
	}

	redirectURI := s.defaultRedirectURI(r)
	scopeMode := "drive_metadata"
	now := time.Now().UTC()
	exp := now.Add(12 * time.Minute)

	s.loginMu.Lock()
	for k, v := range s.loginStates {
		if !v.expiresAt.After(now) {
			delete(s.loginStates, k)
		}
	}
	// Cap pending in-memory challenges defensively against state-table flooding
	if len(s.loginStates) >= 4096 {
		for k := range s.loginStates {
			delete(s.loginStates, k)
			break
		}
	}
	s.loginStates[crypto.HashToken(fullState)] = pendingGoogleLogin{
		stateHash:       crypto.HashToken(fullState),
		browserBindHash: crypto.HashToken(bindToken),
		codeVerifier:    verifier,
		redirectURI:     redirectURI,
		scopeMode:       scopeMode,
		forcedConsent:   forceConsent,
		expiresAt:       exp,
	}
	s.loginMu.Unlock()

	isHTTPS := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     oauthLoginCookieName,
		Value:    bindToken,
		Path:     "/",
		HttpOnly: true,
		Secure:   isHTTPS,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   720,
		Expires:  exp,
	})

	prompt := "select_account"
	if forceConsent {
		prompt = "consent"
	}
	authURL := s.drive.BuildAuthURLWithPrompt(
		strings.TrimSpace(s.cfg.BuiltinOAuthClientID),
		redirectURI,
		fullState,
		crypto.PKCEChallenge(verifier),
		scopeMode,
		prompt,
	)
	return authURL, redirectURI, nil
}

func (s *Server) clearGoogleLoginCookie(w http.ResponseWriter, r *http.Request) {
	isHTTPS := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     oauthLoginCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   isHTTPS,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

func (s *Server) consumeGoogleLoginChallenge(r *http.Request, rawState string) (pendingGoogleLogin, error) {
	if !strings.HasPrefix(rawState, "login.") || len(rawState) <= 10 {
		return pendingGoogleLogin{}, errors.New("invalid Google login state")
	}
	bindCookie, err := r.Cookie(oauthLoginCookieName)
	if err != nil || strings.TrimSpace(bindCookie.Value) == "" {
		return pendingGoogleLogin{}, errors.New("sign-in session expired or opened in a different browser; click Continue with Google again")
	}
	providedBindHash := crypto.HashToken(strings.TrimSpace(bindCookie.Value))
	stateHash := crypto.HashToken(rawState)
	now := time.Now().UTC()

	s.loginMu.Lock()
	st, ok := s.loginStates[stateHash]
	if ok && !st.expiresAt.After(now) {
		delete(s.loginStates, stateHash)
		ok = false
	}
	if !ok {
		s.loginMu.Unlock()
		return pendingGoogleLogin{}, errors.New("sign-in request expired or already used; click Continue with Google again")
	}
	if subtle.ConstantTimeCompare([]byte(providedBindHash), []byte(st.browserBindHash)) != 1 {
		s.loginMu.Unlock()
		return pendingGoogleLogin{}, errors.New("sign-in session mismatch (CSRF check failed); click Continue with Google again")
	}
	delete(s.loginStates, stateHash)
	s.loginMu.Unlock()

	return st, nil
}

func (s *Server) handleGoogleLoginStart(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r.RemoteAddr)
	if !s.limiter.Allow(ip) {
		writeErr(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many sign-in attempts. Please wait a minute.")
		return
	}
	if !s.hasBuiltinOAuth() {
		writeErr(w, http.StatusPreconditionRequired, "OAUTH_NOT_CONFIGURED", "Google Sign-In is not configured on this server (missing OAUTH_CLIENT_ID / OAUTH_CLIENT_SECRET).")
		return
	}

	var req struct {
		ForceConsent bool `json:"forceConsent"`
	}
	if r.Body != nil {
		if err := decodeJSON(r, &req); err != nil && !errors.Is(err, io.EOF) {
			writeErr(w, http.StatusBadRequest, "INVALID_JSON", "Invalid JSON payload.")
			return
		}
	}

	authURL, redirectURI, err := s.issueGoogleLoginChallenge(w, r, req.ForceConsent)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "CRYPTO_ERROR", "Failed to initialize Google Sign-In.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"authUrl":     authURL,
		"redirectUri": redirectURI,
	})
}

func (s *Server) handleGoogleLoginManualExchange(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r.RemoteAddr)
	if !s.limiter.Allow(ip) {
		writeErr(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many sign-in attempts. Please wait a minute.")
		return
	}

	var req struct {
		CallbackURL string `json:"callbackUrl"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_JSON", "Invalid JSON payload.")
		return
	}
	parsed, err := url.Parse(strings.TrimSpace(req.CallbackURL))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_URL", "Paste the full redirected callback URL containing ?code=...&state=...")
		return
	}
	code := strings.TrimSpace(parsed.Query().Get("code"))
	state := strings.TrimSpace(parsed.Query().Get("state"))
	if code == "" || state == "" {
		writeErr(w, http.StatusBadRequest, "MISSING_OAUTH_PARAMS", "Callback URL is missing code or state parameters.")
		return
	}

	ws, acc, csrf, retryConsentURL, err := s.completeGoogleLoginFlow(w, r, code, state)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "GOOGLE_LOGIN_FAILED", err.Error())
		return
	}
	if retryConsentURL != "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"needsConsentUrl": retryConsentURL,
		})
		return
	}

	owner, _ := ws.store.GetOwner(r.Context())
	uname := ws.username
	if owner != nil && owner.Username != "" {
		uname = owner.Username
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"username":  uname,
		"userId":    ws.userID,
		"isAdmin":   ws.isAdmin,
		"csrfToken": csrf,
		"email":     acc.Email,
	})
}

func (s *Server) completeGoogleLoginFlow(
	w http.ResponseWriter,
	r *http.Request,
	code, rawState string,
) (ws *userWorkspace, acc *store.DriveAccount, csrfToken, retryConsentURL string, err error) {
	ctx := r.Context()
	st, err := s.consumeGoogleLoginChallenge(r, rawState)
	if err != nil {
		return nil, nil, "", "", err
	}
	if !s.hasBuiltinOAuth() {
		return nil, nil, "", "", errors.New("Google OAuth credentials missing on server")
	}

	clientID := strings.TrimSpace(s.cfg.BuiltinOAuthClientID)
	clientSecret := strings.TrimSpace(s.cfg.BuiltinOAuthClientSecret)

	tok, err := s.drive.ExchangeCode(ctx, clientID, clientSecret, st.redirectURI, code, st.codeVerifier)
	if err != nil {
		return nil, nil, "", "", err
	}
	profile, err := s.drive.FetchUserInfo(ctx, tok.AccessToken)
	if err != nil {
		return nil, nil, "", "", err
	}
	if strings.TrimSpace(profile.ID) == "" {
		return nil, nil, "", "", errors.New("Google did not return an account identifier")
	}

	// Check whether this Google account already has an offline refresh token stored in its isolated SQLite DB
	hasStoredRefresh := false
	if existingWS, findErr := s.tenants.FindExistingGoogleWorkspace(ctx, profile.ID); findErr == nil && existingWS != nil {
		if existingAcc, aErr := existingWS.store.GetDriveAccountByGoogleID(ctx, profile.ID); aErr == nil && existingAcc.RefreshTokenEnc != "" {
			hasStoredRefresh = true
		}
	}

	// If this is a first-time vault (no stored refresh token yet) and select_account omitted refresh_token,
	// automatically re-prompt once with prompt=consent before provisioning any SQLite files.
	if tok.RefreshToken == "" && !hasStoredRefresh {
		if !st.forcedConsent {
			retryURL, _, iErr := s.issueGoogleLoginChallenge(w, r, true)
			if iErr == nil {
				return nil, nil, "", retryURL, nil
			}
		}
		s.clearGoogleLoginCookie(w, r)
		return nil, nil, "", "", errors.New("Google did not issue a refresh token; revoke previous app access at myaccount.google.com/permissions and retry")
	}

	ws, isNewUser, err := s.tenants.FindOrCreateGoogleWorkspace(ctx, profile.ID, profile.Email, profile.Name, s.allowSignup())
	if errors.Is(err, errSignupDisabled) {
		s.clearGoogleLoginCookie(w, r)
		return nil, nil, "", "", errors.New("New user registration is disabled on this server")
	}
	if err != nil {
		s.clearGoogleLoginCookie(w, r)
		return nil, nil, "", "", err
	}

	// Before crawling Google Drive, check if another device (e.g. desktop or Android APK) already pushed
	// an encrypted SQLite vault snapshot to this user's hidden Google Drive appDataFolder.
	_, _ = ws.PullCloudVaultSnapshot(ctx, tok.AccessToken)

	accessEnc, err := ws.vault.Seal(tok.AccessToken)
	if err != nil {
		return nil, nil, "", "", err
	}
	var refreshEnc string
	if tok.RefreshToken != "" {
		refreshEnc, err = ws.vault.Seal(tok.RefreshToken)
		if err != nil {
			return nil, nil, "", "", err
		}
	}

	savedAcc, err := ws.store.UpsertDriveAccount(ctx, store.DriveAccountInput{
		GoogleAccountID: profile.ID,
		Email:           profile.Email,
		DisplayName:     profile.Name,
		AvatarURL:       profile.Picture,
		AccessTokenEnc:  accessEnc,
		RefreshTokenEnc: refreshEnc,
		TokenExpiry:     time.Now().UTC().Add(time.Duration(tok.ExpiresIn) * time.Second),
		ScopeMode:       st.scopeMode,
	})
	if err != nil {
		return nil, nil, "", "", err
	}

	ws.index.RefreshMetadataNonBlocking(ctx, ws.store)
	if isNewUser {
		_ = ws.store.LogActivity(ctx, "VAULT_INITIALIZED", fmt.Sprintf("Created isolated SQLite vault via Google Sign-In (%s)", savedAcc.Email), savedAcc.Email)
	} else {
		_ = ws.store.LogActivity(ctx, "GOOGLE_SIGN_IN", fmt.Sprintf("Signed in with Google (%s)", savedAcc.Email), savedAcc.Email)
	}
	ws.startAccountSync(savedAcc.ID)

	_ = ws.store.PruneExpiredSessions(ctx, time.Now().UTC())
	csrf, err := s.issueSessionCookie(w, r, ws)
	if err != nil {
		return nil, nil, "", "", err
	}
	s.clearGoogleLoginCookie(w, r)

	return ws, savedAcc, csrf, "", nil
}
