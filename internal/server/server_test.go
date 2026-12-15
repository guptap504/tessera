package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"tessera/internal/crypto"
	"tessera/internal/gdrive"
	"tessera/internal/netinfo"
	"tessera/internal/server"
	"tessera/internal/store"
)

	type mockGoogleDrive struct {
	mu        sync.Mutex
	nextAcc   int
	syncDelay time.Duration
	quotas    map[string]struct{ limit, usage int64 }
	blobs   map[string]struct {
		name string
		mime string
		data []byte
	}
	revoked []string
}

func newMockGoogleServer(t *testing.T) (*httptest.Server, *mockGoogleDrive) {
	t.Helper()
	mg := &mockGoogleDrive{
		quotas: map[string]struct{ limit, usage int64 }{
			"tok_acc_1": {limit: 15_000_000_000, usage: 13_000_000_000}, // 2 GB free
			"tok_acc_2": {limit: 15_000_000_000, usage: 3_000_000_000},  // 12 GB free
		},
		blobs: make(map[string]struct {
			name string
			mime string
			data []byte
		}),
	}

	var srv *httptest.Server
	mux := http.NewServeMux()

	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mg.mu.Lock()
		mg.nextAcc++
		idx := mg.nextAcc
		mg.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  fmt.Sprintf("tok_acc_%d", idx),
			"refresh_token": fmt.Sprintf("ref_acc_%d", idx),
			"expires_in":    3600,
			"token_type":    "Bearer",
		})
	})

	mux.HandleFunc("POST /revoke", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mg.mu.Lock()
		mg.revoked = append(mg.revoked, r.FormValue("token"))
		mg.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		idx := strings.TrimPrefix(tok, "tok_acc_")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":             "gid_" + idx,
			"email":          fmt.Sprintf("drive%s@example.com", idx),
			"verified_email": true,
			"name":           "Vault " + idx,
		})
	})

	mux.HandleFunc("GET /drive/v3/about", func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mg.mu.Lock()
		q := mg.quotas[tok]
		mg.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"storageQuota": map[string]string{
				"limit":             fmt.Sprintf("%d", q.limit),
				"usage":             fmt.Sprintf("%d", q.usage),
				"usageInDriveTrash": "0",
			},
		})
	})

	mux.HandleFunc("GET /drive/v3/files/root", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "mydrive_root"})
	})

	mux.HandleFunc("GET /drive/v3/files", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		// EnsureFolder lookup for "Tessera"
		if strings.Contains(q, "name = 'Tessera'") {
			_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})
			return
		}
		// Full metadata-only tree crawl ("'me' in owners and trashed = false")
		if strings.Contains(q, "'me' in owners") {
			mg.mu.Lock()
			delay := mg.syncDelay
			mg.mu.Unlock()
			if delay > 0 {
				time.Sleep(delay)
			}
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if tok == "tok_acc_1" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{
						{
							"id":       "existing_folder_a1",
							"name":     "Tax Archives",
							"mimeType": "application/vnd.google-apps.folder",
							"parents":  []string{"mydrive_root"},
						},
						{
							"id":          "existing_pdf_a1",
							"name":        "2025-return.pdf",
							"mimeType":    "application/pdf",
							"size":        "412000",
							"parents":     []string{"existing_folder_a1"},
							"webViewLink": "https://drive.google.com/file/d/existing_pdf_a1/view",
						},
					},
				})
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})
	})

	mux.HandleFunc("POST /drive/v3/files", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "folder_root_123"})
	})

	mux.HandleFunc("POST /upload/drive/v3/files", func(w http.ResponseWriter, r *http.Request) {
		var meta struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&meta)
		mime := r.Header.Get("X-Upload-Content-Type")
		mg.mu.Lock()
		fileID := fmt.Sprintf("gfile_%d", len(mg.blobs)+1)
		mg.blobs[fileID] = struct {
			name string
			mime string
			data []byte
		}{name: meta.Name, mime: mime}
		mg.mu.Unlock()

		w.Header().Set("Location", srv.URL+"/upload-session/"+fileID)
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("PUT /upload-session/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		data, _ := io.ReadAll(r.Body)
		mg.mu.Lock()
		entry := mg.blobs[id]
		entry.data = data
		mg.blobs[id] = entry
		mg.mu.Unlock()

		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          id,
			"name":        entry.name,
			"mimeType":    entry.mime,
			"size":        fmt.Sprintf("%d", len(data)),
			"md5Checksum": "deadbeef",
			"webViewLink": "https://drive.google.com/file/d/" + id + "/view",
		})
	})

	mux.HandleFunc("GET /drive/v3/files/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		mg.mu.Lock()
		entry, ok := mg.blobs[id]
		mg.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", entry.mime)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(entry.data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(entry.data)
	})

	srv = httptest.NewServer(mux)
	return srv, mg
}

func TestEndToEndFederationAndSecurity(t *testing.T) {
	// 1. Verify Tailscale CGNAT/loopback network guard classification
	if !netinfo.IsLocalOrTailscale("100.92.41.8:54321") {
		t.Fatal("expected Tailscale 100.64.0.0/10 IP to be permitted")
	}
	if !netinfo.IsLocalOrTailscale("127.0.0.1:54321") {
		t.Fatal("expected loopback IP to be permitted")
	}
	if netinfo.IsLocalOrTailscale("203.0.113.45:54321") {
		t.Fatal("expected public WAN IP to be rejected in tailscale-only mode")
	}

	tmpDir := t.TempDir()
	vault, err := crypto.LoadOrCreateVault(filepath.Join(tmpDir, "master.key"), "")
	if err != nil {
		t.Fatalf("init vault: %v", err)
	}
	st, err := store.Open(filepath.Join(tmpDir, "tessera.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	mockGoogle, mg := newMockGoogleServer(t)
	defer mockGoogle.Close()

	gd := gdrive.NewClient()
	gd.AuthBaseURL = mockGoogle.URL + "/auth"
	gd.TokenURL = mockGoogle.URL + "/token"
	gd.RevokeURL = mockGoogle.URL + "/revoke"
	gd.UserInfoURL = mockGoogle.URL + "/userinfo"
	gd.DriveAPIBaseURL = mockGoogle.URL + "/drive/v3"
	gd.DriveUploadBaseURL = mockGoogle.URL + "/upload/drive/v3"

	staticFS := fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html><title>Tessera</title>")},
	}

	appSrv := httptest.NewServer(server.New(st, vault, gd, server.Config{
		ListenAddr:               "127.0.0.1:8480",
		StaticFS:                 staticFS,
		BuiltinOAuthClientID:     "builtin-cid",
		BuiltinOAuthClientSecret: "builtin-csec",
	}))
	defer appSrv.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 2. Initialize single owner vault
	setupBody := `{"username":"prashant","password":"correct-horse-battery"}`
	resp, err := client.Post(appSrv.URL+"/api/auth/setup", "application/json", strings.NewReader(setupBody))
	if err != nil {
		t.Fatalf("setup request: %v", err)
	}
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 on setup, got %d", resp.StatusCode)
	}
	var setupRes struct {
		CSRFToken string `json:"csrfToken"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&setupRes)
	resp.Body.Close()
	if setupRes.CSRFToken == "" {
		t.Fatal("expected CSRF token from setup")
	}

	// Second setup attempt must be permanently locked (403)
	resp2, _ := client.Post(appSrv.URL+"/api/auth/setup", "application/json", strings.NewReader(setupBody))
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on duplicate setup, got %d", resp2.StatusCode)
	}

	// 3. State-changing request without CSRF header must fail (403)
	noCSRFResp, _ := client.Post(appSrv.URL+"/api/folders", "application/json", strings.NewReader(`{"name":"Docs"}`))
	noCSRFResp.Body.Close()
	if noCSRFResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 without CSRF token, got %d", noCSRFResp.StatusCode)
	}

	doJSON := func(method, path, body string) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req, _ := http.NewRequest(method, appSrv.URL+path, rdr)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("X-Tessera-CSRF", setupRes.CSRFToken)
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res, b
	}

	// 4. Verify zero-config built-in OAuth works BEFORE any custom /api/oauth/config is saved
	rBuilt, bBuilt := doJSON(http.MethodPost, "/api/oauth/google/start", `{}`)
	if rBuilt.StatusCode != http.StatusOK {
		t.Fatalf("expected built-in oauth start to succeed without manual setup, got %d: %s", rBuilt.StatusCode, string(bBuilt))
	}
	var builtStart struct {
		AuthURL string `json:"authUrl"`
	}
	_ = json.Unmarshal(bBuilt, &builtStart)
	if !strings.Contains(builtStart.AuthURL, "client_id=builtin-cid") {
		t.Fatalf("expected built-in client_id in authUrl, got %s", builtStart.AuthURL)
	}

	// Optional custom override (using default drive_metadata scope) + link two Google Drive accounts
	res, body := doJSON(http.MethodPost, "/api/oauth/config", `{"clientId":"cid-123","clientSecret":"csec-456","redirectUri":"http://localhost:8480/api/oauth/google/callback","scopeMode":"drive_metadata"}`)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("save oauth config failed (%d): %s", res.StatusCode, string(body))
	}

	connectAccount := func() {
		t.Helper()
		r, b := doJSON(http.MethodPost, "/api/oauth/google/start", `{}`)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("oauth start failed: %s", string(b))
		}
		var startPayload struct {
			AuthURL string `json:"authUrl"`
		}
		_ = json.Unmarshal(b, &startPayload)
		u, _ := url.Parse(startPayload.AuthURL)
		state := u.Query().Get("state")

		cbURL := fmt.Sprintf("http://localhost:8480/api/oauth/google/callback?code=mockcode&state=%s", url.QueryEscape(state))
		r2, b2 := doJSON(http.MethodPost, "/api/oauth/google/manual-exchange", fmt.Sprintf(`{"callbackUrl":%q}`, cbURL))
		if r2.StatusCode != http.StatusOK {
			t.Fatalf("manual oauth exchange failed (%d): %s", r2.StatusCode, string(b2))
		}
	}

	connectAccount() // drive1@example.com (2 GB free)
	connectAccount() // drive2@example.com (12 GB free)

	// Wait for background Drive syncs triggered by OAuth connect to complete
	waitDeadline := time.Now().Add(5 * time.Second)
	var accList struct {
		Accounts []struct {
			ID      string `json:"id"`
			Email   string `json:"email"`
			Syncing bool   `json:"syncing"`
		} `json:"accounts"`
		Pool struct {
			AnySyncing bool `json:"anySyncing"`
		} `json:"pool"`
	}
	for {
		_, accBytes := doJSON(http.MethodGet, "/api/accounts", "")
		accList.Accounts = nil
		_ = json.Unmarshal(accBytes, &accList)
		if len(accList.Accounts) == 2 && !accList.Pool.AnySyncing {
			break
		}
		if time.Now().After(waitDeadline) {
			t.Fatalf("timed out waiting for background account syncs to finish: %+v", accList)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(accList.Accounts) != 2 {
		t.Fatalf("expected 2 connected Google Drives, got %d", len(accList.Accounts))
	}

	// Verify existing folders & metadata-only files from drive1@example.com were automatically indexed on connect
	_, rootFilesBytes := doJSON(http.MethodGet, "/api/files", "")
	var rootView struct {
		Folders []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"folders"`
	}
	_ = json.Unmarshal(rootFilesBytes, &rootView)
	if len(rootView.Folders) != 1 || rootView.Folders[0].Name != "Tax Archives" {
		t.Fatalf("expected existing Drive folder 'Tax Archives' at root, got %+v", rootView.Folders)
	}

	_, subFilesBytes := doJSON(http.MethodGet, "/api/files?folderId="+rootView.Folders[0].ID, "")
	var subView struct {
		Files []struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			Origin       string `json:"origin"`
			AccountEmail string `json:"accountEmail"`
		} `json:"files"`
	}
	_ = json.Unmarshal(subFilesBytes, &subView)
	if len(subView.Files) != 1 || subView.Files[0].Name != "2025-return.pdf" || subView.Files[0].Origin != "existing" {
		t.Fatalf("expected existing file '2025-return.pdf' with origin=existing, got %+v", subView.Files)
	}

	// Verify deep-link SPA URLs return 200 OK index.html directly + GET /api/files/{id} metadata endpoint
	for _, deepPath := range []string{"/files", "/folders/" + rootView.Folders[0].ID, "/trash", "/activity"} {
		spaRes, err := client.Get(appSrv.URL + deepPath)
		if err != nil {
			t.Fatalf("GET %s failed: %v", deepPath, err)
		}
		spaBody, _ := io.ReadAll(spaRes.Body)
		spaRes.Body.Close()
		if spaRes.StatusCode != http.StatusOK || !strings.Contains(string(spaBody), "<title>Tessera</title>") {
			t.Fatalf("expected 200 SPA HTML on %s, got %d: %s", deepPath, spaRes.StatusCode, string(spaBody))
		}
	}
	singleFileRes, _ := doJSON(http.MethodGet, "/api/files/"+subView.Files[0].ID, "")
	if singleFileRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on GET /api/files/{id}, got %d", singleFileRes.StatusCode)
	}

	// Verify metadata-only existing files refuse local content download
	existingDlRes, _ := doJSON(http.MethodGet, "/api/files/"+subView.Files[0].ID+"/download", "")
	if existingDlRes.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on downloading metadata-only existing file, got %d", existingDlRes.StatusCode)
	}

	uploadMultipart := func(fileName, mimeType, content, targetAccID string) map[string]any {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, fileName))
		h.Set("Content-Type", mimeType)
		pw, _ := mw.CreatePart(h)
		_, _ = pw.Write([]byte(content))
		_ = mw.Close()

		q := fmt.Sprintf("?size=%d", len(content))
		if targetAccID != "" {
			q += "&targetAccountId=" + url.QueryEscape(targetAccID)
		}
		req, _ := http.NewRequest(http.MethodPost, appSrv.URL+"/api/files/upload"+q, &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("X-Tessera-CSRF", setupRes.CSRFToken)

		upRes, err := client.Do(req)
		if err != nil {
			t.Fatalf("upload failed: %v", err)
		}
		upBytes, _ := io.ReadAll(upRes.Body)
		upRes.Body.Close()
		if upRes.StatusCode != http.StatusCreated {
			t.Fatalf("expected 201 upload, got %d: %s", upRes.StatusCode, string(upBytes))
		}
		var out struct {
			File map[string]any `json:"file"`
		}
		_ = json.Unmarshal(upBytes, &out)
		return out.File
	}

	// 5. Auto smart routing ("most_available") must route to drive2@example.com (12 GB free > 2 GB free)
	txtFile := uploadMultipart("notes.txt", "text/plain", "hello unified drive mosaic", "")
	if txtFile["accountEmail"] != "drive2@example.com" {
		t.Fatalf("expected smart router to choose drive2@example.com, got %v", txtFile["accountEmail"])
	}

	// 6. Explicit target account override + Stored XSS defense on SVG preview
	svgFile := uploadMultipart("xss.svg", "image/svg+xml", `<svg onload="alert(1)"></svg>`, accList.Accounts[0].ID)
	if svgFile["accountEmail"] != "drive1@example.com" {
		t.Fatalf("expected pinned upload to land on drive1@example.com, got %v", svgFile["accountEmail"])
	}

	svgPreviewRes, _ := doJSON(http.MethodGet, fmt.Sprintf("/api/files/%s/preview", svgFile["id"]), "")
	if !strings.HasPrefix(svgPreviewRes.Header.Get("Content-Disposition"), "attachment;") {
		t.Fatalf("expected SVG preview to force attachment disposition, got %q", svgPreviewRes.Header.Get("Content-Disposition"))
	}
	if !strings.Contains(svgPreviewRes.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("expected sandboxed CSP on preview, got %q", svgPreviewRes.Header.Get("Content-Security-Policy"))
	}

	// Safe text/plain preview is permitted inline with sandboxed CSP
	txtPreviewRes, txtBody := doJSON(http.MethodGet, fmt.Sprintf("/api/files/%s/preview", txtFile["id"]), "")
	if !strings.HasPrefix(txtPreviewRes.Header.Get("Content-Disposition"), "inline;") {
		t.Fatalf("expected text/plain preview inline, got %q", txtPreviewRes.Header.Get("Content-Disposition"))
	}
	if string(txtBody) != "hello unified drive mosaic" {
		t.Fatalf("unexpected streamed text preview body: %q", string(txtBody))
	}

	// 7. Verify atomic SQLite backup endpoint
	backupRes, backupBytes := doJSON(http.MethodGet, "/api/system/backup", "")
	if backupRes.StatusCode != http.StatusOK || !bytes.HasPrefix(backupBytes, []byte("SQLite format 3\x00")) {
		t.Fatalf("expected valid SQLite 3 backup file, status=%d len=%d", backupRes.StatusCode, len(backupBytes))
	}

	// 8. Disconnect account #1 -> verify Google OAuth token revocation was invoked
	delRes, _ := doJSON(http.MethodDelete, "/api/accounts/"+accList.Accounts[0].ID, "")
	if delRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on disconnect, got %d", delRes.StatusCode)
	}
	mg.mu.Lock()
	revokedCount := len(mg.revoked)
	mg.mu.Unlock()
	if revokedCount != 1 {
		t.Fatalf("expected Google token revoke to be called once, got %d", revokedCount)
	}
}

func TestNonBlockingOAuthCallbackAndFzfEndpoints(t *testing.T) {
	tmpDir := t.TempDir()
	vault, err := crypto.LoadOrCreateVault(filepath.Join(tmpDir, "master.key"), "")
	if err != nil {
		t.Fatalf("init vault: %v", err)
	}
	st, err := store.Open(filepath.Join(tmpDir, "tessera.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	mockGoogle, mg := newMockGoogleServer(t)
	defer mockGoogle.Close()
	// Simulate a slow 450ms Google Drive metadata crawl
	mg.syncDelay = 450 * time.Millisecond

	gd := gdrive.NewClient()
	gd.AuthBaseURL = mockGoogle.URL + "/auth"
	gd.TokenURL = mockGoogle.URL + "/token"
	gd.RevokeURL = mockGoogle.URL + "/revoke"
	gd.UserInfoURL = mockGoogle.URL + "/userinfo"
	gd.DriveAPIBaseURL = mockGoogle.URL + "/drive/v3"
	gd.DriveUploadBaseURL = mockGoogle.URL + "/upload/drive/v3"

	appSrv := httptest.NewServer(server.New(st, vault, gd, server.Config{
		ListenAddr:               "127.0.0.1:8480",
		BuiltinOAuthClientID:     "builtin-cid",
		BuiltinOAuthClientSecret: "builtin-csec",
	}))
	defer appSrv.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	resp, err := client.Post(appSrv.URL+"/api/auth/setup", "application/json", strings.NewReader(`{"username":"dad","password":"family-vault-password"}`))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("setup failed: %v", err)
	}
	var setupRes struct {
		CSRFToken string `json:"csrfToken"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&setupRes)
	resp.Body.Close()

	doReq := func(method, path string) (*http.Response, []byte) {
		req, _ := http.NewRequest(method, appSrv.URL+path, nil)
		req.Header.Set("X-Tessera-CSRF", setupRes.CSRFToken)
		r, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		return r, b
	}

	_, startBytes := doReq(http.MethodPost, "/api/oauth/google/start")
	var startPayload struct {
		AuthURL string `json:"authUrl"`
	}
	_ = json.Unmarshal(startBytes, &startPayload)
	u, _ := url.Parse(startPayload.AuthURL)
	state := u.Query().Get("state")

	// Browser hits GET /api/oauth/google/callback — MUST redirect immediately without waiting 450ms for Drive sync!
	cbStart := time.Now()
	cbRes, _ := doReq(http.MethodGet, "/api/oauth/google/callback?code=fastcode&state="+url.QueryEscape(state))
	cbElapsed := time.Since(cbStart)

	if cbRes.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 Found redirect on OAuth callback, got %d", cbRes.StatusCode)
	}
	if !strings.Contains(cbRes.Header.Get("Location"), "oauth=connected") {
		t.Fatalf("expected oauth=connected redirect location, got %q", cbRes.Header.Get("Location"))
	}
	if cbElapsed >= 300*time.Millisecond {
		t.Fatalf("OAuth callback blocked on Drive sync (%v >= 300ms); expected immediate redirect!", cbElapsed)
	}

	// Immediately query /api/accounts and verify live syncing=true status is exposed
	_, liveAccBytes := doReq(http.MethodGet, "/api/accounts")
	var liveAcc struct {
		Accounts []struct {
			Email     string `json:"email"`
			Syncing   bool   `json:"syncing"`
			SyncStage string `json:"syncStage"`
		} `json:"accounts"`
		Pool struct {
			AnySyncing   bool `json:"anySyncing"`
			SyncingCount int  `json:"syncingCount"`
		} `json:"pool"`
	}
	_ = json.Unmarshal(liveAccBytes, &liveAcc)
	if len(liveAcc.Accounts) != 1 || !liveAcc.Accounts[0].Syncing || !liveAcc.Pool.AnySyncing {
		t.Fatalf("expected account to report syncing=true while background sync runs, got %+v", liveAcc)
	}

	// Wait for background sync to finish
	deadline := time.Now().Add(4 * time.Second)
	for {
		_, b := doReq(http.MethodGet, "/api/accounts")
		_ = json.Unmarshal(b, &liveAcc)
		if !liveAcc.Pool.AnySyncing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for slow background Drive sync to complete")
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Verify /api/search fzf fuzzy subsequence query ("25ret" -> "2025-return.pdf") + highlight positions
	sRes, sBytes := doReq(http.MethodGet, "/api/search?q=25ret")
	if sRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /api/search, got %d: %s", sRes.StatusCode, string(sBytes))
	}
	var searchOut struct {
		TotalFileMatches int `json:"totalFileMatches"`
		Files            []struct {
			FolderPath    string `json:"folderPath"`
			NamePositions []int  `json:"namePositions"`
			File          struct {
				Name string `json:"name"`
			} `json:"file"`
		} `json:"files"`
	}
	_ = json.Unmarshal(sBytes, &searchOut)
	if searchOut.TotalFileMatches != 1 || len(searchOut.Files) != 1 || searchOut.Files[0].File.Name != "2025-return.pdf" {
		t.Fatalf("expected fzf query '25ret' to match '2025-return.pdf', got %+v", searchOut)
	}
	if searchOut.Files[0].FolderPath != "Tax Archives" || len(searchOut.Files[0].NamePositions) != 5 {
		t.Fatalf("expected folderPath='Tax Archives' and 5 highlighted char positions, got %+v", searchOut.Files[0])
	}
}
