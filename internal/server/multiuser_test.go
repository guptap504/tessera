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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tessera/internal/crypto"
	"tessera/internal/gdrive"
	"tessera/internal/server"
	"tessera/internal/store"
)

// inProcessTransport routes HTTP requests directly to an http.Handler in memory
// without binding TCP loopback sockets, allowing full end-to-end HTTP tests inside strict sandboxes.
type inProcessTransport struct {
	handler    http.Handler
	remoteAddr string
}

func (tr *inProcessTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.RequestURI = req.URL.RequestURI()
	if cloned.Host == "" {
		cloned.Host = req.URL.Host
	}
	if tr.remoteAddr != "" {
		cloned.RemoteAddr = tr.remoteAddr
	} else if cloned.RemoteAddr == "" {
		cloned.RemoteAddr = "127.0.0.1:42424"
	}
	rec := httptest.NewRecorder()
	tr.handler.ServeHTTP(rec, cloned)
	res := rec.Result()
	res.Request = req
	return res, nil
}

func newInMemoryMockGoogle(t *testing.T) (*gdrive.Client, *atomic.Int64) {
	t.Helper()
	var nextAcc atomic.Int64
	var blobSeq atomic.Int64
	var mu sync.Mutex
	blobs := make(map[string]struct {
		name string
		mime string
		data []byte
	})

	const base = "http://mock-google.internal"
	mux := http.NewServeMux()

	mux.HandleFunc("POST /token", func(w http.ResponseWriter, _ *http.Request) {
		idx := nextAcc.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  fmt.Sprintf("tok_u_%d", idx),
			"refresh_token": fmt.Sprintf("ref_u_%d", idx),
			"expires_in":    3600,
			"token_type":    "Bearer",
		})
	})

	mux.HandleFunc("POST /revoke", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		idx := strings.TrimPrefix(tok, "tok_u_")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":             "gid_u_" + idx,
			"email":          fmt.Sprintf("userdrive%s@example.com", idx),
			"verified_email": true,
			"name":           "Drive " + idx,
		})
	})

	mux.HandleFunc("GET /drive/v3/about", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"storageQuota": map[string]string{
				"limit":             "15000000000",
				"usage":             "1000000000",
				"usageInDriveTrash": "0",
			},
		})
	})

	mux.HandleFunc("GET /drive/v3/files/root", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "mydrive_root"})
	})

	mux.HandleFunc("GET /drive/v3/files", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})
	})

	mux.HandleFunc("POST /drive/v3/files", func(w http.ResponseWriter, _ *http.Request) {
		id := fmt.Sprintf("dfolder_%d", blobSeq.Add(1))
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
	})

	mux.HandleFunc("POST /upload/drive/v3/files", func(w http.ResponseWriter, r *http.Request) {
		var meta struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&meta)
		mime := r.Header.Get("X-Upload-Content-Type")
		fileID := fmt.Sprintf("gblob_%d", blobSeq.Add(1))
		mu.Lock()
		blobs[fileID] = struct {
			name string
			mime string
			data []byte
		}{name: meta.Name, mime: mime}
		mu.Unlock()
		w.Header().Set("Location", base+"/upload-session/"+fileID)
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("PUT /upload-session/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		data, _ := io.ReadAll(r.Body)
		mu.Lock()
		entry := blobs[id]
		entry.data = data
		blobs[id] = entry
		mu.Unlock()

		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          id,
			"name":        entry.name,
			"mimeType":    entry.mime,
			"size":        fmt.Sprintf("%d", len(data)),
			"md5Checksum": "cafebabe",
			"webViewLink": "https://drive.google.com/file/d/" + id + "/view",
		})
	})

	mux.HandleFunc("GET /drive/v3/files/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		mu.Lock()
		entry, ok := blobs[id]
		mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", entry.mime)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(entry.data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(entry.data)
	})

	hc := &http.Client{Transport: &inProcessTransport{handler: mux}}
	gd := gdrive.NewClient()
	gd.HTTPClient = hc
	gd.UploadHTTPClient = hc
	gd.AuthBaseURL = base + "/auth"
	gd.TokenURL = base + "/token"
	gd.RevokeURL = base + "/revoke"
	gd.UserInfoURL = base + "/userinfo"
	gd.DriveAPIBaseURL = base + "/drive/v3"
	gd.DriveUploadBaseURL = base + "/upload/drive/v3"
	return gd, &nextAcc
}

type testUserClient struct {
	t      *testing.T
	base   string
	http   *http.Client
	csrf   string
	userID string
	admin  bool
}

func newTestUserClient(t *testing.T, srv http.Handler, remoteIP string) *testUserClient {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	return &testUserClient{
		t:    t,
		base: "http://tessera.local",
		http: &http.Client{
			Jar:       jar,
			Transport: &inProcessTransport{handler: srv, remoteAddr: remoteIP + ":50000"},
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (c *testUserClient) doJSON(method, path, body string) (*http.Response, []byte) {
	c.t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, c.base+path, rdr)
	if err != nil {
		c.t.Fatalf("build request %s %s: %v", method, path, err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.csrf != "" {
		req.Header.Set("X-Tessera-CSRF", c.csrf)
	}
	res, err := c.http.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s failed: %v", method, path, err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	return res, b
}

func (c *testUserClient) uploadText(fileName, content, folderID string) map[string]any {
	c.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, fileName))
	h.Set("Content-Type", "text/plain")
	pw, _ := mw.CreatePart(h)
	_, _ = pw.Write([]byte(content))
	_ = mw.Close()

	q := fmt.Sprintf("?size=%d", len(content))
	if folderID != "" {
		q += "&folderId=" + url.QueryEscape(folderID)
	}
	req, _ := http.NewRequest(http.MethodPost, c.base+"/api/files/upload"+q, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-Tessera-CSRF", c.csrf)

	res, err := c.http.Do(req)
	if err != nil {
		c.t.Fatalf("upload %s: %v", fileName, err)
	}
	raw, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		c.t.Fatalf("expected 201 upload for %s, got %d: %s", fileName, res.StatusCode, string(raw))
	}
	var out struct {
		File map[string]any `json:"file"`
	}
	_ = json.Unmarshal(raw, &out)
	return out.File
}

func TestPerUserSQLiteIsolationAndDerivedKeyProtection(t *testing.T) {
	dataDir := t.TempDir()
	rootVault, err := crypto.LoadOrCreateVault(filepath.Join(dataDir, "master.key"), "")
	if err != nil {
		t.Fatalf("init root vault: %v", err)
	}
	gd, _ := newInMemoryMockGoogle(t)

	srv := server.New(nil, rootVault, gd, server.Config{
		DataDir:                  dataDir,
		ListenAddr:               "127.0.0.1:8480",
		BuiltinOAuthClientID:     "builtin-cid",
		BuiltinOAuthClientSecret: "builtin-csec",
	})
	defer srv.Close()

	// 1. Register Alice (first user -> admin) and Bob (second user -> non-admin)
	alice := newTestUserClient(t, srv, "10.0.0.1")
	resA, bodyA := alice.doJSON(http.MethodPost, "/api/auth/register", `{"username":"alice","password":"alice-strong-pass"}`)
	if resA.StatusCode != http.StatusCreated {
		t.Fatalf("register alice expected 201, got %d: %s", resA.StatusCode, string(bodyA))
	}
	var authA struct {
		Username  string `json:"username"`
		UserID    string `json:"userId"`
		IsAdmin   bool   `json:"isAdmin"`
		CSRFToken string `json:"csrfToken"`
	}
	_ = json.Unmarshal(bodyA, &authA)
	alice.csrf = authA.CSRFToken
	alice.userID = authA.UserID
	alice.admin = authA.IsAdmin
	if !alice.admin || alice.userID == "" {
		t.Fatalf("expected first user alice to be admin with valid userId, got %+v", authA)
	}

	bob := newTestUserClient(t, srv, "10.0.0.2")
	resB, bodyB := bob.doJSON(http.MethodPost, "/api/auth/register", `{"username":"bob","password":"bob-strong-pass"}`)
	if resB.StatusCode != http.StatusCreated {
		t.Fatalf("register bob expected 201, got %d: %s", resB.StatusCode, string(bodyB))
	}
	var authB struct {
		Username  string `json:"username"`
		UserID    string `json:"userId"`
		IsAdmin   bool   `json:"isAdmin"`
		CSRFToken string `json:"csrfToken"`
	}
	_ = json.Unmarshal(bodyB, &authB)
	bob.csrf = authB.CSRFToken
	bob.userID = authB.UserID
	bob.admin = authB.IsAdmin
	if bob.admin || bob.userID == "" || bob.userID == alice.userID {
		t.Fatalf("expected second user bob to be non-admin with distinct userId, got %+v", authB)
	}

	// Case-insensitive duplicate username registration must be rejected (409)
	dupRes, _ := bob.doJSON(http.MethodPost, "/api/auth/register", `{"username":"ALICE","password":"another-password"}`)
	if dupRes.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on duplicate username, got %d", dupRes.StatusCode)
	}

	// 2. Verify physical filesystem isolation: NO shared root tessera.db, and 1 SQLite DB per user!
	if _, err := os.Stat(filepath.Join(dataDir, "tessera.db")); !os.IsNotExist(err) {
		t.Fatalf("expected no shared root tessera.db on fresh multi-user install, stat err=%v", err)
	}
	aliceDBPath := filepath.Join(dataDir, "users", alice.userID, "vault.db")
	bobDBPath := filepath.Join(dataDir, "users", bob.userID, "vault.db")
	for _, p := range []string{aliceDBPath, bobDBPath} {
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			t.Fatalf("expected isolated per-user SQLite DB at %s: %v", p, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("expected 0600 permissions on %s, got %o", p, perm)
		}
	}

	// 3. Connect separate Google Drive accounts for Alice and Bob + verify cross-user OAuth CSRF defense
	_, startAliceBytes := alice.doJSON(http.MethodPost, "/api/oauth/google/start", `{}`)
	var startAlice struct {
		AuthURL string `json:"authUrl"`
	}
	_ = json.Unmarshal(startAliceBytes, &startAlice)
	uA, _ := url.Parse(startAlice.AuthURL)
	aliceState := uA.Query().Get("state")

	// Cross-user OAuth linking CSRF attack: Bob tries to consume Alice's OAuth state on GET callback AND manual-exchange!
	csrfCbRes, _ := bob.doJSON(http.MethodGet, "/api/oauth/google/callback?code=hijack&state="+url.QueryEscape(aliceState), "")
	if !strings.Contains(csrfCbRes.Header.Get("Location"), "reason=session_mismatch") {
		t.Fatalf("expected cross-user OAuth GET callback to fail with session_mismatch, got Location=%q", csrfCbRes.Header.Get("Location"))
	}
	csrfManualRes, _ := bob.doJSON(
		http.MethodPost,
		"/api/oauth/google/manual-exchange",
		fmt.Sprintf(`{"callbackUrl":%q}`, "http://localhost:8480/api/oauth/google/callback?code=hijack&state="+url.QueryEscape(aliceState)),
	)
	if csrfManualRes.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-user manual OAuth exchange, got %d", csrfManualRes.StatusCode)
	}

	// Alice legitimately completes her own OAuth callback (her state was untouched by Bob's rejected attempt!)
	aliceCbRes, _ := alice.doJSON(http.MethodGet, "/api/oauth/google/callback?code=alicecode&state="+url.QueryEscape(aliceState), "")
	if aliceCbRes.StatusCode != http.StatusFound || !strings.Contains(aliceCbRes.Header.Get("Location"), "oauth=connected") {
		t.Fatalf("expected Alice's OAuth callback to succeed, got %d Location=%q", aliceCbRes.StatusCode, aliceCbRes.Header.Get("Location"))
	}

	// Bob connects his own Google Drive account
	_, startBobBytes := bob.doJSON(http.MethodPost, "/api/oauth/google/start", `{}`)
	var startBob struct {
		AuthURL string `json:"authUrl"`
	}
	_ = json.Unmarshal(startBobBytes, &startBob)
	uB, _ := url.Parse(startBob.AuthURL)
	bobState := uB.Query().Get("state")
	bobCbRes, _ := bob.doJSON(http.MethodGet, "/api/oauth/google/callback?code=bobcode&state="+url.QueryEscape(bobState), "")
	if bobCbRes.StatusCode != http.StatusFound || !strings.Contains(bobCbRes.Header.Get("Location"), "oauth=connected") {
		t.Fatalf("expected Bob's OAuth callback to succeed, got %d Location=%q", bobCbRes.StatusCode, bobCbRes.Header.Get("Location"))
	}

	waitForIdleSync := func(c *testUserClient) {
		deadline := time.Now().Add(4 * time.Second)
		for {
			_, raw := c.doJSON(http.MethodGet, "/api/accounts", "")
			var p struct {
				Accounts []map[string]any `json:"accounts"`
				Pool     struct {
					AnySyncing bool `json:"anySyncing"`
				} `json:"pool"`
			}
			_ = json.Unmarshal(raw, &p)
			if len(p.Accounts) == 1 && !p.Pool.AnySyncing {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for sync on user %s", c.userID)
			}
			time.Sleep(15 * time.Millisecond)
		}
	}
	waitForIdleSync(alice)
	waitForIdleSync(bob)

	// 4. Verify cryptographic sub-vault isolation: ciphertexts in Alice's SQLite DB CANNOT decrypt under root key or Bob's derived key!
	aliceDirectStore, err := store.Open(aliceDBPath)
	if err != nil {
		t.Fatalf("open alice vault.db for inspection: %v", err)
	}
	aliceAccounts, err := aliceDirectStore.ListDriveAccounts(t.Context())
	_ = aliceDirectStore.Close()
	if err != nil || len(aliceAccounts) != 1 {
		t.Fatalf("expected 1 Drive account in Alice's SQLite DB, got %d (%v)", len(aliceAccounts), err)
	}
	aliceCiphertext := aliceAccounts[0].RefreshTokenEnc

	aliceDerivedVault, _ := rootVault.DeriveUserVault(alice.userID)
	bobDerivedVault, _ := rootVault.DeriveUserVault(bob.userID)

	if plain, err := aliceDerivedVault.Open(aliceCiphertext); err != nil || plain != "ref_u_1" {
		t.Fatalf("expected Alice's derived vault to decrypt her refresh token, got plain=%q err=%v", plain, err)
	}
	if _, err := rootVault.Open(aliceCiphertext); err == nil {
		t.Fatal("SECURITY FAILURE: root master vault decrypted Alice's user-scoped ciphertext!")
	}
	if _, err := bobDerivedVault.Open(aliceCiphertext); err == nil {
		t.Fatal("SECURITY FAILURE: Bob's derived vault decrypted Alice's ciphertext!")
	}

	// 5. Verify complete folder, file, search, backup, and admin endpoint isolation
	_, fABytes := alice.doJSON(http.MethodPost, "/api/folders", `{"name":"Alice Secret Vault"}`)
	var folderA struct {
		Folder struct {
			ID string `json:"id"`
		} `json:"folder"`
	}
	_ = json.Unmarshal(fABytes, &folderA)
	fileA := alice.uploadText("alice-tax-2026.txt", "alice confidential data", folderA.Folder.ID)

	_, fBBytes := bob.doJSON(http.MethodPost, "/api/folders", `{"name":"Bob Media"}`)
	var folderB struct {
		Folder struct {
			ID string `json:"id"`
		} `json:"folder"`
	}
	_ = json.Unmarshal(fBBytes, &folderB)
	fileB := bob.uploadText("bob-notes.txt", "bob personal notes", folderB.Folder.ID)

	// Bob searches for "alice" and tries direct IDs from Alice -> must see ZERO matches and 404 Not Found
	_, bobSearchBytes := bob.doJSON(http.MethodGet, "/api/search?q=alice", "")
	var bobSearch struct {
		TotalFileMatches int `json:"totalFileMatches"`
		TotalFolderHits  int `json:"totalFolderHits"`
	}
	_ = json.Unmarshal(bobSearchBytes, &bobSearch)
	if bobSearch.TotalFileMatches != 0 || bobSearch.TotalFolderHits != 0 {
		t.Fatalf("expected 0 cross-tenant search hits for Bob querying 'alice', got %+v", bobSearch)
	}

	crossFileRes, _ := bob.doJSON(http.MethodGet, fmt.Sprintf("/api/files/%s/download", fileA["id"]), "")
	if crossFileRes.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 when Bob requests Alice's file ID, got %d", crossFileRes.StatusCode)
	}
	crossFolderRes, _ := bob.doJSON(http.MethodDelete, "/api/folders/"+folderA.Folder.ID, "")
	if crossFolderRes.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 when Bob deletes Alice's folder ID, got %d", crossFolderRes.StatusCode)
	}

	// Non-admin Bob must be blocked from triggering server binary updates (403)
	bobUpdRes, _ := bob.doJSON(http.MethodPost, "/api/system/update/apply", `{}`)
	if bobUpdRes.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 ADMIN_REQUIRED when non-admin Bob triggers binary self-update, got %d", bobUpdRes.StatusCode)
	}

	// Bob downloads his SQLite backup -> inspect backup SQLite file directly to prove ONLY Bob's data is inside!
	bkpRes, bkpBytes := bob.doJSON(http.MethodGet, "/api/system/backup", "")
	if bkpRes.StatusCode != http.StatusOK || !bytes.HasPrefix(bkpBytes, []byte("SQLite format 3\x00")) {
		t.Fatalf("expected valid SQLite backup for Bob, got status=%d", bkpRes.StatusCode)
	}
	bobBackupPath := filepath.Join(t.TempDir(), "bob-exported.sqlite")
	if err := os.WriteFile(bobBackupPath, bkpBytes, 0o600); err != nil {
		t.Fatalf("write bob backup: %v", err)
	}
	bkpStore, err := store.Open(bobBackupPath)
	if err != nil {
		t.Fatalf("open bob backup sqlite: %v", err)
	}
	bkpOwner, _ := bkpStore.GetOwner(t.Context())
	bkpFiles, _ := bkpStore.ListFiles(t.Context(), store.FileFilter{AllLevels: true, Limit: 100})
	_ = bkpStore.Close()
	if bkpOwner == nil || bkpOwner.Username != "bob" {
		t.Fatalf("expected Bob's backup SQLite owner to be 'bob', got %+v", bkpOwner)
	}
	if len(bkpFiles) != 1 || bkpFiles[0].ID != fileB["id"] {
		t.Fatalf("expected Bob's backup SQLite to contain strictly his 1 file, got %+v", bkpFiles)
	}

	// 6. Close server, delete manifest.json to verify self-healing recovery from users/*/vault.db directories!
	srv.Close()
	_ = os.Remove(filepath.Join(dataDir, "users", "manifest.json"))

	srv2 := server.New(nil, rootVault, gd, server.Config{
		DataDir:                  dataDir,
		ListenAddr:               "127.0.0.1:8480",
		BuiltinOAuthClientID:     "builtin-cid",
		BuiltinOAuthClientSecret: "builtin-csec",
	})
	defer srv2.Close()

	aliceAfter := newTestUserClient(t, srv2, "10.0.0.1")
	loginA, loginABytes := aliceAfter.doJSON(http.MethodPost, "/api/auth/login", `{"username":"alice","password":"alice-strong-pass"}`)
	if loginA.StatusCode != http.StatusOK {
		t.Fatalf("expected Alice login after self-healing restart to succeed, got %d: %s", loginA.StatusCode, string(loginABytes))
	}
	var loginAPayload struct {
		CSRFToken string `json:"csrfToken"`
	}
	_ = json.Unmarshal(loginABytes, &loginAPayload)
	aliceAfter.csrf = loginAPayload.CSRFToken
	_, treeABytes := aliceAfter.doJSON(http.MethodGet, "/api/tree", "")
	if !strings.Contains(string(treeABytes), "Alice Secret Vault") {
		t.Fatalf("expected Alice's folder tree to persist after restart, got %s", string(treeABytes))
	}
}

func TestConcurrentMultiUserWritesZeroContention(t *testing.T) {
	dataDir := t.TempDir()
	rootVault, err := crypto.LoadOrCreateVault(filepath.Join(dataDir, "master.key"), "")
	if err != nil {
		t.Fatalf("init root vault: %v", err)
	}
	gd, _ := newInMemoryMockGoogle(t)

	srv := server.New(nil, rootVault, gd, server.Config{
		DataDir:                  dataDir,
		ListenAddr:               "127.0.0.1:8480",
		BuiltinOAuthClientID:     "builtin-cid",
		BuiltinOAuthClientSecret: "builtin-csec",
		DisableBackgroundLoops:   true,
	})
	defer srv.Close()

	const numUsers = 6
	const foldersPerUser = 15
	const uploadsPerUser = 10

	var wg sync.WaitGroup
	errCh := make(chan error, numUsers)

	for u := 0; u < numUsers; u++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			uname := fmt.Sprintf("tenant_%d", idx)
			pass := fmt.Sprintf("password_for_tenant_%d", idx)
			c := newTestUserClient(t, srv, fmt.Sprintf("10.10.0.%d", idx+1))

			res, body := c.doJSON(http.MethodPost, "/api/auth/register", fmt.Sprintf(`{"username":%q,"password":%q}`, uname, pass))
			if res.StatusCode != http.StatusCreated {
				errCh <- fmt.Errorf("register %s: status=%d body=%s", uname, res.StatusCode, string(body))
				return
			}
			var reg struct {
				UserID    string `json:"userId"`
				CSRFToken string `json:"csrfToken"`
			}
			_ = json.Unmarshal(body, &reg)
			c.csrf = reg.CSRFToken
			c.userID = reg.UserID

			// Connect Drive via manual-exchange
			_, startB := c.doJSON(http.MethodPost, "/api/oauth/google/start", `{}`)
			var sp struct {
				AuthURL string `json:"authUrl"`
			}
			_ = json.Unmarshal(startB, &sp)
			parsedURL, _ := url.Parse(sp.AuthURL)
			cb := "http://localhost:8480/api/oauth/google/callback?code=c&state=" + url.QueryEscape(parsedURL.Query().Get("state"))
			mRes, mBody := c.doJSON(http.MethodPost, "/api/oauth/google/manual-exchange", fmt.Sprintf(`{"callbackUrl":%q}`, cb))
			if mRes.StatusCode != http.StatusOK {
				errCh <- fmt.Errorf("oauth %s: status=%d body=%s", uname, mRes.StatusCode, string(mBody))
				return
			}

			var lastFolderID string
			for f := 0; f < foldersPerUser; f++ {
				fRes, fBody := c.doJSON(http.MethodPost, "/api/folders", fmt.Sprintf(`{"name":"%s_folder_%d"}`, uname, f))
				if fRes.StatusCode != http.StatusCreated {
					errCh <- fmt.Errorf("create folder %s #%d: status=%d body=%s", uname, f, fRes.StatusCode, string(fBody))
					return
				}
				var fo struct {
					Folder struct {
						ID string `json:"id"`
					} `json:"folder"`
				}
				_ = json.Unmarshal(fBody, &fo)
				lastFolderID = fo.Folder.ID
			}

			for up := 0; up < uploadsPerUser; up++ {
				c.uploadText(fmt.Sprintf("%s_doc_%d.txt", uname, up), fmt.Sprintf("payload-%d-%d", idx, up), lastFolderID)
			}

			// Verify strictly this user's counts in /api/tree
			_, treeB := c.doJSON(http.MethodGet, "/api/tree", "")
			var tree struct {
				TotalFolderCount int `json:"totalFolderCount"`
				TotalActiveFiles int `json:"totalActiveFiles"`
			}
			_ = json.Unmarshal(treeB, &tree)
			if tree.TotalFolderCount != foldersPerUser || tree.TotalActiveFiles != uploadsPerUser {
				errCh <- fmt.Errorf("%s expected %d folders & %d files, got %+v", uname, foldersPerUser, uploadsPerUser, tree)
				return
			}
		}(u)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestLegacySingleDBSeamlessMigration(t *testing.T) {
	dataDir := t.TempDir()
	rootVault, err := crypto.LoadOrCreateVault(filepath.Join(dataDir, "master.key"), "")
	if err != nil {
		t.Fatalf("init root vault: %v", err)
	}

	// Simulate an existing pre-multiuser installation at <dataDir>/tessera.db encrypted with rootVault
	legacyDBPath := filepath.Join(dataDir, "tessera.db")
	legacySt, err := store.Open(legacyDBPath)
	if err != nil {
		t.Fatalf("open legacy tessera.db: %v", err)
	}
	pwHash, _ := crypto.HashPassword("legacy-owner-pass")
	_, err = legacySt.CreateOwner(t.Context(), "founder", pwHash)
	if err != nil {
		t.Fatalf("seed legacy owner: %v", err)
	}
	cidEnc, _ := rootVault.Seal("legacy-custom-cid")
	csecEnc, _ := rootVault.Seal("legacy-custom-secret")
	_ = legacySt.SaveOAuthConfig(t.Context(), store.OAuthConfig{
		ClientIDEnc:     cidEnc,
		ClientSecretEnc: csecEnc,
		RedirectURI:     "http://localhost:8480/api/oauth/google/callback",
		ScopeMode:       "drive_metadata",
	})
	_ = legacySt.Close()

	// Boot multi-user server with seedStore=nil (production startup mode)
	gd, _ := newInMemoryMockGoogle(t)
	srv := server.New(nil, rootVault, gd, server.Config{
		DataDir:                dataDir,
		ListenAddr:             "127.0.0.1:8480",
		DisableBackgroundLoops: true,
	})
	defer srv.Close()

	// 1. Legacy owner logs in seamlessly and their rootVault-encrypted OAuth config still decrypts!
	founder := newTestUserClient(t, srv, "10.20.0.1")
	lRes, lBody := founder.doJSON(http.MethodPost, "/api/auth/login", `{"username":"founder","password":"legacy-owner-pass"}`)
	if lRes.StatusCode != http.StatusOK {
		t.Fatalf("expected legacy founder login 200, got %d: %s", lRes.StatusCode, string(lBody))
	}
	var lOut struct {
		IsAdmin   bool   `json:"isAdmin"`
		CSRFToken string `json:"csrfToken"`
	}
	_ = json.Unmarshal(lBody, &lOut)
	if !lOut.IsAdmin {
		t.Fatal("expected migrated legacy owner to retain admin privileges")
	}
	founder.csrf = lOut.CSRFToken

	_, oauthBytes := founder.doJSON(http.MethodGet, "/api/oauth/config", "")
	if !strings.Contains(string(oauthBytes), `"clientId":"legacy-custom-cid"`) {
		t.Fatalf("expected legacy root-key OAuth config to decrypt cleanly, got %s", string(oauthBytes))
	}

	// 2. New user registers alongside legacy user -> gets isolated users/<id>/vault.db with derived key!
	newcomer := newTestUserClient(t, srv, "10.20.0.2")
	nRes, nBody := newcomer.doJSON(http.MethodPost, "/api/auth/register", `{"username":"newcomer","password":"newcomer-pass-123"}`)
	if nRes.StatusCode != http.StatusCreated {
		t.Fatalf("expected newcomer registration 201, got %d: %s", nRes.StatusCode, string(nBody))
	}
	var nOut struct {
		UserID string `json:"userId"`
	}
	_ = json.Unmarshal(nBody, &nOut)
	if _, err := os.Stat(filepath.Join(dataDir, "users", nOut.UserID, "vault.db")); err != nil {
		t.Fatalf("expected newcomer isolated SQLite DB on disk: %v", err)
	}
}

func TestOneClickGoogleLoginPerUserSQLiteAndSecurity(t *testing.T) {
	dataDir := t.TempDir()
	rootVault, err := crypto.LoadOrCreateVault(filepath.Join(dataDir, "master.key"), "")
	if err != nil {
		t.Fatalf("init root vault: %v", err)
	}

	// Custom mock Google OAuth + Drive server driven by deterministic authorization codes
	type mockCodeSpec struct {
		googleID     string
		email        string
		name         string
		accessToken  string
		refreshToken string
	}
	var codeMu sync.Mutex
	codes := map[string]mockCodeSpec{
		"code_alice_first": {
			googleID:     "gid_alice_101",
			email:        "alice@gmail.com",
			name:         "Alice",
			accessToken:  "at_alice_1",
			refreshToken: "rt_alice_keep_forever",
		},
		"code_alice_returning_no_rt": {
			googleID:     "gid_alice_101",
			email:        "alice@gmail.com",
			name:         "Alice",
			accessToken:  "at_alice_2",
			refreshToken: "", // simulates Google's select_account returning login without re-issuing refresh_token
		},
		"code_bob_first": {
			googleID:     "gid_bob_202",
			email:        "bob@gmail.com",
			name:         "Bob",
			accessToken:  "at_bob_1",
			refreshToken: "rt_bob_1",
		},
		"code_carol_no_rt": {
			googleID:     "gid_carol_303",
			email:        "carol@gmail.com",
			name:         "Carol",
			accessToken:  "at_carol_nort",
			refreshToken: "", // brand-new user with cached consent -> must auto-redirect with prompt=consent
		},
		"code_carol_with_consent": {
			googleID:     "gid_carol_303",
			email:        "carol@gmail.com",
			name:         "Carol",
			accessToken:  "at_carol_ok",
			refreshToken: "rt_carol_ok",
		},
		"code_shared_secondary": {
			googleID:     "gid_team_999",
			email:        "team-drive@company.com",
			name:         "Team Drive",
			accessToken:  "at_team_1",
			refreshToken: "rt_team_1",
		},
	}
	profilesByAccessToken := make(map[string]mockCodeSpec)

	const gBase = "http://mock-google-login.internal"
	gMux := http.NewServeMux()
	gMux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		c := r.FormValue("code")
		codeMu.Lock()
		spec, ok := codes[c]
		if ok {
			profilesByAccessToken[spec.accessToken] = spec
		}
		codeMu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  spec.accessToken,
			"refresh_token": spec.refreshToken,
			"expires_in":    3600,
			"token_type":    "Bearer",
		})
	})
	gMux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		codeMu.Lock()
		spec := profilesByAccessToken[tok]
		codeMu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":             spec.googleID,
			"email":          spec.email,
			"verified_email": true,
			"name":           spec.name,
		})
	})
	gMux.HandleFunc("GET /drive/v3/about", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"storageQuota": map[string]string{"limit": "15000000000", "usage": "500000000", "usageInDriveTrash": "0"},
		})
	})
	gMux.HandleFunc("GET /drive/v3/files/root", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "mydrive_root"})
	})
	gMux.HandleFunc("GET /drive/v3/files", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})
	})
	gMux.HandleFunc("POST /drive/v3/files", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "tessera_root_folder"})
	})

	hc := &http.Client{Transport: &inProcessTransport{handler: gMux}}
	gd := gdrive.NewClient()
	gd.HTTPClient = hc
	gd.UploadHTTPClient = hc
	gd.AuthBaseURL = gBase + "/auth"
	gd.TokenURL = gBase + "/token"
	gd.UserInfoURL = gBase + "/userinfo"
	gd.DriveAPIBaseURL = gBase + "/drive/v3"
	gd.DriveUploadBaseURL = gBase + "/upload/drive/v3"

	srv := server.New(nil, rootVault, gd, server.Config{
		DataDir:                  dataDir,
		ListenAddr:               "127.0.0.1:8480",
		BuiltinOAuthClientID:     "builtin-cid",
		BuiltinOAuthClientSecret: "builtin-csec",
		DisableBackgroundLoops:   true,
	})
	defer srv.Close()

	signInWithGoogle := func(c *testUserClient, mockCode string) (userID, username string, isAdmin bool) {
		t.Helper()
		sRes, sBody := c.doJSON(http.MethodPost, "/api/auth/google/start", `{}`)
		if sRes.StatusCode != http.StatusOK {
			t.Fatalf("google login start failed (%d): %s", sRes.StatusCode, string(sBody))
		}
		var startOut struct {
			AuthURL string `json:"authUrl"`
		}
		_ = json.Unmarshal(sBody, &startOut)
		if !strings.Contains(startOut.AuthURL, "prompt=select_account") {
			t.Fatalf("expected 1-tap prompt=select_account on Google login URL, got %s", startOut.AuthURL)
		}
		u, _ := url.Parse(startOut.AuthURL)
		state := u.Query().Get("state")

		cbRes, _ := c.doJSON(http.MethodGet, "/api/oauth/google/callback?code="+url.QueryEscape(mockCode)+"&state="+url.QueryEscape(state), "")
		if cbRes.StatusCode != http.StatusFound || !strings.Contains(cbRes.Header.Get("Location"), "oauth=connected") {
			t.Fatalf("expected 302 oauth=connected on Google login callback, got %d Location=%q", cbRes.StatusCode, cbRes.Header.Get("Location"))
		}

		_, bootBytes := c.doJSON(http.MethodGet, "/api/bootstrap", "")
		var boot struct {
			Authenticated bool   `json:"authenticated"`
			Username      string `json:"username"`
			UserID        string `json:"userId"`
			IsAdmin       bool   `json:"isAdmin"`
			CSRFToken     string `json:"csrfToken"`
		}
		_ = json.Unmarshal(bootBytes, &boot)
		if !boot.Authenticated || boot.CSRFToken == "" || boot.UserID == "" {
			t.Fatalf("expected authenticated bootstrap state after Google Sign-In, got %+v", boot)
		}
		c.csrf = boot.CSRFToken
		c.userID = boot.UserID
		c.admin = boot.IsAdmin
		return boot.UserID, boot.Username, boot.IsAdmin
	}

	// 1. Alice signs in with Google in 1 click -> gets her own SQLite DB + auto-connected alice@gmail.com Drive!
	alice := newTestUserClient(t, srv, "10.30.0.1")
	aliceID, aliceName, aliceAdmin := signInWithGoogle(alice, "code_alice_first")
	if !aliceAdmin || aliceName != "alice@gmail.com" {
		t.Fatalf("expected first Google user alice@gmail.com to be admin, got name=%q admin=%v", aliceName, aliceAdmin)
	}

	// Verify Alice's primary Drive was auto-connected immediately on sign-in
	_, aliceAccBytes := alice.doJSON(http.MethodGet, "/api/accounts", "")
	if !strings.Contains(string(aliceAccBytes), `"email":"alice@gmail.com"`) {
		t.Fatalf("expected alice@gmail.com Drive to be auto-connected on 1-click login, got %s", string(aliceAccBytes))
	}
	alice.doJSON(http.MethodPost, "/api/folders", `{"name":"Alice Private Folder"}`)

	// Verify password login against a Google-only account is cryptographically impossible
	pwAttempt, _ := alice.doJSON(http.MethodPost, "/api/auth/login", `{"username":"alice@gmail.com","password":"!google-oauth-only!"}`)
	if pwAttempt.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 when attempting password login on Google-only account, got %d", pwAttempt.StatusCode)
	}

	// 2. Bob signs in with Google -> gets a completely separate SQLite DB + auto-connected bob@gmail.com Drive!
	bob := newTestUserClient(t, srv, "10.30.0.2")
	bobID, bobName, bobAdmin := signInWithGoogle(bob, "code_bob_first")
	if bobAdmin || bobID == aliceID || bobName != "bob@gmail.com" {
		t.Fatalf("expected distinct non-admin SQLite workspace for Bob, got id=%s admin=%v", bobID, bobAdmin)
	}
	for _, uid := range []string{aliceID, bobID} {
		if _, err := os.Stat(filepath.Join(dataDir, "users", uid, "vault.db")); err != nil {
			t.Fatalf("expected per-user SQLite DB for %s: %v", uid, err)
		}
	}

	// 3. Login CSRF Defense: Attacker starts login flow and tricks Victim's browser into visiting callback URL
	attacker := newTestUserClient(t, srv, "10.30.0.99")
	_, atkStart := attacker.doJSON(http.MethodPost, "/api/auth/google/start", `{}`)
	var atkOut struct {
		AuthURL string `json:"authUrl"`
	}
	_ = json.Unmarshal(atkStart, &atkOut)
	atkURL, _ := url.Parse(atkOut.AuthURL)
	atkState := atkURL.Query().Get("state")

	victim := newTestUserClient(t, srv, "10.30.0.50")
	csrfLoginRes, _ := victim.doJSON(http.MethodGet, "/api/oauth/google/callback?code=code_bob_first&state="+url.QueryEscape(atkState), "")
	if !strings.Contains(csrfLoginRes.Header.Get("Location"), "oauth=error") {
		t.Fatalf("expected Login CSRF without matching binding cookie to be rejected, got Location=%q", csrfLoginRes.Header.Get("Location"))
	}
	_, victimBoot := victim.doJSON(http.MethodGet, "/api/bootstrap", "")
	if strings.Contains(string(victimBoot), `"authenticated":true`) {
		t.Fatal("SECURITY FAILURE: Victim browser was logged into attacker's Google session via Login CSRF!")
	}

	// 4. Secondary Drive Ownership Rule: Alice links team-drive@company.com as a 2nd Drive inside her vault.
	// Someone later clicking "Continue with Google" as team-drive@company.com MUST NOT log into Alice's private vault!
	_, linkStart := alice.doJSON(http.MethodPost, "/api/oauth/google/start", `{}`)
	var linkOut struct {
		AuthURL string `json:"authUrl"`
	}
	_ = json.Unmarshal(linkStart, &linkOut)
	linkURL, _ := url.Parse(linkOut.AuthURL)
	alice.doJSON(http.MethodGet, "/api/oauth/google/callback?code=code_shared_secondary&state="+url.QueryEscape(linkURL.Query().Get("state")), "")

	teamUser := newTestUserClient(t, srv, "10.30.0.3")
	teamUserID, _, _ := signInWithGoogle(teamUser, "code_shared_secondary")
	if teamUserID == aliceID {
		t.Fatal("SECURITY FAILURE: Secondary linked Drive gained owner login access to Alice's primary vault!")
	}
	_, teamTree := teamUser.doJSON(http.MethodGet, "/api/tree", "")
	if strings.Contains(string(teamTree), "Alice Private Folder") {
		t.Fatal("SECURITY FAILURE: Secondary Drive user saw Alice's private folders!")
	}

	// 5. Missing refresh_token on first login (cached browser consent) auto-redirects once with prompt=consent
	carol := newTestUserClient(t, srv, "10.30.0.4")
	_, carolStart := carol.doJSON(http.MethodPost, "/api/auth/google/start", `{}`)
	var carolOut struct {
		AuthURL string `json:"authUrl"`
	}
	_ = json.Unmarshal(carolStart, &carolOut)
	carolURL, _ := url.Parse(carolOut.AuthURL)
	carolFirstCb, _ := carol.doJSON(http.MethodGet, "/api/oauth/google/callback?code=code_carol_no_rt&state="+url.QueryEscape(carolURL.Query().Get("state")), "")
	retryLoc := carolFirstCb.Header.Get("Location")
	if carolFirstCb.StatusCode != http.StatusFound || !strings.Contains(retryLoc, "prompt=consent") {
		t.Fatalf("expected automatic redirect to prompt=consent when new user has no refresh token, got %d Location=%q", carolFirstCb.StatusCode, retryLoc)
	}
	retryParsed, _ := url.Parse(retryLoc)
	carolSecondCb, _ := carol.doJSON(http.MethodGet, "/api/oauth/google/callback?code=code_carol_with_consent&state="+url.QueryEscape(retryParsed.Query().Get("state")), "")
	if carolSecondCb.StatusCode != http.StatusFound || !strings.Contains(carolSecondCb.Header.Get("Location"), "oauth=connected") {
		t.Fatalf("expected Carol's consent retry callback to succeed, got %d Location=%q", carolSecondCb.StatusCode, carolSecondCb.Header.Get("Location"))
	}

	// 6. Restart server + delete manifest.json -> returning Google Sign-In WITHOUT refresh_token reopens Alice's exact vault & preserves her stored refresh token!
	srv.Close()
	_ = os.Remove(filepath.Join(dataDir, "users", "manifest.json"))

	srv2 := server.New(nil, rootVault, gd, server.Config{
		DataDir:                  dataDir,
		ListenAddr:               "127.0.0.1:8480",
		BuiltinOAuthClientID:     "builtin-cid",
		BuiltinOAuthClientSecret: "builtin-csec",
		DisableBackgroundLoops:   true,
	})
	defer srv2.Close()

	aliceReturn := newTestUserClient(t, srv2, "10.30.0.1")
	returnID, _, returnAdmin := signInWithGoogle(aliceReturn, "code_alice_returning_no_rt")
	if returnID != aliceID || !returnAdmin {
		t.Fatalf("expected returning Google Sign-In to open Alice's existing vault %s, got %s (admin=%v)", aliceID, returnID, returnAdmin)
	}
	_, returnTree := aliceReturn.doJSON(http.MethodGet, "/api/tree", "")
	if !strings.Contains(string(returnTree), "Alice Private Folder") {
		t.Fatalf("expected Alice's folders to be intact on returning Google Sign-In, got %s", string(returnTree))
	}

	// Verify Alice's original encrypted refresh token was preserved even though returning login had refresh_token=""
	srv2.Close()
	aliceDB, err := store.Open(filepath.Join(dataDir, "users", aliceID, "vault.db"))
	if err != nil {
		t.Fatalf("open alice vault.db: %v", err)
	}
	accAfter, err := aliceDB.GetDriveAccountByGoogleID(t.Context(), "gid_alice_101")
	_ = aliceDB.Close()
	if err != nil {
		t.Fatalf("load alice drive account: %v", err)
	}
	aliceSubVault, _ := rootVault.DeriveUserVault(aliceID)
	decryptedRT, err := aliceSubVault.Open(accAfter.RefreshTokenEnc)
	if err != nil || decryptedRT != "rt_alice_keep_forever" {
		t.Fatalf("expected stored refresh token 'rt_alice_keep_forever' to remain intact, got %q (err=%v)", decryptedRT, err)
	}
}

func TestAndroidChromeCustomTabsOAuthBounceToWebView(t *testing.T) {
	dataDir := t.TempDir()
	rootVault, err := crypto.LoadOrCreateVault(filepath.Join(dataDir, "master.key"), "")
	if err != nil {
		t.Fatalf("init root vault: %v", err)
	}
	gd, _ := newInMemoryMockGoogle(t)

	srv := server.New(nil, rootVault, gd, server.Config{
		DataDir:                  dataDir,
		AndroidLoopbackBridge:    true,
		ListenAddr:               "127.0.0.1:8480",
		BuiltinOAuthClientID:     "builtin-cid",
		BuiltinOAuthClientSecret: "builtin-csec",
		DisableBackgroundLoops:   true,
	})
	defer srv.Close()

	// 1. Android WebView (carries TesseraAndroid/1.0 UA + WebView cookie jar) starts Google Sign-In
	webViewJar, _ := cookiejar.New(nil)
	webViewHTTP := &http.Client{
		Jar:       webViewJar,
		Transport: &inProcessTransport{handler: srv, remoteAddr: "127.0.0.1:44001"},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	startReq, _ := http.NewRequest(http.MethodPost, "http://localhost:8480/api/auth/google/start", strings.NewReader(`{}`))
	startReq.Header.Set("Content-Type", "application/json")
	startReq.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 TesseraAndroid/1.0")
	startRes, err := webViewHTTP.Do(startReq)
	if err != nil || startRes.StatusCode != http.StatusOK {
		t.Fatalf("android webview google start failed: %v", err)
	}
	var startPayload struct {
		AuthURL string `json:"authUrl"`
	}
	_ = json.NewDecoder(startRes.Body).Decode(&startPayload)
	startRes.Body.Close()

	authURI, _ := url.Parse(startPayload.AuthURL)
	state := authURI.Query().Get("state")

	// 2. Chrome Custom Tabs (separate cookie jar, NO TesseraAndroid UA!) hits http://localhost:8480/api/oauth/google/callback
	chromeCustomTabHTTP := &http.Client{
		Transport: &inProcessTransport{handler: srv, remoteAddr: "127.0.0.1:44002"},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	cbURL := "http://localhost:8480/api/oauth/google/callback?code=android_code&state=" + url.QueryEscape(state)
	cctReq, _ := http.NewRequest(http.MethodGet, cbURL, nil)
	cctReq.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 15; Pixel 9) Chrome/134.0.0.0 Mobile Safari/537.36")
	cctRes, err := chromeCustomTabHTTP.Do(cctReq)
	if err != nil {
		t.Fatalf("chrome custom tab callback request: %v", err)
	}
	bounceHTMLBytes, _ := io.ReadAll(cctRes.Body)
	cctRes.Body.Close()
	bounceHTML := string(bounceHTMLBytes)

	if cctRes.StatusCode != http.StatusOK || !strings.Contains(bounceHTML, "tessera://oauth-callback?") {
		t.Fatalf("expected 200 HTML bounce to tessera://oauth-callback, got status=%d body=%s", cctRes.StatusCode, bounceHTML)
	}

	// 3. MainActivity receives tessera://oauth-callback and loads /api/oauth/google/callback inside WebView!
	wvCbReq, _ := http.NewRequest(http.MethodGet, cbURL, nil)
	wvCbReq.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 TesseraAndroid/1.0")
	wvCbRes, err := webViewHTTP.Do(wvCbReq)
	if err != nil {
		t.Fatalf("webview callback completion: %v", err)
	}
	wvCbRes.Body.Close()
	if wvCbRes.StatusCode != http.StatusFound || !strings.Contains(wvCbRes.Header.Get("Location"), "oauth=connected") {
		t.Fatalf("expected WebView callback to succeed with 302 oauth=connected, got %d Location=%q", wvCbRes.StatusCode, wvCbRes.Header.Get("Location"))
	}

	// Verify WebView now holds an authenticated session backed by an isolated per-user SQLite DB
	bootReq, _ := http.NewRequest(http.MethodGet, "http://localhost:8480/api/bootstrap", nil)
	bootReq.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 TesseraAndroid/1.0")
	bootRes, _ := webViewHTTP.Do(bootReq)
	bootBytes, _ := io.ReadAll(bootRes.Body)
	bootRes.Body.Close()
	if !strings.Contains(string(bootBytes), `"authenticated":true`) {
		t.Fatalf("expected authenticated WebView session after Custom Tabs bounce, got %s", string(bootBytes))
	}
}

func TestAddMultipleAccountsConcurrentlyWhileHeavySyncRunning(t *testing.T) {
	dataDir := t.TempDir()
	rootVault, err := crypto.LoadOrCreateVault(filepath.Join(dataDir, "master.key"), "")
	if err != nil {
		t.Fatalf("init root vault: %v", err)
	}

	var nextAcc atomic.Int64
	acc1Scanning := make(chan struct{})
	var acc1SignalOnce sync.Once

	const gBase = "http://mock-heavy-google.internal"
	mux := http.NewServeMux()

	mux.HandleFunc("POST /token", func(w http.ResponseWriter, _ *http.Request) {
		idx := nextAcc.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  fmt.Sprintf("tok_heavy_%d", idx),
			"refresh_token": fmt.Sprintf("ref_heavy_%d", idx),
			"expires_in":    3600,
			"token_type":    "Bearer",
		})
	})
	mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		idx := strings.TrimPrefix(tok, "tok_heavy_")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":             "gid_heavy_" + idx,
			"email":          fmt.Sprintf("multiacc%s@example.com", idx),
			"verified_email": true,
			"name":           "Multi Account " + idx,
		})
	})
	mux.HandleFunc("GET /drive/v3/about", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"storageQuota": map[string]string{
				"limit":             "15000000000",
				"usage":             "4500000000",
				"usageInDriveTrash": "0",
			},
		})
	})
	mux.HandleFunc("GET /drive/v3/files/root", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "mydrive_root"})
	})
	mux.HandleFunc("GET /drive/v3/changes/startPageToken", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"startPageToken": "tok_page_1"})
	})
	mux.HandleFunc("POST /drive/v3/files", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "tessera_root_folder"})
	})
	mux.HandleFunc("GET /drive/v3/files", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		// EnsureFolder lookup or appDataFolder check
		if r.URL.Query().Get("spaces") == "appDataFolder" || strings.Contains(q, "name = '") {
			_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})
			return
		}

		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		idx := strings.TrimPrefix(tok, "tok_heavy_")

		// Generate a multi-level folder tree + 1,400 files per account so SQLite writes & index rebuilds overlap heavily
		items := make([]map[string]any, 0, 1520)
		for f := 0; f < 60; f++ {
			items = append(items, map[string]any{
				"id":       fmt.Sprintf("fo_%s_lvl1_%d", idx, f),
				"name":     fmt.Sprintf("SharedProject_%02d", f),
				"mimeType": gdrive.FolderMimeType,
				"parents":  []string{"mydrive_root"},
			})
			items = append(items, map[string]any{
				"id":       fmt.Sprintf("fo_%s_lvl2_%d", idx, f),
				"name":     "2026_Docs",
				"mimeType": gdrive.FolderMimeType,
				"parents":  []string{fmt.Sprintf("fo_%s_lvl1_%d", idx, f)},
			})
		}
		for fi := 0; fi < 1400; fi++ {
			parentID := fmt.Sprintf("fo_%s_lvl2_%d", idx, fi%60)
			items = append(items, map[string]any{
				"id":          fmt.Sprintf("file_%s_%d", idx, fi),
				"name":        fmt.Sprintf("acc%s_report_%04d.pdf", idx, fi),
				"mimeType":    "application/pdf",
				"size":        "1048576",
				"parents":     []string{parentID},
				"createdTime": "2026-12-17T12:00:00Z",
			})
		}

		if idx == "1" {
			acc1SignalOnce.Do(func() { close(acc1Scanning) })
			// Keep Account 1's scan & SQLite write phases overlapping with Account 2..4 OAuth callbacks
			time.Sleep(80 * time.Millisecond)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"files": items})
	})

	gd := gdrive.NewClient()
	tr := &inProcessTransport{handler: mux}
	gd.HTTPClient = &http.Client{Transport: tr}
	gd.UploadHTTPClient = &http.Client{Transport: tr}
	gd.TokenURL = gBase + "/token"
	gd.RevokeURL = gBase + "/revoke"
	gd.UserInfoURL = gBase + "/userinfo"
	gd.DriveAPIBaseURL = gBase + "/drive/v3"
	gd.DriveUploadBaseURL = gBase + "/upload/drive/v3"

	srv := server.New(nil, rootVault, gd, server.Config{
		DataDir:                  dataDir,
		AndroidLoopbackBridge:    true,
		ListenAddr:               "127.0.0.1:8480",
		BuiltinOAuthClientID:     "builtin-cid",
		BuiltinOAuthClientSecret: "builtin-csec",
		DisableBackgroundLoops:   true,
	})
	defer srv.Close()

	const androidUA = "Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 TesseraAndroid/0.3.2"
	const chromeTabUA = "Mozilla/5.0 (Linux; Android 15; Pixel 9) Chrome/134.0.0.0 Mobile Safari/537.36"

	jar, _ := cookiejar.New(nil)
	wvClient := &http.Client{
		Jar:       jar,
		Transport: &inProcessTransport{handler: srv, remoteAddr: "127.0.0.1:45001"},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	cctClient := &http.Client{
		Transport: &inProcessTransport{handler: srv, remoteAddr: "127.0.0.1:45002"},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. Primary Google Sign-In on Android (Account 1 starts heavy Drive sync immediately!)
	loginStartReq, _ := http.NewRequest(http.MethodPost, "http://localhost:8480/api/auth/google/start", strings.NewReader(`{}`))
	loginStartReq.Header.Set("Content-Type", "application/json")
	loginStartReq.Header.Set("User-Agent", androidUA)
	loginStartRes, err := wvClient.Do(loginStartReq)
	if err != nil || loginStartRes.StatusCode != http.StatusOK {
		t.Fatalf("login start failed: %v", err)
	}
	var startOut struct {
		AuthURL string `json:"authUrl"`
	}
	_ = json.NewDecoder(loginStartRes.Body).Decode(&startOut)
	loginStartRes.Body.Close()

	u1, _ := url.Parse(startOut.AuthURL)
	cb1 := "http://localhost:8480/api/oauth/google/callback?code=c1&state=" + url.QueryEscape(u1.Query().Get("state"))
	cb1Req, _ := http.NewRequest(http.MethodGet, cb1, nil)
	cb1Req.Header.Set("User-Agent", androidUA)
	cb1Res, err := wvClient.Do(cb1Req)
	if err != nil || cb1Res.StatusCode != http.StatusFound || !strings.Contains(cb1Res.Header.Get("Location"), "oauth=connected") {
		t.Fatalf("account 1 login callback failed: err=%v status=%v loc=%q", err, cb1Res.StatusCode, cb1Res.Header.Get("Location"))
	}
	cb1Res.Body.Close()

	// Fetch CSRF token while Account 1 is actively syncing
	<-acc1Scanning
	bootReq, _ := http.NewRequest(http.MethodGet, "http://localhost:8480/api/bootstrap", nil)
	bootReq.Header.Set("User-Agent", androidUA)
	bootRes, err := wvClient.Do(bootReq)
	if err != nil {
		t.Fatalf("bootstrap during sync: %v", err)
	}
	var bootData struct {
		CSRFToken string `json:"csrfToken"`
	}
	_ = json.NewDecoder(bootRes.Body).Decode(&bootData)
	bootRes.Body.Close()

	// 2. While Account 1 is actively syncing & writing to SQLite, connect Accounts 2, 3, and 4 back-to-back!
	for extra := 2; extra <= 4; extra++ {
		t0 := time.Now()
		addStartReq, _ := http.NewRequest(http.MethodPost, "http://localhost:8480/api/oauth/google/start", strings.NewReader(`{}`))
		addStartReq.Header.Set("Content-Type", "application/json")
		addStartReq.Header.Set("X-Tessera-CSRF", bootData.CSRFToken)
		addStartReq.Header.Set("User-Agent", androidUA)
		addStartRes, sErr := wvClient.Do(addStartReq)
		if sErr != nil || addStartRes.StatusCode != http.StatusOK {
			t.Fatalf("account %d start failed while sync running: err=%v status=%v", extra, sErr, addStartRes.StatusCode)
		}
		var addOut struct {
			AuthURL string `json:"authUrl"`
		}
		_ = json.NewDecoder(addStartRes.Body).Decode(&addOut)
		addStartRes.Body.Close()

		au, _ := url.Parse(addOut.AuthURL)
		cbURL := fmt.Sprintf("http://localhost:8480/api/oauth/google/callback?code=c%d&state=%s", extra, url.QueryEscape(au.Query().Get("state")))

		// Step A: Chrome Custom Tabs hits callback first and gets instant bounce HTML
		cctReq, _ := http.NewRequest(http.MethodGet, cbURL, nil)
		cctReq.Header.Set("User-Agent", chromeTabUA)
		cctRes, cErr := cctClient.Do(cctReq)
		if cErr != nil || cctRes.StatusCode != http.StatusOK {
			t.Fatalf("account %d custom tab bounce failed: err=%v", extra, cErr)
		}
		cctRes.Body.Close()

		// Step B: Android WebView delivers callback while background Drive syncs are writing thousands of rows!
		wvReq, _ := http.NewRequest(http.MethodGet, cbURL, nil)
		wvReq.Header.Set("User-Agent", androidUA)
		wvRes, wErr := wvClient.Do(wvReq)
		if wErr != nil {
			t.Fatalf("account %d webview callback network error: %v", extra, wErr)
		}
		loc := wvRes.Header.Get("Location")
		wvRes.Body.Close()
		if wvRes.StatusCode != http.StatusFound || !strings.Contains(loc, "oauth=connected") {
			t.Fatalf("account %d callback failed while sync running (regression 6410/freeze): status=%d Location=%q", extra, wvRes.StatusCode, loc)
		}
		if elapsed := time.Since(t0); elapsed > 2*time.Second {
			t.Fatalf("account %d OAuth start+callback froze behind sync for %s (expected instant non-blocking completion)", extra, elapsed)
		}
	}

	// 3. Wait for all 4 concurrent account syncs to finish and verify 4 * 1,400 = 5,600 files & 120 unified folders!
	deadline := time.Now().Add(15 * time.Second)
	for {
		accReq, _ := http.NewRequest(http.MethodGet, "http://localhost:8480/api/accounts", nil)
		accReq.Header.Set("User-Agent", androidUA)
		accRes, aErr := wvClient.Do(accReq)
		if aErr != nil {
			t.Fatalf("poll /api/accounts: %v", aErr)
		}
		var payload struct {
			Accounts []struct {
				Email     string `json:"email"`
				LastError string `json:"lastError"`
			} `json:"accounts"`
			Pool struct {
				AccountCount int  `json:"accountCount"`
				ManagedFiles int  `json:"managedFiles"`
				AnySyncing   bool `json:"anySyncing"`
			} `json:"pool"`
		}
		_ = json.NewDecoder(accRes.Body).Decode(&payload)
		accRes.Body.Close()

		if payload.Pool.AccountCount == 4 && !payload.Pool.AnySyncing {
			for _, a := range payload.Accounts {
				if a.LastError != "" {
					t.Fatalf("account %s finished sync with error: %s", a.Email, a.LastError)
				}
			}
			if payload.Pool.ManagedFiles != 5600 {
				t.Fatalf("expected 5,600 synced files across 4 concurrent accounts, got %d", payload.Pool.ManagedFiles)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for 4 concurrent account syncs to complete, last pool=%+v", payload.Pool)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Verify root tree lists the 60 deduplicated SharedProject_XX folders across all 4 accounts
	treeReq, _ := http.NewRequest(http.MethodGet, "http://localhost:8480/api/tree", nil)
	treeReq.Header.Set("User-Agent", androidUA)
	treeRes, err := wvClient.Do(treeReq)
	if err != nil {
		t.Fatalf("fetch /api/tree: %v", err)
	}
	var treeOut struct {
		Folders          []store.Folder `json:"folders"`
		TotalActiveFiles int            `json:"totalActiveFiles"`
		TotalFolderCount int            `json:"totalFolderCount"`
	}
	_ = json.NewDecoder(treeRes.Body).Decode(&treeOut)
	treeRes.Body.Close()
	if len(treeOut.Folders) != 60 || treeOut.TotalFolderCount != 120 || treeOut.TotalActiveFiles != 5600 {
		t.Fatalf("unexpected unified tree after 4 concurrent syncs: rootFolders=%d totalFolders=%d totalFiles=%d",
			len(treeOut.Folders), treeOut.TotalFolderCount, treeOut.TotalActiveFiles)
	}
}
