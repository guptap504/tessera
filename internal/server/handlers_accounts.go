package server

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"tessera/internal/crypto"
	"tessera/internal/gdrive"
	"tessera/internal/store"
)

var hexColorRe = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

type resolvedOAuth struct {
	ClientID     string
	ClientSecret string
	RedirectURI  string
	ScopeMode    string
	Source       string // "builtin" | "custom"
}

func (s *Server) hasBuiltinOAuth() bool {
	return strings.TrimSpace(s.cfg.BuiltinOAuthClientID) != "" && strings.TrimSpace(s.cfg.BuiltinOAuthClientSecret) != ""
}

func (s *Server) defaultRedirectURI(r *http.Request) string {
	_, port, err := net.SplitHostPort(s.cfg.ListenAddr)
	if err != nil || port == "" {
		port = "8480"
	}
	if r != nil && (r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")) {
		if r.Host != "" {
			return fmt.Sprintf("https://%s/api/oauth/google/callback", r.Host)
		}
	}
	return fmt.Sprintf("http://localhost:%s/api/oauth/google/callback", port)
}

func (ws *userWorkspace) resolveOAuthCredentials(ctx context.Context, r *http.Request) (*resolvedOAuth, error) {
	cfg, err := ws.store.GetOAuthConfig(ctx)
	if err == nil {
		cid, err1 := ws.vault.Open(cfg.ClientIDEnc)
		csec, err2 := ws.vault.Open(cfg.ClientSecretEnc)
		if err1 == nil && err2 == nil && cid != "" && csec != "" {
			redirect := cfg.RedirectURI
			if redirect == "" {
				redirect = ws.srv.defaultRedirectURI(r)
			}
			scope := cfg.ScopeMode
			if scope == "" {
				scope = "drive_metadata"
			}
			return &resolvedOAuth{
				ClientID:     cid,
				ClientSecret: csec,
				RedirectURI:  redirect,
				ScopeMode:    scope,
				Source:       "custom",
			}, nil
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}

	if ws.srv.hasBuiltinOAuth() {
		return &resolvedOAuth{
			ClientID:     strings.TrimSpace(ws.srv.cfg.BuiltinOAuthClientID),
			ClientSecret: strings.TrimSpace(ws.srv.cfg.BuiltinOAuthClientSecret),
			RedirectURI:  ws.srv.defaultRedirectURI(r),
			ScopeMode:    "drive_metadata",
			Source:       "builtin",
		}, nil
	}
	return nil, store.ErrNotFound
}

func (s *Server) handleGetOAuthConfig(w http.ResponseWriter, r *http.Request) {
	ws := s.workspaceFromCtx(r.Context())
	defaultRedirect := s.defaultRedirectURI(r)
	hasBuiltin := s.hasBuiltinOAuth()

	cfg, err := ws.store.GetOAuthConfig(r.Context())
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusOK, map[string]any{
			"configured":         hasBuiltin,
			"hasBuiltin":         hasBuiltin,
			"usingBuiltin":       hasBuiltin,
			"clientId":           "",
			"hasClientSecret":    false,
			"redirectUri":        defaultRedirect,
			"scopeMode":          "drive_metadata",
			"defaultRedirectUri": defaultRedirect,
		})
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load OAuth configuration.")
		return
	}

	clientID, _ := ws.vault.Open(cfg.ClientIDEnc)
	writeJSON(w, http.StatusOK, map[string]any{
		"configured":         (clientID != "" && cfg.ClientSecretEnc != "") || hasBuiltin,
		"hasBuiltin":         hasBuiltin,
		"usingBuiltin":       false,
		"clientId":           clientID,
		"hasClientSecret":    cfg.ClientSecretEnc != "",
		"redirectUri":        cfg.RedirectURI,
		"scopeMode":          cfg.ScopeMode,
		"defaultRedirectUri": defaultRedirect,
	})
}

func (s *Server) handleResetOAuthConfig(w http.ResponseWriter, r *http.Request) {
	ws := s.workspaceFromCtx(r.Context())
	if err := ws.store.DeleteOAuthConfig(r.Context()); err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to clear custom OAuth override.")
		return
	}
	_ = ws.store.LogActivity(r.Context(), "OAUTH_RESET", "Reverted OAuth configuration to built-in credentials", "")
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "usingBuiltin": s.hasBuiltinOAuth()})
}

func (s *Server) handleSaveOAuthConfig(w http.ResponseWriter, r *http.Request) {
	ws := s.workspaceFromCtx(r.Context())
	var req struct {
		ClientID     string `json:"clientId"`
		ClientSecret string `json:"clientSecret"`
		RedirectURI  string `json:"redirectUri"`
		ScopeMode    string `json:"scopeMode"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_JSON", "Invalid JSON payload.")
		return
	}

	clientID := strings.TrimSpace(req.ClientID)
	if clientID == "" {
		writeErr(w, http.StatusBadRequest, "CLIENT_ID_REQUIRED", "Google OAuth Client ID is required.")
		return
	}

	redirectURI := strings.TrimSpace(req.RedirectURI)
	if redirectURI == "" {
		redirectURI = s.defaultRedirectURI(r)
	}
	parsedRedirect, err := url.Parse(redirectURI)
	if err != nil || (parsedRedirect.Scheme != "http" && parsedRedirect.Scheme != "https") || parsedRedirect.Host == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_REDIRECT_URI", "Redirect URI must be a valid http:// or https:// URL.")
		return
	}

	scopeMode := "drive_metadata"
	switch req.ScopeMode {
	case "drive_file", "drive_full", "drive_metadata":
		scopeMode = req.ScopeMode
	}

	var secretEnc string
	if trimmedSecret := strings.TrimSpace(req.ClientSecret); trimmedSecret != "" {
		secretEnc, err = ws.vault.Seal(trimmedSecret)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "CRYPTO_ERROR", "Failed to encrypt Client Secret.")
			return
		}
	} else {
		existing, err := ws.store.GetOAuthConfig(r.Context())
		if err != nil || existing.ClientSecretEnc == "" {
			writeErr(w, http.StatusBadRequest, "CLIENT_SECRET_REQUIRED", "Google OAuth Client Secret is required for initial setup.")
			return
		}
		secretEnc = existing.ClientSecretEnc
	}

	clientIDEnc, err := ws.vault.Seal(clientID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "CRYPTO_ERROR", "Failed to encrypt Client ID.")
		return
	}

	err = ws.store.SaveOAuthConfig(r.Context(), store.OAuthConfig{
		ClientIDEnc:     clientIDEnc,
		ClientSecretEnc: secretEnc,
		RedirectURI:     redirectURI,
		ScopeMode:       scopeMode,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to save OAuth configuration.")
		return
	}

	_ = ws.store.LogActivity(r.Context(), "OAUTH_CONFIGURED", fmt.Sprintf("Updated Google OAuth config (scope: %s)", scopeMode), "")
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "redirectUri": redirectURI, "scopeMode": scopeMode})
}

func (s *Server) handleGoogleStart(w http.ResponseWriter, r *http.Request) {
	ws := s.workspaceFromCtx(r.Context())
	resolved, err := ws.resolveOAuthCredentials(r.Context(), r)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusPreconditionRequired, "OAUTH_NOT_CONFIGURED", "Google OAuth credentials are not configured.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load OAuth configuration.")
		return
	}

	nonceState, err := crypto.RandomToken(32)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "CRYPTO_ERROR", "Failed to generate OAuth state.")
		return
	}
	fullState := ws.userID + "." + nonceState

	verifier, err := crypto.RandomToken(32)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "CRYPTO_ERROR", "Failed to generate PKCE verifier.")
		return
	}

	err = ws.store.CreateOAuthState(r.Context(), store.OAuthState{
		StateHash:    crypto.HashToken(fullState),
		CodeVerifier: verifier,
		RedirectURI:  resolved.RedirectURI,
		ScopeMode:    resolved.ScopeMode,
		ExpiresAt:    time.Now().UTC().Add(12 * time.Minute),
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to store OAuth state.")
		return
	}

	authURL := s.drive.BuildAuthURL(resolved.ClientID, resolved.RedirectURI, fullState, crypto.PKCEChallenge(verifier), resolved.ScopeMode)
	writeJSON(w, http.StatusOK, map[string]string{
		"authUrl":     authURL,
		"redirectUri": resolved.RedirectURI,
	})
}

func (s *Server) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	// On Android, Google OAuth runs in Chrome Custom Tabs (to comply with Google's secure-browser policy)
	// and redirects to 127.0.0.1/localhost. Bounce the unconsumed callback back into Tessera's WebView via
	// the app's custom URI scheme so PKCE + HttpOnly session cookies stay inside the app's WebView cookie jar.
	if s.cfg.AndroidLoopbackBridge && !strings.Contains(r.UserAgent(), "TesseraAndroid/") {
		s.writeAndroidOAuthBouncePage(w, r)
		return
	}

	if oauthErr := r.URL.Query().Get("error"); oauthErr != "" {
		s.clearGoogleLoginCookie(w, r)
		http.Redirect(w, r, "/?oauth=error&reason="+url.QueryEscape(oauthErr), http.StatusFound)
		return
	}
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	if code == "" || state == "" {
		http.Redirect(w, r, "/?oauth=error&reason=missing_params", http.StatusFound)
		return
	}

	// 1-Click App Login flow ("login.<nonce>"): authenticates user, provisions/opens their isolated
	// per-user SQLite DB, and auto-connects their primary Google Drive in one step.
	if strings.HasPrefix(state, "login.") {
		_, acc, _, retryConsentURL, err := s.completeGoogleLoginFlow(w, r, code, state)
		if err != nil {
			s.clearGoogleLoginCookie(w, r)
			http.Redirect(w, r, "/?oauth=error&reason="+url.QueryEscape(err.Error()), http.StatusFound)
			return
		}
		if retryConsentURL != "" {
			http.Redirect(w, r, retryConsentURL, http.StatusFound)
			return
		}
		http.Redirect(w, r, "/?oauth=connected&email="+url.QueryEscape(acc.Email), http.StatusFound)
		return
	}

	// Secondary Drive linking flow ("<userID>.<nonce>"): adds another Google Drive into an already-signed-in user's vault.
	stateUserID, _, ok := parseUserScopedToken(state)
	if !ok {
		http.Redirect(w, r, "/?oauth=error&reason=invalid_state", http.StatusFound)
		return
	}

	// Verify active browser session matches the user who started this OAuth flow (prevents cross-user linking CSRF)
	sessWS, _, sessErr := s.currentSession(r)
	if sessErr != nil || sessWS == nil || sessWS.userID != stateUserID {
		http.Redirect(w, r, "/?oauth=error&reason=session_mismatch", http.StatusFound)
		return
	}

	acc, err := sessWS.completeGoogleOAuthExchange(r.Context(), code, state)
	if err != nil {
		http.Redirect(w, r, "/?oauth=error&reason="+url.QueryEscape(err.Error()), http.StatusFound)
		return
	}
	http.Redirect(w, r, "/?oauth=connected&email="+url.QueryEscape(acc.Email), http.StatusFound)
}

func (s *Server) writeAndroidOAuthBouncePage(w http.ResponseWriter, r *http.Request) {
	q := url.Values{}
	for _, key := range []string{"code", "state", "error"} {
		if val := strings.TrimSpace(r.URL.Query().Get(key)); val != "" {
			q.Set(key, val)
		}
	}
	rawQuery := q.Encode()
	deepLink := "tessera://oauth-callback"
	intentLink := "intent://oauth-callback#Intent;scheme=tessera;package=io.tessera.drive;end"
	if rawQuery != "" {
		deepLink += "?" + rawQuery
		intentLink = "intent://oauth-callback?" + rawQuery + "#Intent;scheme=tessera;package=io.tessera.drive;end"
	}

	nonce, err := crypto.RandomToken(16)
	if err != nil {
		nonce = "tessera"
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set(
		"Content-Security-Policy",
		fmt.Sprintf("default-src 'none'; style-src 'unsafe-inline'; script-src 'nonce-%s'", nonce),
	)
	w.WriteHeader(http.StatusOK)

	escapedDeep := html.EscapeString(deepLink)
	escapedIntent := html.EscapeString(intentLink)
	jsIntentJSON := strings.ReplaceAll(intentLink, `\`, `\\`)
	jsIntentJSON = strings.ReplaceAll(jsIntentJSON, `"`, `\"`)
	jsIntentJSON = strings.ReplaceAll(jsIntentJSON, `<`, `\u003c`)
	jsDeepJSON := strings.ReplaceAll(deepLink, `\`, `\\`)
	jsDeepJSON = strings.ReplaceAll(jsDeepJSON, `"`, `\"`)
	jsDeepJSON = strings.ReplaceAll(jsDeepJSON, `<`, `\u003c`)

	_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="refresh" content="1;url=%s">
<title>Returning to Tessera…</title>
<style>
  body { margin:0; min-height:100dvh; display:flex; align-items:center; justify-content:center; background:#0e110f; color:#f2ede2; font-family:system-ui,-apple-system,sans-serif; padding:24px; text-align:center; }
  .card { max-width:340px; padding:24px; border-radius:14px; background:#171c19; border:1px solid rgba(242,237,226,0.16); }
  h1 { font-size:18px; margin:0 0 10px; }
  p { font-size:14px; color:#b7b2a6; margin:0 0 18px; line-height:1.45; }
  a { display:inline-block; padding:11px 20px; border-radius:9px; background:#e06d53; color:#14100e; text-decoration:none; font-weight:700; font-size:14.5px; }
</style>
</head>
<body>
  <div class="card">
    <h1>Returning to Tessera…</h1>
    <p>Tap below if the Tessera app does not open automatically.</p>
    <a href="%s">Open Tessera</a>
  </div>
  <script nonce="%s">
    (function () {
      var ua = navigator.userAgent || "";
      if (/Chrome\//i.test(ua)) {
        window.location.replace("%s");
      } else {
        window.location.replace("%s");
      }
    })();
  </script>
</body>
</html>`, escapedDeep, escapedIntent, nonce, jsIntentJSON, jsDeepJSON)
}

// handleGoogleManualExchange lets a remote Tailscale user paste the redirected callback URL
// when using a http://localhost:8480 OAuth redirect URI from a separate device on the tailnet.
func (s *Server) handleGoogleManualExchange(w http.ResponseWriter, r *http.Request) {
	ws := s.workspaceFromCtx(r.Context())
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
	stateUserID, _, ok := parseUserScopedToken(state)
	if !ok || stateUserID != ws.userID {
		writeErr(w, http.StatusForbidden, "OAUTH_USER_MISMATCH", "This OAuth callback URL does not belong to your account.")
		return
	}

	acc, err := ws.completeGoogleOAuthExchange(r.Context(), code, state)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "OAUTH_EXCHANGE_FAILED", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"account": acc})
}

func (ws *userWorkspace) completeGoogleOAuthExchange(ctx context.Context, code, rawState string) (*store.DriveAccount, error) {
	st, err := ws.store.ConsumeOAuthState(ctx, crypto.HashToken(rawState), time.Now().UTC())
	if err != nil {
		return nil, errors.New("OAuth state expired or already used; start connection again")
	}

	resolved, err := ws.resolveOAuthCredentials(ctx, nil)
	if err != nil {
		return nil, errors.New("Google OAuth configuration missing")
	}
	clientID := resolved.ClientID
	clientSecret := resolved.ClientSecret

	tok, err := ws.srv.drive.ExchangeCode(ctx, clientID, clientSecret, st.RedirectURI, code, st.CodeVerifier)
	if err != nil {
		return nil, err
	}

	profile, err := ws.srv.drive.FetchUserInfo(ctx, tok.AccessToken)
	if err != nil {
		return nil, err
	}

	accessEnc, err := ws.vault.Seal(tok.AccessToken)
	if err != nil {
		return nil, err
	}
	var refreshEnc string
	if tok.RefreshToken != "" {
		refreshEnc, err = ws.vault.Seal(tok.RefreshToken)
		if err != nil {
			return nil, err
		}
	}

	acc, err := ws.store.UpsertDriveAccount(ctx, store.DriveAccountInput{
		GoogleAccountID: profile.ID,
		Email:           profile.Email,
		DisplayName:     profile.Name,
		AvatarURL:       profile.Picture,
		AccessTokenEnc:  accessEnc,
		RefreshTokenEnc: refreshEnc,
		TokenExpiry:     time.Now().UTC().Add(time.Duration(tok.ExpiresIn) * time.Second),
		ScopeMode:       st.ScopeMode,
	})
	if err != nil {
		return nil, err
	}
	if acc.RefreshTokenEnc == "" {
		_ = ws.store.DeleteDriveAccount(ctx, acc.ID)
		return nil, errors.New("Google did not issue a refresh token; revoke previous app access at myaccount.google.com/permissions and retry")
	}

	ws.index.RefreshMetadataNonBlocking(ctx, ws.store)
	_ = ws.store.LogActivity(ctx, "DRIVE_CONNECTED", fmt.Sprintf("Connected Google Drive %s (%s)", acc.Alias, acc.Email), acc.Email)

	// Start quota + metadata tree crawl asynchronously inside this user's isolated SQLite workspace.
	ws.startAccountSync(acc.ID)

	enriched := *acc
	ws.enrichAccount(&enriched)
	return &enriched, nil
}

func (ws *userWorkspace) enrichAccount(acc *store.DriveAccount) {
	if acc == nil {
		return
	}
	files, bytes, _ := ws.index.AccountStats(acc.ID)
	acc.ManagedFiles = files
	acc.ManagedBytes = bytes

	ws.syncMu.Lock()
	if st, ok := ws.syncStates[acc.ID]; ok && st != nil {
		acc.Syncing = true
		acc.SyncStage = st.stage
		acc.SyncItemsFound = st.itemsFound
		started := st.startedAt
		acc.SyncStartedAt = &started
	} else {
		acc.Syncing = false
		acc.SyncStage = ""
		acc.SyncItemsFound = 0
		acc.SyncStartedAt = nil
	}
	ws.syncMu.Unlock()
}

func (ws *userWorkspace) enrichAccounts(accounts []store.DriveAccount) int {
	syncingCount := 0
	for i := range accounts {
		ws.enrichAccount(&accounts[i])
		if accounts[i].Syncing {
			syncingCount++
		}
	}
	return syncingCount
}

func (ws *userWorkspace) hasActiveSync() bool {
	ws.syncMu.Lock()
	active := len(ws.syncStates) > 0
	ws.syncMu.Unlock()
	return active
}

func (ws *userWorkspace) setSyncProgress(accountID, stage string, itemsFound int) {
	ws.syncMu.Lock()
	if st, ok := ws.syncStates[accountID]; ok && st != nil {
		if stage != "" {
			st.stage = stage
		}
		if itemsFound > 0 {
			st.itemsFound = itemsFound
		}
	}
	ws.syncMu.Unlock()
}

func (ws *userWorkspace) startAccountSync(accountID string) <-chan struct{} {
	ws.syncMu.Lock()
	if existing, ok := ws.syncStates[accountID]; ok && existing != nil {
		ch := existing.done
		ws.syncMu.Unlock()
		return ch
	}

	syncCtx, cancel := context.WithCancel(ws.wsCtx)
	done := make(chan struct{})
	st := &accountSyncState{
		stage:     "Checking storage space…",
		startedAt: time.Now().UTC(),
		cancel:    cancel,
		done:      done,
	}
	ws.syncStates[accountID] = st
	ws.syncMu.Unlock()

	go func() {
		defer func() {
			cancel()
			ws.syncMu.Lock()
			if cur := ws.syncStates[accountID]; cur == st {
				delete(ws.syncStates, accountID)
			}
			ws.syncMu.Unlock()
			close(done)
		}()

		err := ws.syncAccountQuotaAndFiles(syncCtx, accountID, true)
		if err != nil {
			if !errors.Is(err, context.Canceled) && ws.wsCtx.Err() == nil {
				_ = ws.store.UpdateDriveAccountError(ws.wsCtx, accountID, err.Error())
			}
			return
		}
		if acc, gErr := ws.store.GetDriveAccount(ws.wsCtx, accountID); gErr == nil {
			_ = ws.store.LogActivity(ws.wsCtx, "DRIVE_SYNCED", "Synced quota and Google Drive metadata tree", acc.Email)
		}
	}()

	return done
}

func (ws *userWorkspace) cancelAccountSync(accountID string) {
	ws.syncMu.Lock()
	st := ws.syncStates[accountID]
	ws.syncMu.Unlock()
	if st == nil {
		return
	}
	st.cancel()
	select {
	case <-st.done:
	case <-time.After(3 * time.Second):
	}
}

func (ws *userWorkspace) ensureAccountRootFolder(ctx context.Context, accountID, accessToken string) (string, error) {
	acc, err := ws.store.GetDriveAccount(ctx, accountID)
	if err != nil {
		return "", err
	}
	if acc.RootFolderID != "" {
		return acc.RootFolderID, nil
	}
	rootID, err := ws.srv.drive.EnsureFolder(ctx, accessToken, gdrive.RootFolderName, "root")
	if err != nil {
		return "", err
	}
	_ = ws.store.UpdateDriveAccountRootFolder(ctx, accountID, rootID)
	return rootID, nil
}

func (ws *userWorkspace) syncAccountQuotaAndFiles(ctx context.Context, accountID string, syncFiles bool) error {
	ws.setSyncProgress(accountID, "Checking storage space…", 0)
	accessToken, acc, err := ws.getValidAccessToken(ctx, accountID)
	if err != nil {
		return err
	}
	quota, err := ws.srv.drive.FetchQuota(ctx, accessToken)
	if err != nil {
		_ = ws.store.UpdateDriveAccountError(ctx, accountID, err.Error())
		return err
	}
	if err := ws.store.UpdateDriveAccountQuota(ctx, accountID, quota.TotalBytes, quota.UsedBytes, quota.TrashBytes, time.Now().UTC()); err != nil {
		return err
	}

	if !syncFiles {
		return nil
	}

	ws.setSyncProgress(accountID, "Preparing Drive folders…", 0)
	rootID, err := ws.ensureAccountRootFolder(ctx, accountID, accessToken)
	if err != nil {
		return err
	}

	// Legacy narrow tokens ("drive_file") can only see Tessera's own app folder until reconnected
	if acc.ScopeMode == "drive_file" {
		folders, _ := ws.store.ListRawFolders(ctx)
		mappings, _ := ws.store.ListAllFolderMappings(ctx)
		parentIDs := []string{rootID}
		driveToLocalFolder := map[string]string{}
		validFolders := make(map[string]bool, len(folders))
		for _, fo := range folders {
			validFolders[fo.ID] = true
		}
		for _, m := range mappings {
			if m.AccountID == accountID && validFolders[m.FolderID] && m.DriveFolderID != "" {
				parentIDs = append(parentIDs, m.DriveFolderID)
				driveToLocalFolder[m.DriveFolderID] = m.FolderID
			}
		}

		ws.setSyncProgress(accountID, "Scanning app files…", 0)
		remoteFiles, err := ws.srv.drive.ListFilesInParents(ctx, accessToken, parentIDs)
		if err != nil {
			return err
		}

		seen := make(map[string]bool, len(remoteFiles))
		batch := make([]store.FileInput, 0, len(remoteFiles))
		for _, rf := range remoteFiles {
			seen[rf.ID] = true
			var folderPtr *string
			for _, p := range rf.Parents {
				if localFolderID, ok := driveToLocalFolder[p]; ok {
					v := localFolderID
					folderPtr = &v
					break
				}
			}
			batch = append(batch, store.FileInput{
				AccountID:   acc.ID,
				FolderID:    folderPtr,
				DriveFileID: rf.ID,
				Name:        rf.Name,
				MimeType:    rf.MimeType,
				SizeBytes:   rf.SizeBytes,
				Checksum:    rf.MD5Checksum,
				WebViewLink: rf.WebViewLink,
				Origin:      "tessera",
			})
		}
		if err := ws.store.BatchUpsertFiles(ctx, batch, 5000, nil); err != nil {
			return err
		}
		_, _ = ws.store.ReconcileAccountSyncedFiles(ctx, acc.ID, seen)
		ws.setSyncProgress(accountID, "Updating search index…", len(remoteFiles))
		_ = ws.index.Rebuild(ctx, ws.store)
		ws.scheduleCloudVaultPush()
		return nil
	}

	// Incremental Delta Sync ("changes.list"): 1 lightweight API call instead of re-crawling unchanged files!
	if acc.ChangesPageToken != "" {
		ws.setSyncProgress(accountID, "Checking incremental Google Drive changes…", 0)
		changes, newPageToken, tokenInvalid, deltaErr := ws.srv.drive.ListDriveChanges(
			ctx,
			accessToken,
			acc.ChangesPageToken,
			func(found int) {
				ws.setSyncProgress(accountID, fmt.Sprintf("Fetching Drive changes… (%d)", found), found)
			},
		)
		if deltaErr != nil && !tokenInvalid {
			return deltaErr
		}
		if deltaErr == nil && newPageToken != "" {
			if len(changes) == 0 {
				if newPageToken != acc.ChangesPageToken {
					_ = ws.store.UpdateDriveAccountChangesToken(ctx, acc.ID, newPageToken)
				}
				return nil
			}
			appliedCleanly, applyErr := ws.applyDriveChangesBatch(ctx, acc, accessToken, rootID, changes)
			if applyErr != nil {
				return applyErr
			}
			if appliedCleanly {
				_ = ws.store.UpdateDriveAccountChangesToken(ctx, acc.ID, newPageToken)
				ws.setSyncProgress(accountID, "Updating search index…", len(changes))
				if err := ws.index.Rebuild(ctx, ws.store); err != nil {
					return err
				}
				ws.scheduleCloudVaultPush()
				return nil
			}
		}
		// If tokenInvalid or an unmapped ancestor chain requires full topology reconciliation, fall through to full scan
	}

	// Capture incremental changes cursor BEFORE full scan so concurrent Drive edits during scan are replayed next tick
	startPageToken, _ := ws.srv.drive.FetchChangesStartPageToken(ctx, accessToken)

	// Full metadata-only Drive tree crawl ("drive_metadata" or "drive_full") — zero file bytes downloaded!
	ws.setSyncProgress(accountID, "Scanning Google Drive…", 0)
	myDriveRootID, _ := ws.srv.drive.FetchMyDriveRootID(ctx, accessToken)
	remoteFolders, remoteFiles, err := ws.srv.drive.ListOwnedDriveTreeProgress(ctx, accessToken, func(foldersFound, filesFound int) {
		tot := foldersFound + filesFound
		ws.setSyncProgress(accountID, fmt.Sprintf("Scanning Google Drive… (%d items found)", tot), tot)
	})
	if err != nil {
		return err
	}

	totalItems := len(remoteFolders) + len(remoteFiles)
	ws.setSyncProgress(accountID, fmt.Sprintf("Organizing %d folders…", len(remoteFolders)), totalItems)

	// Preload existing local folders & Drive mappings so already-mapped folders resolve in O(1) RAM,
	// and create/map any newly discovered folders in cooperative BFS level batches so concurrent OAuth
	// callbacks and parallel multi-account Drive syncs interleave without SQLite write starvation.
	existingFolders, _ := ws.store.ListRawFolders(ctx)
	existingMappings, _ := ws.store.ListAllFolderMappings(ctx)
	localFolderExists := make(map[string]bool, len(existingFolders))
	for _, fo := range existingFolders {
		localFolderExists[fo.ID] = true
	}
	mappedDriveToLocal := make(map[string]string, len(existingMappings))
	for _, m := range existingMappings {
		if m.AccountID == acc.ID && localFolderExists[m.FolderID] {
			mappedDriveToLocal[m.DriveFolderID] = m.FolderID
		}
	}

	// Map Drive folder ID -> local unified folder ID ("" represents Unified Root)
	driveToLocalFolder := map[string]string{
		rootID: "",
	}
	if myDriveRootID != "" {
		driveToLocalFolder[myDriveRootID] = ""
	}
	tesseraManagedDriveFolders := map[string]bool{
		rootID: true,
	}

	childrenByParent := make(map[string][]gdrive.RemoteFolder)
	allRemoteFolders := make([]gdrive.RemoteFolder, 0, len(remoteFolders))
	activeDriveFolderIDs := make(map[string]bool, len(remoteFolders))

	for _, rf := range remoteFolders {
		if rf.ID == rootID {
			continue // Promote Tessera root folder children directly into Unified Root
		}
		activeDriveFolderIDs[rf.ID] = true
		allRemoteFolders = append(allRemoteFolders, rf)
		if len(rf.Parents) == 0 {
			childrenByParent[""] = append(childrenByParent[""], rf)
			continue
		}
		for _, pid := range rf.Parents {
			childrenByParent[pid] = append(childrenByParent[pid], rf)
		}
	}

	visited := map[string]bool{}

	syncBFSFrontiers := func(initialParents []string) error {
		frontier := initialParents
		for len(frontier) > 0 {
			var nextFrontier []string
			var levelSpecs []store.SyncedFolderSpec
			var pendingIDs []string

			for _, currDriveParent := range frontier {
				localParent := driveToLocalFolder[currDriveParent]
				isTesseraBranch := tesseraManagedDriveFolders[currDriveParent]

				for _, child := range childrenByParent[currDriveParent] {
					if visited[child.ID] {
						continue
					}
					visited[child.ID] = true
					if isTesseraBranch {
						tesseraManagedDriveFolders[child.ID] = true
					}
					if existingLocalID, ok := mappedDriveToLocal[child.ID]; ok && existingLocalID != "" {
						driveToLocalFolder[child.ID] = existingLocalID
						nextFrontier = append(nextFrontier, child.ID)
						continue
					}
					levelSpecs = append(levelSpecs, store.SyncedFolderSpec{
						DriveFolderID: child.ID,
						LocalParentID: localParent,
						Name:          child.Name,
						Color:         acc.Color,
					})
					pendingIDs = append(pendingIDs, child.ID)
				}
			}

			if len(levelSpecs) > 0 {
				resolved, bErr := ws.store.BatchEnsureSyncedFoldersLevel(ctx, acc.ID, levelSpecs, 200)
				if bErr != nil {
					return bErr
				}
				for _, cid := range pendingIDs {
					if localID := resolved[cid]; localID != "" {
						mappedDriveToLocal[cid] = localID
						driveToLocalFolder[cid] = localID
						nextFrontier = append(nextFrontier, cid)
					}
				}
			}

			frontier = nextFrontier
		}
		return nil
	}

	// 1. Top-down BFS from My Drive root, Tessera app folder, and parentless items
	rootSeeds := []string{rootID, ""}
	if myDriveRootID != "" && myDriveRootID != rootID {
		rootSeeds = append([]string{myDriveRootID}, rootSeeds...)
	}
	if err := syncBFSFrontiers(rootSeeds); err != nil {
		return err
	}

	// 2. Attach any remaining owned folders (whose parent lies outside My Drive root) to Unified Root
	var orphanSpecs []store.SyncedFolderSpec
	var orphanPendingIDs []string
	var orphanFrontier []string
	for _, rf := range allRemoteFolders {
		if visited[rf.ID] {
			continue
		}
		visited[rf.ID] = true
		if existingLocalID, ok := mappedDriveToLocal[rf.ID]; ok && existingLocalID != "" {
			driveToLocalFolder[rf.ID] = existingLocalID
			orphanFrontier = append(orphanFrontier, rf.ID)
			continue
		}
		orphanSpecs = append(orphanSpecs, store.SyncedFolderSpec{
			DriveFolderID: rf.ID,
			LocalParentID: "",
			Name:          rf.Name,
			Color:         acc.Color,
		})
		orphanPendingIDs = append(orphanPendingIDs, rf.ID)
	}
	if len(orphanSpecs) > 0 {
		resolved, bErr := ws.store.BatchEnsureSyncedFoldersLevel(ctx, acc.ID, orphanSpecs, 200)
		if bErr != nil {
			return bErr
		}
		for _, cid := range orphanPendingIDs {
			if localID := resolved[cid]; localID != "" {
				mappedDriveToLocal[cid] = localID
				driveToLocalFolder[cid] = localID
				orphanFrontier = append(orphanFrontier, cid)
			}
		}
	}
	if len(orphanFrontier) > 0 {
		if err := syncBFSFrontiers(orphanFrontier); err != nil {
			return err
		}
	}
	_ = ws.store.ReconcileAccountFolderMappings(ctx, acc.ID, activeDriveFolderIDs)

	seenFiles := make(map[string]bool, len(remoteFiles))
	batchInputs := make([]store.FileInput, 0, len(remoteFiles))
	for _, rf := range remoteFiles {
		seenFiles[rf.ID] = true
		var folderPtr *string
		origin := "existing"
		for _, p := range rf.Parents {
			if tesseraManagedDriveFolders[p] && acc.ScopeMode != "drive_full" {
				origin = "tessera"
			}
			if localID, ok := driveToLocalFolder[p]; ok && localID != "" {
				v := localID
				folderPtr = &v
				break
			}
		}
		if acc.ScopeMode == "drive_full" {
			origin = "tessera" // full drive scope allows full operations
		}
		var createdPtr *time.Time
		if !rf.CreatedAt.IsZero() {
			t := rf.CreatedAt
			createdPtr = &t
		}
		batchInputs = append(batchInputs, store.FileInput{
			AccountID:   acc.ID,
			FolderID:    folderPtr,
			DriveFileID: rf.ID,
			Name:        rf.Name,
			MimeType:    rf.MimeType,
			SizeBytes:   rf.SizeBytes,
			Checksum:    rf.MD5Checksum,
			WebViewLink: rf.WebViewLink,
			Origin:      origin,
			CreatedAt:   createdPtr,
		})
	}

	if len(batchInputs) > 0 {
		ws.setSyncProgress(accountID, fmt.Sprintf("Indexing %d files…", len(batchInputs)), totalItems)
		if err := ws.store.BatchUpsertFiles(ctx, batchInputs, 500, func(done, total int) {
			ws.setSyncProgress(accountID, fmt.Sprintf("Indexing files… (%d / %d)", done, total), totalItems)
		}); err != nil {
			return err
		}
	}

	_, _ = ws.store.ReconcileAccountSyncedFiles(ctx, acc.ID, seenFiles)
	if startPageToken != "" {
		_ = ws.store.UpdateDriveAccountChangesToken(ctx, acc.ID, startPageToken)
	}
	ws.setSyncProgress(accountID, "Building fast search index…", totalItems)
	if err := ws.index.Rebuild(ctx, ws.store); err != nil {
		return err
	}
	ws.scheduleCloudVaultPush()
	return nil
}

// applyDriveChangesBatch applies a chronological changes.list delta batch directly to SQLite.
// Returns appliedCleanly=false if a newly created/moved item references an unknown unmapped parent folder,
// signaling the caller to self-heal via a full tree scan.
func (ws *userWorkspace) applyDriveChangesBatch(
	ctx context.Context,
	acc *store.DriveAccount,
	accessToken string,
	rootID string,
	changes []gdrive.DriveChange,
) (bool, error) {
	// Keep only the latest state per Drive FileID in chronological order
	latestIdx := make(map[string]int, len(changes))
	for i, ch := range changes {
		if ch.FileID != "" {
			latestIdx[ch.FileID] = i
		}
	}
	deduped := make([]gdrive.DriveChange, 0, len(latestIdx))
	for i, ch := range changes {
		if ch.FileID != "" && latestIdx[ch.FileID] == i {
			deduped = append(deduped, ch)
		}
	}

	myDriveRootID, _ := ws.srv.drive.FetchMyDriveRootID(ctx, accessToken)

	existingFolders, _ := ws.store.ListRawFolders(ctx)
	existingMappings, _ := ws.store.ListAllFolderMappings(ctx)
	localFolderExists := make(map[string]bool, len(existingFolders))
	for _, fo := range existingFolders {
		localFolderExists[fo.ID] = true
	}

	driveToLocalFolder := map[string]string{
		rootID: "",
	}
	if myDriveRootID != "" {
		driveToLocalFolder[myDriveRootID] = ""
	}
	tesseraManagedDriveFolders := map[string]bool{
		rootID: true,
	}
	for _, m := range existingMappings {
		if m.AccountID == acc.ID && localFolderExists[m.FolderID] {
			driveToLocalFolder[m.DriveFolderID] = m.FolderID
		}
	}

	var activeFolderChanges []gdrive.DriveChange
	var activeFileChanges []gdrive.DriveChange

	for _, ch := range deduped {
		if ch.FileID == rootID {
			continue
		}
		if ch.Removed || !ch.HasFileMeta || !ch.OwnedByMe {
			_ = ws.store.DeleteFileByDriveID(ctx, acc.ID, ch.FileID)
			_ = ws.store.DeleteDriveFolderMapping(ctx, acc.ID, ch.FileID)
			delete(driveToLocalFolder, ch.FileID)
			continue
		}
		if ch.IsFolder {
			if ch.Trashed {
				_ = ws.store.DeleteDriveFolderMapping(ctx, acc.ID, ch.FileID)
				delete(driveToLocalFolder, ch.FileID)
			} else {
				activeFolderChanges = append(activeFolderChanges, ch)
			}
			continue
		}
		if ch.Trashed {
			_ = ws.store.SetFileTrashedByDriveID(ctx, acc.ID, ch.FileID, true)
		} else {
			activeFileChanges = append(activeFileChanges, ch)
		}
	}

	// Resolve active folder creates/renames/moves top-down
	unresolvedFolders := activeFolderChanges
	for len(unresolvedFolders) > 0 {
		progressed := false
		var stillPending []gdrive.DriveChange
		for _, fc := range unresolvedFolders {
			localParentID := ""
			parentKnown := len(fc.Parents) == 0
			fromTesseraRoot := false
			for _, pid := range fc.Parents {
				if lp, ok := driveToLocalFolder[pid]; ok {
					localParentID = lp
					parentKnown = true
					if tesseraManagedDriveFolders[pid] {
						fromTesseraRoot = true
					}
					break
				}
			}
			if !parentKnown {
				stillPending = append(stillPending, fc)
				continue
			}

			var parentPtr *string
			if localParentID != "" {
				v := localParentID
				parentPtr = &v
			}

			if existingLocalID, alreadyMapped := driveToLocalFolder[fc.FileID]; alreadyMapped && existingLocalID != "" {
				nameCopy := fc.Name
				_, _ = ws.store.UpdateFolder(ctx, existingLocalID, &nameCopy, nil, true, parentPtr)
			} else {
				fo, err := ws.store.FindOrCreateFolderByName(ctx, parentPtr, fc.Name, acc.Color)
				if err != nil {
					return false, err
				}
				_ = ws.store.SetFolderDriveMapping(ctx, fo.ID, acc.ID, fc.FileID)
				driveToLocalFolder[fc.FileID] = fo.ID
			}
			if fromTesseraRoot {
				tesseraManagedDriveFolders[fc.FileID] = true
			}
			progressed = true
		}
		if !progressed {
			// Unmapped ancestor folder exists outside our current mapping graph -> trigger clean full rescan
			return false, nil
		}
		unresolvedFolders = stillPending
	}

	// Apply active file creates/renames/moves/restores
	if len(activeFileChanges) > 0 {
		batch := make([]store.FileInput, 0, len(activeFileChanges))
		for _, fc := range activeFileChanges {
			var folderPtr *string
			origin := "existing"
			parentKnown := len(fc.Parents) == 0
			for _, pid := range fc.Parents {
				if tesseraManagedDriveFolders[pid] && acc.ScopeMode != "drive_full" {
					origin = "tessera"
				}
				if localID, ok := driveToLocalFolder[pid]; ok {
					parentKnown = true
					if localID != "" {
						v := localID
						folderPtr = &v
					}
					break
				}
			}
			if !parentKnown {
				return false, nil
			}
			if acc.ScopeMode == "drive_full" {
				origin = "tessera"
			}
			var createdPtr *time.Time
			if !fc.CreatedAt.IsZero() {
				t := fc.CreatedAt
				createdPtr = &t
			}
			batch = append(batch, store.FileInput{
				AccountID:   acc.ID,
				FolderID:    folderPtr,
				DriveFileID: fc.FileID,
				Name:        fc.Name,
				MimeType:    fc.MimeType,
				SizeBytes:   fc.SizeBytes,
				Checksum:    fc.MD5Checksum,
				WebViewLink: fc.WebViewLink,
				Origin:      origin,
				CreatedAt:   createdPtr,
			})
		}
		if err := ws.store.BatchUpsertFiles(ctx, batch, 5000, nil); err != nil {
			return false, err
		}
	}

	return true, nil
}

func (s *Server) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ws := s.workspaceFromCtx(ctx)
	accounts, err := ws.store.ListDriveAccounts(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load Drive accounts.")
		return
	}
	policy, err := ws.store.GetRoutingPolicy(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load routing policy.")
		return
	}

	syncingCount := ws.enrichAccounts(accounts)

	var totalBytes, usedBytes, availableBytes, managedBytes int64
	var managedFiles int
	hasUnlimited := false
	for _, a := range accounts {
		usedBytes += a.UsedBytes
		managedBytes += a.ManagedBytes
		managedFiles += a.ManagedFiles
		if a.TotalBytes == nil {
			hasUnlimited = true
		} else {
			totalBytes += *a.TotalBytes
		}
		if a.AvailableBytes != nil {
			availableBytes += *a.AvailableBytes
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"accounts": accounts,
		"pool": map[string]any{
			"accountCount":   len(accounts),
			"totalBytes":     totalBytes,
			"usedBytes":      usedBytes,
			"availableBytes": availableBytes,
			"managedFiles":   managedFiles,
			"managedBytes":   managedBytes,
			"hasUnlimited":   hasUnlimited,
			"syncingCount":   syncingCount,
			"anySyncing":     syncingCount > 0,
		},
		"routingPolicy": policy,
	})
}

func (s *Server) handleUpdateAccount(w http.ResponseWriter, r *http.Request) {
	ws := s.workspaceFromCtx(r.Context())
	id := r.PathValue("id")
	var req struct {
		Alias string `json:"alias"`
		Color string `json:"color"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_JSON", "Invalid JSON payload.")
		return
	}
	alias := strings.TrimSpace(req.Alias)
	if alias == "" || len(alias) > 64 {
		writeErr(w, http.StatusBadRequest, "INVALID_ALIAS", "Alias must be 1 to 64 characters.")
		return
	}
	color := strings.TrimSpace(req.Color)
	if !hexColorRe.MatchString(color) {
		writeErr(w, http.StatusBadRequest, "INVALID_COLOR", "Color must be a 6-digit hex color like #E06D53.")
		return
	}

	acc, err := ws.store.UpdateDriveAccountMeta(r.Context(), id, alias, color)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "Drive account not found.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to update Drive account.")
		return
	}
	_ = ws.index.RefreshMetadata(r.Context(), ws.store)
	ws.scheduleCloudVaultPush()
	ws.enrichAccount(acc)
	writeJSON(w, http.StatusOK, map[string]any{"account": acc})
}

func (s *Server) handleSyncAccount(w http.ResponseWriter, r *http.Request) {
	ws := s.workspaceFromCtx(r.Context())
	id := r.PathValue("id")
	acc, err := ws.store.GetDriveAccount(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "Drive account not found.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load Drive account.")
		return
	}

	done := ws.startAccountSync(id)
	if r.URL.Query().Get("wait") == "1" {
		select {
		case <-done:
		case <-r.Context().Done():
			return
		}
		acc, _ = ws.store.GetDriveAccount(r.Context(), id)
		if acc != nil && acc.LastError != "" {
			writeErr(w, http.StatusBadGateway, "DRIVE_SYNC_FAILED", acc.LastError)
			return
		}
	}

	ws.enrichAccount(acc)
	writeJSON(w, http.StatusOK, map[string]any{"account": acc})
}

func (s *Server) handleSyncAllAccounts(w http.ResponseWriter, r *http.Request) {
	ws := s.workspaceFromCtx(r.Context())
	// Pull any fresher cross-device vault snapshot from primary Google Drive appDataFolder before syncing
	_, _ = ws.PullCloudVaultSnapshot(r.Context(), "")

	accounts, err := ws.store.ListDriveAccounts(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to list accounts.")
		return
	}
	wait := r.URL.Query().Get("wait") == "1"
	chans := make([]<-chan struct{}, 0, len(accounts))
	for _, acc := range accounts {
		chans = append(chans, ws.startAccountSync(acc.ID))
	}
	if wait {
		for _, ch := range chans {
			select {
			case <-ch:
			case <-r.Context().Done():
				return
			}
		}
	}

	updated, _ := ws.store.ListDriveAccounts(r.Context())
	ws.enrichAccounts(updated)
	var errs []string
	if wait {
		for _, acc := range updated {
			if acc.LastError != "" {
				errs = append(errs, fmt.Sprintf("%s: %s", acc.Email, acc.LastError))
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts": updated,
		"errors":   errs,
	})
}

func (s *Server) handleDisconnectAccount(w http.ResponseWriter, r *http.Request) {
	ws := s.workspaceFromCtx(r.Context())
	id := r.PathValue("id")
	acc, err := ws.store.GetDriveAccount(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "Drive account not found.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load Drive account.")
		return
	}

	// Stop any in-progress background sync before removing account rows
	ws.cancelAccountSync(id)

	// Best-effort OAuth token revocation with Google before deleting local secrets
	revokeCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if refreshTok, err := ws.vault.Open(acc.RefreshTokenEnc); err == nil && refreshTok != "" {
		_ = s.drive.RevokeToken(revokeCtx, refreshTok)
	} else if accessTok, err := ws.vault.Open(acc.AccessTokenEnc); err == nil && accessTok != "" {
		_ = s.drive.RevokeToken(revokeCtx, accessTok)
	}

	if err := ws.store.DeleteDriveAccount(r.Context(), id); err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to remove Drive account.")
		return
	}
	_ = ws.index.RefreshMetadata(r.Context(), ws.store)
	_ = ws.store.LogActivity(r.Context(), "DRIVE_DISCONNECTED", fmt.Sprintf("Disconnected and revoked tokens for %s", acc.Email), acc.Email)
	ws.scheduleCloudVaultPush()
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleSaveRoutingPolicy(w http.ResponseWriter, r *http.Request) {
	ws := s.workspaceFromCtx(r.Context())
	var req struct {
		Mode              string   `json:"mode"`
		OrderedAccountIDs []string `json:"orderedAccountIds"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_JSON", "Invalid JSON payload.")
		return
	}
	switch req.Mode {
	case "most_available", "round_robin", "priority":
	default:
		writeErr(w, http.StatusBadRequest, "INVALID_MODE", "Routing mode must be most_available, round_robin, or priority.")
		return
	}

	policy, err := ws.store.SaveRoutingPolicy(r.Context(), req.Mode, req.OrderedAccountIDs)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to save routing policy.")
		return
	}
	_ = ws.store.LogActivity(r.Context(), "ROUTING_UPDATED", "Set smart upload routing to "+req.Mode, "")
	ws.scheduleCloudVaultPush()
	writeJSON(w, http.StatusOK, map[string]any{"routingPolicy": policy})
}
