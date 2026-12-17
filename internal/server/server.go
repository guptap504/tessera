package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tessera/internal/crypto"
	"tessera/internal/gdrive"
	"tessera/internal/netinfo"
	"tessera/internal/store"
	"tessera/internal/updater"
)

const (
	sessionCookieName    = "tessera_session"
	oauthLoginCookieName = "tessera_oauth_login"
)

type pendingGoogleLogin struct {
	stateHash       string
	browserBindHash string
	codeVerifier    string
	redirectURI     string
	scopeMode       string
	forcedConsent   bool
	expiresAt       time.Time
}

type Config struct {
	DataDir                  string
	DisallowSignup           bool
	AndroidLoopbackBridge    bool
	ListenAddr               string
	TailscaleOnly            bool
	MaxUploadBytes           int64
	SessionTTL               time.Duration
	StaticFS                 fs.FS
	BuiltinOAuthClientID     string
	BuiltinOAuthClientSecret string
	AppVersion               string
	GitHubRepo               string
	GitHubAPIBaseURL         string
	UpdaterExecutablePath    string
	UpdaterGOOS              string
	UpdaterGOARCH            string
	UpdaterSkipExecVerify    bool
	UpdateInitialDelay       time.Duration
	UpdateCheckInterval      time.Duration
	AutoSyncTickUnit         time.Duration
	CloudSyncDebounce        time.Duration
	DisableBackgroundLoops   bool
	OnSelfUpdateReady        func(newVersion, exePath string)
}

type accountSyncState struct {
	stage      string
	itemsFound int
	startedAt  time.Time
	lastErr    string
	cancel     context.CancelFunc
	done       chan struct{}
}

type Server struct {
	tenants          *tenantManager
	rootVault        *crypto.Vault
	drive            *gdrive.Client
	updater          *updater.Manager
	cfg              Config
	mux              *http.ServeMux
	limiter          *ipRateLimiter
	loginMu          sync.Mutex
	loginStates      map[string]pendingGoogleLogin
	activeUploads    atomic.Int64
	bgCtx            context.Context
	bgCancel         context.CancelFunc
	bgWg             sync.WaitGroup
	closeOnce        sync.Once
	autoUpdateWakeCh chan struct{}
}

type ctxKey int

const (
	sessionCtxKey   ctxKey = 1
	workspaceCtxKey ctxKey = 2
)

func New(seedStore *store.Store, vault *crypto.Vault, driveClient *gdrive.Client, cfg Config) *Server {
	if cfg.MaxUploadBytes <= 0 {
		cfg.MaxUploadBytes = 15 * 1024 * 1024 * 1024 // 15 GB default per-file cap
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 14 * 24 * time.Hour
	}
	if driveClient == nil {
		driveClient = gdrive.NewClient()
	}
	if strings.TrimSpace(cfg.DataDir) != "" {
		_ = store.SetTempDirectory(filepath.Join(cfg.DataDir, ".sqlite_tmp"))
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())

	s := &Server{
		rootVault:        vault,
		drive:            driveClient,
		cfg:              cfg,
		mux:              http.NewServeMux(),
		limiter:          newIPRateLimiter(10, time.Minute),
		loginStates:      make(map[string]pendingGoogleLogin),
		bgCtx:            bgCtx,
		bgCancel:         bgCancel,
		autoUpdateWakeCh: make(chan struct{}, 1),
	}

	tm, err := newTenantManager(s, cfg.DataDir, seedStore, vault)
	if err != nil {
		panic(fmt.Sprintf("initialize per-user SQLite tenant manager: %v", err))
	}
	s.tenants = tm

	s.updater = updater.NewManager(updater.Config{
		Repo:             cfg.GitHubRepo,
		APIBaseURL:       cfg.GitHubAPIBaseURL,
		CurrentVersion:   cfg.AppVersion,
		GOOS:             cfg.UpdaterGOOS,
		GOARCH:           cfg.UpdaterGOARCH,
		ExecutablePath:   cfg.UpdaterExecutablePath,
		VerifyBinaryExec: !cfg.UpdaterSkipExecVerify,
		CanApplyNow:      s.isIdleForSelfUpdate,
		OnChecked: func(checkedAt time.Time, latestVersion string) {
			if adminSt := s.tenants.AdminStore(); adminSt != nil {
				_ = adminSt.RecordUpdateCheck(context.Background(), checkedAt, latestVersion)
			}
		},
		OnApplied: func(newVersion, exePath string) {
			if adminSt := s.tenants.AdminStore(); adminSt != nil {
				_ = adminSt.LogActivity(context.Background(), "APP_UPDATED", fmt.Sprintf("Installed Tessera update %s from GitHub Releases", newVersion), "")
			}
			if cfg.OnSelfUpdateReady != nil {
				cfg.OnSelfUpdateReady(newVersion, exePath)
			}
		},
	})
	if adminSt := s.tenants.AdminStore(); adminSt != nil {
		if savedCfg, err := adminSt.GetSystemSettings(context.Background()); err == nil {
			s.updater.SeedPersistedState(savedCfg.LastUpdateCheckAt, savedCfg.LatestSeenVersion)
		}
	}

	s.registerRoutes()

	if !cfg.DisableBackgroundLoops {
		s.tenants.StartExistingBackgroundLoops()
		s.bgWg.Add(1)
		go s.runAutoUpdateLoop(bgCtx)
	}
	return s
}

// Close stops background auto-sync and auto-update schedulers and closes all per-user SQLite databases cleanly.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		if s.bgCancel != nil {
			s.bgCancel()
		}
		if s.tenants != nil {
			s.tenants.Close()
		}
		s.bgWg.Wait()
	})
}

// DownloadVerifiedAPKUpdate downloads and SHA-256-verifies tessera-android.apk from GitHub Releases into destPath.
func (s *Server) DownloadVerifiedAPKUpdate(ctx context.Context, destPath string) (string, error) {
	return s.updater.DownloadVerifiedAPK(ctx, destPath)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.cfg.TailscaleOnly && !netinfo.IsLocalOrTailscale(r.RemoteAddr) {
		writeErr(w, http.StatusForbidden, "TAILSCALE_REQUIRED", "Access restricted to Tailscale mesh and localhost.")
		return
	}

	// Default security & crawler-hygiene headers (self-hosted instances must never be indexed)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow, noarchive")
	if !strings.HasSuffix(r.URL.Path, "/preview") {
		w.Header().Set(
			"Content-Security-Policy",
			"default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; font-src 'self' https://fonts.gstatic.com; img-src 'self' data: blob: https://*.googleusercontent.com; media-src 'self' blob:; connect-src 'self'; frame-src 'self'; object-src 'none'; base-uri 'self'",
		)
	}

	s.mux.ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	// Public / bootstrap endpoints
	s.mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{
			"status":  "ok",
			"version": s.updater.Status().CurrentVersion,
		})
	})
	s.mux.HandleFunc("GET /api/bootstrap", s.handleBootstrap)
	s.mux.HandleFunc("POST /api/auth/google/start", s.handleGoogleLoginStart)
	s.mux.HandleFunc("POST /api/auth/google/manual-exchange", s.handleGoogleLoginManualExchange)
	s.mux.HandleFunc("POST /api/auth/setup", s.handleAuthSetup)
	s.mux.HandleFunc("POST /api/auth/register", s.handleAuthRegister)
	s.mux.HandleFunc("POST /api/auth/login", s.handleAuthLogin)
	s.mux.HandleFunc("POST /api/auth/logout", s.requireAuth(s.handleAuthLogout))

	// Google OAuth callback (GET browser redirect; validated by user-scoped 256-bit CSPRNG state + PKCE + session match)
	s.mux.HandleFunc("GET /api/oauth/google/callback", s.handleGoogleCallback)

	// Protected API endpoints (strictly isolated to the authenticated user's SQLite workspace)
	s.mux.HandleFunc("GET /api/oauth/config", s.requireAuth(s.handleGetOAuthConfig))
	s.mux.HandleFunc("POST /api/oauth/config", s.requireAuth(s.handleSaveOAuthConfig))
	s.mux.HandleFunc("DELETE /api/oauth/config", s.requireAuth(s.handleResetOAuthConfig))
	s.mux.HandleFunc("POST /api/oauth/google/start", s.requireAuth(s.handleGoogleStart))
	s.mux.HandleFunc("POST /api/oauth/google/manual-exchange", s.requireAuth(s.handleGoogleManualExchange))

	s.mux.HandleFunc("GET /api/accounts", s.requireAuth(s.handleListAccounts))
	s.mux.HandleFunc("PATCH /api/accounts/{id}", s.requireAuth(s.handleUpdateAccount))
	s.mux.HandleFunc("POST /api/accounts/{id}/sync", s.requireAuth(s.handleSyncAccount))
	s.mux.HandleFunc("POST /api/accounts/sync-all", s.requireAuth(s.handleSyncAllAccounts))
	s.mux.HandleFunc("DELETE /api/accounts/{id}", s.requireAuth(s.handleDisconnectAccount))
	s.mux.HandleFunc("PUT /api/routing", s.requireAuth(s.handleSaveRoutingPolicy))

	s.mux.HandleFunc("GET /api/folders", s.requireAuth(s.handleListFolders))
	s.mux.HandleFunc("POST /api/folders", s.requireAuth(s.handleCreateFolder))
	s.mux.HandleFunc("PATCH /api/folders/{id}", s.requireAuth(s.handleUpdateFolder))
	s.mux.HandleFunc("DELETE /api/folders/{id}", s.requireAuth(s.handleDeleteFolder))

	s.mux.HandleFunc("GET /api/tree", s.requireAuth(s.handleListTree))
	s.mux.HandleFunc("GET /api/search", s.requireAuth(s.handleSearch))
	s.mux.HandleFunc("GET /api/files", s.requireAuth(s.handleListFiles))
	s.mux.HandleFunc("GET /api/files/{id}", s.requireAuth(s.handleGetFile))
	s.mux.HandleFunc("POST /api/files/upload", s.requireAuth(s.handleStreamUpload))
	s.mux.HandleFunc("GET /api/files/{id}/preview", s.requireAuth(s.handlePreviewFile))
	s.mux.HandleFunc("GET /api/files/{id}/download", s.requireAuth(s.handleDownloadFile))
	s.mux.HandleFunc("PATCH /api/files/{id}", s.requireAuth(s.handleUpdateFile))
	s.mux.HandleFunc("POST /api/files/{id}/trash", s.requireAuth(s.handleTrashFile))
	s.mux.HandleFunc("POST /api/files/{id}/restore", s.requireAuth(s.handleRestoreFile))
	s.mux.HandleFunc("DELETE /api/files/{id}", s.requireAuth(s.handleDeleteFilePermanent))

	s.mux.HandleFunc("GET /api/activity", s.requireAuth(s.handleListActivity))
	s.mux.HandleFunc("GET /api/system/backup", s.requireAuth(s.handleSystemBackup))
	s.mux.HandleFunc("GET /api/system/settings", s.requireAuth(s.handleGetSystemSettings))
	s.mux.HandleFunc("PUT /api/system/settings", s.requireAuth(s.handleSaveSystemSettings))
	s.mux.HandleFunc("POST /api/system/update/check", s.requireAuth(s.handleCheckForUpdates))
	s.mux.HandleFunc("POST /api/system/update/apply", s.requireAuth(s.handleApplyUpdate))

	// Block crawlers on self-hosted instances
	s.mux.HandleFunc("GET /robots.txt", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("User-agent: *\nDisallow: /\n"))
	})

	// Embedded Svelte frontend SPA fallback
	s.mux.HandleFunc("/", s.handleSPA)
}

func parseUserScopedToken(raw string) (userID, token string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	uid, tok, hasDot := strings.Cut(trimmed, ".")
	if !hasDot || !isValidUserID(uid) || strings.TrimSpace(tok) == "" {
		return "", "", false
	}
	return uid, tok, true
}

func (s *Server) currentSession(r *http.Request) (*userWorkspace, *store.Session, error) {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return nil, nil, store.ErrNotFound
	}
	rawCookie := strings.TrimSpace(cookie.Value)

	if uid, rawTok, ok := parseUserScopedToken(rawCookie); ok {
		ws, err := s.tenants.GetWorkspace(uid)
		if err != nil {
			return nil, nil, store.ErrNotFound
		}
		sess, err := ws.store.GetValidSessionByTokenHash(r.Context(), crypto.HashToken(rawTok), time.Now().UTC())
		if err != nil {
			return nil, nil, err
		}
		return ws, sess, nil
	}

	// Backward compatibility for an in-flight browser session created prior to upgrading a single-user tessera.db
	if ws, err := s.tenants.GetWorkspace("u_legacy_owner"); err == nil {
		if sess, sErr := ws.store.GetValidSessionByTokenHash(r.Context(), crypto.HashToken(rawCookie), time.Now().UTC()); sErr == nil {
			return ws, sess, nil
		}
	}
	return nil, nil, store.ErrNotFound
}

func (s *Server) workspaceFromCtx(ctx context.Context) *userWorkspace {
	ws, _ := ctx.Value(workspaceCtxKey).(*userWorkspace)
	return ws
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ws, sess, err := s.currentSession(r)
		if err != nil || ws == nil {
			writeErr(w, http.StatusUnauthorized, "AUTH_REQUIRED", "Authentication required.")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			provided := r.Header.Get("X-Tessera-CSRF")
			if len(provided) == 0 || subtle.ConstantTimeCompare([]byte(provided), []byte(sess.CSRFToken)) != 1 {
				writeErr(w, http.StatusForbidden, "CSRF_INVALID", "Missing or invalid CSRF token.")
				return
			}
		}
		ctx := context.WithValue(r.Context(), sessionCtxKey, sess)
		ctx = context.WithValue(ctx, workspaceCtxKey, ws)
		next(w, r.WithContext(ctx))
	}
}

// getValidAccessToken decrypts an account's Google access token inside this user's isolated vault,
// transparently refreshing it if near expiry without blocking any other user's requests.
func (ws *userWorkspace) getValidAccessToken(ctx context.Context, accountID string) (string, *store.DriveAccount, error) {
	acc, err := ws.store.GetDriveAccount(ctx, accountID)
	if err != nil {
		return "", nil, err
	}
	if time.Now().UTC().Add(90 * time.Second).Before(acc.TokenExpiry) {
		tok, err := ws.vault.Open(acc.AccessTokenEnc)
		if err != nil {
			return "", nil, fmt.Errorf("decrypt access token: %w", err)
		}
		return tok, acc, nil
	}

	ws.tokenMu.Lock()
	defer ws.tokenMu.Unlock()

	// Re-check under per-user lock in case another goroutine for this user refreshed it
	acc, err = ws.store.GetDriveAccount(ctx, accountID)
	if err != nil {
		return "", nil, err
	}
	if time.Now().UTC().Add(90 * time.Second).Before(acc.TokenExpiry) {
		tok, err := ws.vault.Open(acc.AccessTokenEnc)
		return tok, acc, err
	}

	resolved, err := ws.resolveOAuthCredentials(ctx, nil)
	if err != nil {
		return "", nil, err
	}
	clientID := resolved.ClientID
	clientSecret := resolved.ClientSecret
	refreshTok, err := ws.vault.Open(acc.RefreshTokenEnc)
	if err != nil {
		return "", nil, fmt.Errorf("decrypt refresh token: %w", err)
	}

	refreshed, err := ws.srv.drive.RefreshAccessToken(ctx, clientID, clientSecret, refreshTok)
	if err != nil {
		_ = ws.store.UpdateDriveAccountError(ctx, acc.ID, err.Error())
		return "", nil, err
	}
	accessEnc, err := ws.vault.Seal(refreshed.AccessToken)
	if err != nil {
		return "", nil, err
	}
	newExpiry := time.Now().UTC().Add(time.Duration(refreshed.ExpiresIn) * time.Second)
	if err := ws.store.UpdateDriveAccountTokens(ctx, acc.ID, accessEnc, newExpiry); err != nil {
		return "", nil, err
	}
	acc.AccessTokenEnc = accessEnc
	acc.TokenExpiry = newExpiry
	return refreshed.AccessToken, acc, nil
}

func (s *Server) handleSPA(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "API endpoint not found.")
		return
	}
	if s.cfg.StaticFS == nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("Tessera API running (frontend assets not embedded)"))
		return
	}

	clean := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if clean == "" || clean == "." {
		clean = "index.html"
	}

	if info, err := fs.Stat(s.cfg.StaticFS, clean); err == nil && !info.IsDir() {
		if strings.HasPrefix(clean, "assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		http.ServeFileFS(w, r, s.cfg.StaticFS, clean)
		return
	}

	// SPA client-side route fallback (serve index.html directly without ServeFile's /index.html redirect)
	indexBytes, err := fs.ReadFile(s.cfg.StaticFS, "index.html")
	if err != nil {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "Frontend index.html missing.")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(indexBytes)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeErr(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{
		"code":    code,
		"message": message,
	})
}

func decodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func clientIP(remoteAddr string) string {
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return h
	}
	return remoteAddr
}

type ipRateLimiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	hits   map[string][]time.Time
}

func newIPRateLimiter(max int, window time.Duration) *ipRateLimiter {
	return &ipRateLimiter{
		max:    max,
		window: window,
		hits:   make(map[string][]time.Time),
	}
}

func (l *ipRateLimiter) Allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	cutoff := now.Add(-l.window)
	recent := l.hits[ip][:0]
	for _, t := range l.hits[ip] {
		if t.After(cutoff) {
			recent = append(recent, t)
		}
	}
	if len(recent) >= l.max {
		l.hits[ip] = recent
		return false
	}
	l.hits[ip] = append(recent, now)
	return true
}
