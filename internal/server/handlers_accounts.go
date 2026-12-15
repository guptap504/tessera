package server

import (
	"context"
	"errors"
	"fmt"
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

func (s *Server) resolveOAuthCredentials(ctx context.Context, r *http.Request) (*resolvedOAuth, error) {
	cfg, err := s.store.GetOAuthConfig(ctx)
	if err == nil {
		cid, err1 := s.vault.Open(cfg.ClientIDEnc)
		csec, err2 := s.vault.Open(cfg.ClientSecretEnc)
		if err1 == nil && err2 == nil && cid != "" && csec != "" {
			redirect := cfg.RedirectURI
			if redirect == "" {
				redirect = s.defaultRedirectURI(r)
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

	if s.hasBuiltinOAuth() {
		return &resolvedOAuth{
			ClientID:     strings.TrimSpace(s.cfg.BuiltinOAuthClientID),
			ClientSecret: strings.TrimSpace(s.cfg.BuiltinOAuthClientSecret),
			RedirectURI:  s.defaultRedirectURI(r),
			ScopeMode:    "drive_metadata",
			Source:       "builtin",
		}, nil
	}
	return nil, store.ErrNotFound
}

func (s *Server) handleGetOAuthConfig(w http.ResponseWriter, r *http.Request) {
	defaultRedirect := s.defaultRedirectURI(r)
	hasBuiltin := s.hasBuiltinOAuth()

	cfg, err := s.store.GetOAuthConfig(r.Context())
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

	clientID, _ := s.vault.Open(cfg.ClientIDEnc)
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
	if err := s.store.DeleteOAuthConfig(r.Context()); err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to clear custom OAuth override.")
		return
	}
	_ = s.store.LogActivity(r.Context(), "OAUTH_RESET", "Reverted OAuth configuration to built-in credentials", "")
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "usingBuiltin": s.hasBuiltinOAuth()})
}

func (s *Server) handleSaveOAuthConfig(w http.ResponseWriter, r *http.Request) {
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
		secretEnc, err = s.vault.Seal(trimmedSecret)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "CRYPTO_ERROR", "Failed to encrypt Client Secret.")
			return
		}
	} else {
		existing, err := s.store.GetOAuthConfig(r.Context())
		if err != nil || existing.ClientSecretEnc == "" {
			writeErr(w, http.StatusBadRequest, "CLIENT_SECRET_REQUIRED", "Google OAuth Client Secret is required for initial setup.")
			return
		}
		secretEnc = existing.ClientSecretEnc
	}

	clientIDEnc, err := s.vault.Seal(clientID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "CRYPTO_ERROR", "Failed to encrypt Client ID.")
		return
	}

	err = s.store.SaveOAuthConfig(r.Context(), store.OAuthConfig{
		ClientIDEnc:     clientIDEnc,
		ClientSecretEnc: secretEnc,
		RedirectURI:     redirectURI,
		ScopeMode:       scopeMode,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to save OAuth configuration.")
		return
	}

	_ = s.store.LogActivity(r.Context(), "OAUTH_CONFIGURED", fmt.Sprintf("Updated Google OAuth config (scope: %s)", scopeMode), "")
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "redirectUri": redirectURI, "scopeMode": scopeMode})
}

func (s *Server) handleGoogleStart(w http.ResponseWriter, r *http.Request) {
	resolved, err := s.resolveOAuthCredentials(r.Context(), r)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusPreconditionRequired, "OAUTH_NOT_CONFIGURED", "Google OAuth credentials are not configured.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load OAuth configuration.")
		return
	}

	rawState, err := crypto.RandomToken(32)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "CRYPTO_ERROR", "Failed to generate OAuth state.")
		return
	}
	verifier, err := crypto.RandomToken(32)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "CRYPTO_ERROR", "Failed to generate PKCE verifier.")
		return
	}

	err = s.store.CreateOAuthState(r.Context(), store.OAuthState{
		StateHash:    crypto.HashToken(rawState),
		CodeVerifier: verifier,
		RedirectURI:  resolved.RedirectURI,
		ScopeMode:    resolved.ScopeMode,
		ExpiresAt:    time.Now().UTC().Add(12 * time.Minute),
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to store OAuth state.")
		return
	}

	authURL := s.drive.BuildAuthURL(resolved.ClientID, resolved.RedirectURI, rawState, crypto.PKCEChallenge(verifier), resolved.ScopeMode)
	writeJSON(w, http.StatusOK, map[string]string{
		"authUrl":     authURL,
		"redirectUri": resolved.RedirectURI,
	})
}

func (s *Server) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	if oauthErr := r.URL.Query().Get("error"); oauthErr != "" {
		http.Redirect(w, r, "/?oauth=error&reason="+url.QueryEscape(oauthErr), http.StatusFound)
		return
	}
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	if code == "" || state == "" {
		http.Redirect(w, r, "/?oauth=error&reason=missing_params", http.StatusFound)
		return
	}

	acc, err := s.completeGoogleOAuthExchange(r.Context(), code, state)
	if err != nil {
		http.Redirect(w, r, "/?oauth=error&reason="+url.QueryEscape(err.Error()), http.StatusFound)
		return
	}
	http.Redirect(w, r, "/?oauth=connected&email="+url.QueryEscape(acc.Email), http.StatusFound)
}

// handleGoogleManualExchange lets a remote Tailscale user paste the redirected callback URL
// when using a http://localhost:8480 OAuth redirect URI from a separate device on the tailnet.
func (s *Server) handleGoogleManualExchange(w http.ResponseWriter, r *http.Request) {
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

	acc, err := s.completeGoogleOAuthExchange(r.Context(), code, state)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "OAUTH_EXCHANGE_FAILED", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"account": acc})
}

func (s *Server) completeGoogleOAuthExchange(ctx context.Context, code, rawState string) (*store.DriveAccount, error) {
	st, err := s.store.ConsumeOAuthState(ctx, crypto.HashToken(rawState), time.Now().UTC())
	if err != nil {
		return nil, errors.New("OAuth state expired or already used; start connection again")
	}

	resolved, err := s.resolveOAuthCredentials(ctx, nil)
	if err != nil {
		return nil, errors.New("Google OAuth configuration missing")
	}
	clientID := resolved.ClientID
	clientSecret := resolved.ClientSecret

	tok, err := s.drive.ExchangeCode(ctx, clientID, clientSecret, st.RedirectURI, code, st.CodeVerifier)
	if err != nil {
		return nil, err
	}

	profile, err := s.drive.FetchUserInfo(ctx, tok.AccessToken)
	if err != nil {
		return nil, err
	}

	accessEnc, err := s.vault.Seal(tok.AccessToken)
	if err != nil {
		return nil, err
	}
	var refreshEnc string
	if tok.RefreshToken != "" {
		refreshEnc, err = s.vault.Seal(tok.RefreshToken)
		if err != nil {
			return nil, err
		}
	}

	acc, err := s.store.UpsertDriveAccount(ctx, store.DriveAccountInput{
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
		_ = s.store.DeleteDriveAccount(ctx, acc.ID)
		return nil, errors.New("Google did not issue a refresh token; revoke previous app access at myaccount.google.com/permissions and retry")
	}

	// Ensure Tessera root folder, initial quota sync, and full metadata tree index
	_, _ = s.ensureAccountRootFolder(ctx, acc.ID, tok.AccessToken)
	_ = s.syncAccountQuotaAndFiles(ctx, acc.ID, true)

	updatedAcc, err := s.store.GetDriveAccount(ctx, acc.ID)
	if err != nil {
		return acc, nil
	}
	_ = s.store.LogActivity(ctx, "DRIVE_CONNECTED", fmt.Sprintf("Connected Google Drive %s (%s)", updatedAcc.Alias, updatedAcc.Email), updatedAcc.Email)
	return updatedAcc, nil
}

func (s *Server) ensureAccountRootFolder(ctx context.Context, accountID, accessToken string) (string, error) {
	acc, err := s.store.GetDriveAccount(ctx, accountID)
	if err != nil {
		return "", err
	}
	if acc.RootFolderID != "" {
		return acc.RootFolderID, nil
	}
	rootID, err := s.drive.EnsureFolder(ctx, accessToken, gdrive.RootFolderName, "root")
	if err != nil {
		return "", err
	}
	_ = s.store.UpdateDriveAccountRootFolder(ctx, accountID, rootID)
	return rootID, nil
}

func (s *Server) syncAccountQuotaAndFiles(ctx context.Context, accountID string, syncFiles bool) error {
	accessToken, acc, err := s.getValidAccessToken(ctx, accountID)
	if err != nil {
		return err
	}
	quota, err := s.drive.FetchQuota(ctx, accessToken)
	if err != nil {
		_ = s.store.UpdateDriveAccountError(ctx, accountID, err.Error())
		return err
	}
	if err := s.store.UpdateDriveAccountQuota(ctx, accountID, quota.TotalBytes, quota.UsedBytes, quota.TrashBytes, time.Now().UTC()); err != nil {
		return err
	}

	if !syncFiles {
		return nil
	}

	rootID, err := s.ensureAccountRootFolder(ctx, accountID, accessToken)
	if err != nil {
		return err
	}

	// Legacy narrow tokens ("drive_file") can only see Tessera's own app folder until reconnected
	if acc.ScopeMode == "drive_file" {
		folders, _ := s.store.ListFolders(ctx, nil, true)
		parentIDs := []string{rootID}
		driveToLocalFolder := map[string]string{}
		for _, fo := range folders {
			if dfid, err := s.store.GetFolderDriveMapping(ctx, fo.ID, accountID); err == nil && dfid != "" {
				parentIDs = append(parentIDs, dfid)
				driveToLocalFolder[dfid] = fo.ID
			}
		}

		remoteFiles, err := s.drive.ListFilesInParents(ctx, accessToken, parentIDs)
		if err != nil {
			return err
		}

		seen := make(map[string]bool, len(remoteFiles))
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
			_, _ = s.store.UpsertFile(ctx, store.FileInput{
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
		_, _ = s.store.ReconcileAccountSyncedFiles(ctx, acc.ID, seen)
		return nil
	}

	// Full metadata-only Drive tree crawl ("drive_metadata" or "drive_full") — zero file bytes downloaded!
	myDriveRootID, _ := s.drive.FetchMyDriveRootID(ctx, accessToken)
	remoteFolders, remoteFiles, err := s.drive.ListOwnedDriveTree(ctx, accessToken)
	if err != nil {
		return err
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

	// Top-down BFS from My Drive root & Tessera app folder so nested folder trees reconstruct cleanly
	queue := []string{rootID}
	if myDriveRootID != "" && myDriveRootID != rootID {
		queue = append([]string{myDriveRootID}, queue...)
	}
	visited := map[string]bool{}

	ensureLocalForRemote := func(rf gdrive.RemoteFolder, localParentID string, fromTesseraRoot bool) string {
		if existingLocalID, err := s.store.GetLocalFolderByDriveID(ctx, acc.ID, rf.ID); err == nil && existingLocalID != "" {
			if _, err := s.store.GetFolder(ctx, existingLocalID); err == nil {
				driveToLocalFolder[rf.ID] = existingLocalID
				if fromTesseraRoot {
					tesseraManagedDriveFolders[rf.ID] = true
				}
				return existingLocalID
			}
		}
		var parentPtr *string
		if localParentID != "" {
			v := localParentID
			parentPtr = &v
		}
		fo, err := s.store.FindOrCreateFolderByName(ctx, parentPtr, rf.Name, acc.Color)
		if err != nil {
			return ""
		}
		_ = s.store.SetFolderDriveMapping(ctx, fo.ID, acc.ID, rf.ID)
		driveToLocalFolder[rf.ID] = fo.ID
		if fromTesseraRoot {
			tesseraManagedDriveFolders[rf.ID] = true
		}
		return fo.ID
	}

	for len(queue) > 0 {
		currDriveParent := queue[0]
		queue = queue[1:]
		localParent := driveToLocalFolder[currDriveParent]
		isTesseraBranch := tesseraManagedDriveFolders[currDriveParent]

		for _, child := range childrenByParent[currDriveParent] {
			if visited[child.ID] {
				continue
			}
			visited[child.ID] = true
			if ensureLocalForRemote(child, localParent, isTesseraBranch) != "" {
				queue = append(queue, child.ID)
			}
		}
	}

	// Attach any remaining owned folders (whose parent lies outside My Drive root) to Unified Root
	for _, rf := range allRemoteFolders {
		if visited[rf.ID] {
			continue
		}
		visited[rf.ID] = true
		if ensureLocalForRemote(rf, "", false) != "" {
			subQueue := []string{rf.ID}
			for len(subQueue) > 0 {
				curr := subQueue[0]
				subQueue = subQueue[1:]
				lp := driveToLocalFolder[curr]
				for _, child := range childrenByParent[curr] {
					if visited[child.ID] {
						continue
					}
					visited[child.ID] = true
					if ensureLocalForRemote(child, lp, false) != "" {
						subQueue = append(subQueue, child.ID)
					}
				}
			}
		}
	}
	_ = s.store.ReconcileAccountFolderMappings(ctx, acc.ID, activeDriveFolderIDs)

	seenFiles := make(map[string]bool, len(remoteFiles))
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
		_, _ = s.store.UpsertFile(ctx, store.FileInput{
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
	_, _ = s.store.ReconcileAccountSyncedFiles(ctx, acc.ID, seenFiles)
	return nil
}

func (s *Server) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	accounts, err := s.store.ListDriveAccounts(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load Drive accounts.")
		return
	}
	policy, err := s.store.GetRoutingPolicy(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load routing policy.")
		return
	}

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
		},
		"routingPolicy": policy,
	})
}

func (s *Server) handleUpdateAccount(w http.ResponseWriter, r *http.Request) {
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

	acc, err := s.store.UpdateDriveAccountMeta(r.Context(), id, alias, color)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "Drive account not found.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to update Drive account.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"account": acc})
}

func (s *Server) handleSyncAccount(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.syncAccountQuotaAndFiles(r.Context(), id, true); err != nil {
		writeErr(w, http.StatusBadGateway, "DRIVE_SYNC_FAILED", err.Error())
		return
	}
	acc, err := s.store.GetDriveAccount(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "Drive account not found.")
		return
	}
	_ = s.store.LogActivity(r.Context(), "DRIVE_SYNCED", "Synced quota and remote folder files", acc.Email)
	writeJSON(w, http.StatusOK, map[string]any{"account": acc})
}

func (s *Server) handleSyncAllAccounts(w http.ResponseWriter, r *http.Request) {
	accounts, err := s.store.ListDriveAccounts(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to list accounts.")
		return
	}
	var errs []string
	for _, acc := range accounts {
		if err := s.syncAccountQuotaAndFiles(r.Context(), acc.ID, true); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", acc.Email, err))
		}
	}
	updated, _ := s.store.ListDriveAccounts(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts": updated,
		"errors":   errs,
	})
}

func (s *Server) handleDisconnectAccount(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	acc, err := s.store.GetDriveAccount(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "Drive account not found.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load Drive account.")
		return
	}

	// Best-effort OAuth token revocation with Google before deleting local secrets
	revokeCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if refreshTok, err := s.vault.Open(acc.RefreshTokenEnc); err == nil && refreshTok != "" {
		_ = s.drive.RevokeToken(revokeCtx, refreshTok)
	} else if accessTok, err := s.vault.Open(acc.AccessTokenEnc); err == nil && accessTok != "" {
		_ = s.drive.RevokeToken(revokeCtx, accessTok)
	}

	if err := s.store.DeleteDriveAccount(r.Context(), id); err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to remove Drive account.")
		return
	}
	_ = s.store.LogActivity(r.Context(), "DRIVE_DISCONNECTED", fmt.Sprintf("Disconnected and revoked tokens for %s", acc.Email), acc.Email)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleSaveRoutingPolicy(w http.ResponseWriter, r *http.Request) {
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

	policy, err := s.store.SaveRoutingPolicy(r.Context(), req.Mode, req.OrderedAccountIDs)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to save routing policy.")
		return
	}
	_ = s.store.LogActivity(r.Context(), "ROUTING_UPDATED", "Set smart upload routing to "+req.Mode, "")
	writeJSON(w, http.StatusOK, map[string]any{"routingPolicy": policy})
}
