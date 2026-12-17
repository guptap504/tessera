package server_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tessera/internal/crypto"
	"tessera/internal/gdrive"
	"tessera/internal/server"
)

func TestCrossDeviceAppDataVaultSyncAndIncrementalDeltaChanges(t *testing.T) {
	// Shared mock Google Cloud backing two independent devices (Device A = Laptop, Device B = Android APK)
	var mu sync.Mutex
	var fullTreeScans atomic.Int64
	var deltaChangesCalls atomic.Int64
	var uploadSeq atomic.Int64

	type appDataObj struct {
		id       string
		name     string
		appProps map[string]string
		data     []byte
	}
	// appDataByToken stores per-Google-account hidden appDataFolder files
	appDataByAccount := map[string]map[string]*appDataObj{
		"gid_primary":   {},
		"gid_secondary": {},
	}
	pendingUploadSession := map[string]struct {
		gid      string
		fileID   string
		name     string
		appProps map[string]string
		isAppDat bool
	}{}

	// Current page tokens & queued delta changes for primary account
	primaryCurrentToken := "ptok_100"
	secondaryCurrentToken := "ptok_200"
	var primaryPendingChanges []map[string]any

	accountForBearer := func(r *http.Request) string {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if strings.HasPrefix(tok, "at_secondary") {
			return "gid_secondary"
		}
		return "gid_primary"
	}

	const gBase = "http://mock-google-cloudsync.internal"
	mux := http.NewServeMux()

	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		code := r.FormValue("code")
		if strings.Contains(code, "secondary") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "at_secondary_1",
				"refresh_token": "rt_secondary_1",
				"expires_in":    3600,
				"token_type":    "Bearer",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "at_primary_" + code,
			"refresh_token": "rt_primary_1",
			"expires_in":    3600,
			"token_type":    "Bearer",
		})
	})

	mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
		gid := accountForBearer(r)
		if gid == "gid_secondary" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             "gid_secondary",
				"email":          "alice.work@example.com",
				"verified_email": true,
				"name":           "Alice Work",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":             "gid_primary",
			"email":          "alice@gmail.com",
			"verified_email": true,
			"name":           "Alice Personal",
		})
	})

	mux.HandleFunc("GET /drive/v3/about", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"storageQuota": map[string]string{
				"limit":             "15000000000",
				"usage":             "2000000000",
				"usageInDriveTrash": "0",
			},
		})
	})

	mux.HandleFunc("GET /drive/v3/files/root", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "mydrive_root"})
	})

	mux.HandleFunc("GET /drive/v3/changes/startPageToken", func(w http.ResponseWriter, r *http.Request) {
		gid := accountForBearer(r)
		mu.Lock()
		tok := primaryCurrentToken
		if gid == "gid_secondary" {
			tok = secondaryCurrentToken
		}
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"startPageToken": tok})
	})

	mux.HandleFunc("GET /drive/v3/changes", func(w http.ResponseWriter, r *http.Request) {
		deltaChangesCalls.Add(1)
		gid := accountForBearer(r)
		reqTok := r.URL.Query().Get("pageToken")

		mu.Lock()
		defer mu.Unlock()
		if gid == "gid_secondary" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"newStartPageToken": secondaryCurrentToken,
				"changes":           []any{},
			})
			return
		}
		if reqTok == primaryCurrentToken {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"newStartPageToken": primaryCurrentToken,
				"changes":           []any{},
			})
			return
		}
		// Deliver pending incremental changes and advance token
		outChanges := primaryPendingChanges
		_ = json.NewEncoder(w).Encode(map[string]any{
			"newStartPageToken": primaryCurrentToken,
			"changes":           outChanges,
		})
	})

	mux.HandleFunc("GET /drive/v3/files", func(w http.ResponseWriter, r *http.Request) {
		gid := accountForBearer(r)
		spaces := r.URL.Query().Get("spaces")
		if spaces == "appDataFolder" {
			mu.Lock()
			bucket := appDataByAccount[gid]
			files := make([]map[string]any, 0, len(bucket))
			for _, obj := range bucket {
				files = append(files, map[string]any{
					"id":            obj.id,
					"name":          obj.name,
					"appProperties": obj.appProps,
				})
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"files": files})
			return
		}

		q := r.URL.Query().Get("q")
		if strings.Contains(q, "name = 'Tessera'") {
			_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})
			return
		}
		if strings.Contains(q, "'me' in owners") {
			fullTreeScans.Add(1)
			if gid == "gid_primary" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{
						{
							"id":       "df_invoices",
							"name":     "Invoices",
							"mimeType": "application/vnd.google-apps.folder",
							"parents":  []string{"mydrive_root"},
						},
						{
							"id":       "dfile_inv_2026",
							"name":     "inv-2026.pdf",
							"mimeType": "application/pdf",
							"size":     "240000",
							"parents":  []string{"df_invoices"},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []map[string]any{
					{
						"id":       "df_eng",
						"name":     "Engineering",
						"mimeType": "application/vnd.google-apps.folder",
						"parents":  []string{"mydrive_root"},
					},
					{
						"id":       "dfile_arch_md",
						"name":     "architecture.md",
						"mimeType": "text/markdown",
						"size":     "18400",
						"parents":  []string{"df_eng"},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})
	})

	mux.HandleFunc("GET /drive/v3/files/{id}", func(w http.ResponseWriter, r *http.Request) {
		gid := accountForBearer(r)
		id := r.PathValue("id")
		mu.Lock()
		var found *appDataObj
		for _, obj := range appDataByAccount[gid] {
			if obj.id == id {
				found = obj
				break
			}
		}
		mu.Unlock()
		if found == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(found.data)
	})

	mux.HandleFunc("POST /drive/v3/files", func(w http.ResponseWriter, _ *http.Request) {
		id := fmt.Sprintf("dfolder_created_%d", uploadSeq.Add(1))
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
	})

	mux.HandleFunc("POST /upload/drive/v3/files", func(w http.ResponseWriter, r *http.Request) {
		gid := accountForBearer(r)
		var meta struct {
			Name          string            `json:"name"`
			Parents       []string          `json:"parents"`
			AppProperties map[string]string `json:"appProperties"`
		}
		_ = json.NewDecoder(r.Body).Decode(&meta)
		sessID := fmt.Sprintf("sess_%d", uploadSeq.Add(1))
		fileID := fmt.Sprintf("f_%d", uploadSeq.Add(1))
		isAppData := len(meta.Parents) > 0 && meta.Parents[0] == "appDataFolder"

		mu.Lock()
		pendingUploadSession[sessID] = struct {
			gid      string
			fileID   string
			name     string
			appProps map[string]string
			isAppDat bool
		}{gid: gid, fileID: fileID, name: meta.Name, appProps: meta.AppProperties, isAppDat: isAppData}
		mu.Unlock()

		w.Header().Set("Location", gBase+"/upload-session/"+sessID)
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("PATCH /upload/drive/v3/files/{id}", func(w http.ResponseWriter, r *http.Request) {
		gid := accountForBearer(r)
		existingID := r.PathValue("id")
		var meta struct {
			Name          string            `json:"name"`
			AppProperties map[string]string `json:"appProperties"`
		}
		_ = json.NewDecoder(r.Body).Decode(&meta)
		sessID := fmt.Sprintf("sess_%d", uploadSeq.Add(1))

		mu.Lock()
		name := meta.Name
		for _, obj := range appDataByAccount[gid] {
			if obj.id == existingID && name == "" {
				name = obj.name
			}
		}
		pendingUploadSession[sessID] = struct {
			gid      string
			fileID   string
			name     string
			appProps map[string]string
			isAppDat bool
		}{gid: gid, fileID: existingID, name: name, appProps: meta.AppProperties, isAppDat: true}
		mu.Unlock()

		w.Header().Set("Location", gBase+"/upload-session/"+sessID)
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("PUT /upload-session/{sess}", func(w http.ResponseWriter, r *http.Request) {
		sessID := r.PathValue("sess")
		raw, _ := io.ReadAll(r.Body)

		mu.Lock()
		info := pendingUploadSession[sessID]
		delete(pendingUploadSession, sessID)
		if info.isAppDat {
			appDataByAccount[info.gid][info.name] = &appDataObj{
				id:       info.fileID,
				name:     info.name,
				appProps: info.appProps,
				data:     raw,
			}
		}
		mu.Unlock()

		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          info.fileID,
			"name":        info.name,
			"mimeType":    "text/plain",
			"size":        fmt.Sprintf("%d", len(raw)),
			"md5Checksum": "abcd1234",
			"webViewLink": "https://drive.google.com/file/d/" + info.fileID + "/view",
		})
	})

	newGD := func() *gdrive.Client {
		hc := &http.Client{Transport: &inProcessTransport{handler: mux}}
		gd := gdrive.NewClient()
		gd.HTTPClient = hc
		gd.UploadHTTPClient = hc
		gd.AuthBaseURL = gBase + "/auth"
		gd.TokenURL = gBase + "/token"
		gd.UserInfoURL = gBase + "/userinfo"
		gd.DriveAPIBaseURL = gBase + "/drive/v3"
		gd.DriveUploadBaseURL = gBase + "/upload/drive/v3"
		return gd
	}

	// =========================================================================
	// DEVICE A (Laptop): Separate dataDirA & separate random masterKeyA
	// =========================================================================
	dirA := t.TempDir()
	vaultA, err := crypto.LoadOrCreateVault(filepath.Join(dirA, "master.key"), "")
	if err != nil {
		t.Fatalf("vaultA: %v", err)
	}
	srvA := server.New(nil, vaultA, newGD(), server.Config{
		DataDir:                  dirA,
		ListenAddr:               "127.0.0.1:8480",
		BuiltinOAuthClientID:     "builtin-cid",
		BuiltinOAuthClientSecret: "builtin-csec",
		CloudSyncDebounce:        20 * time.Millisecond,
		DisableBackgroundLoops:   true,
	})
	defer srvA.Close()

	clientA := newTestUserClient(t, srvA, "10.50.0.1")

	googleSignIn := func(c *testUserClient, code string) {
		t.Helper()
		_, sBody := c.doJSON(http.MethodPost, "/api/auth/google/start", `{}`)
		var sp struct {
			AuthURL string `json:"authUrl"`
		}
		_ = json.Unmarshal(sBody, &sp)
		u, _ := url.Parse(sp.AuthURL)
		cbRes, _ := c.doJSON(http.MethodGet, "/api/oauth/google/callback?code="+code+"&state="+url.QueryEscape(u.Query().Get("state")), "")
		if cbRes.StatusCode != http.StatusFound || !strings.Contains(cbRes.Header.Get("Location"), "oauth=connected") {
			t.Fatalf("google sign-in failed: %d %q", cbRes.StatusCode, cbRes.Header.Get("Location"))
		}
		_, bBytes := c.doJSON(http.MethodGet, "/api/bootstrap", "")
		var boot struct {
			CSRFToken string `json:"csrfToken"`
			UserID    string `json:"userId"`
		}
		_ = json.Unmarshal(bBytes, &boot)
		c.csrf = boot.CSRFToken
		c.userID = boot.UserID
	}

	waitForAccountsIdle := func(c *testUserClient, expectedAccounts int) []struct {
		ID    string `json:"id"`
		Email string `json:"email"`
	} {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for {
			_, raw := c.doJSON(http.MethodGet, "/api/accounts", "")
			var out struct {
				Accounts []struct {
					ID    string `json:"id"`
					Email string `json:"email"`
				} `json:"accounts"`
				Pool struct {
					AnySyncing bool `json:"anySyncing"`
				} `json:"pool"`
			}
			_ = json.Unmarshal(raw, &out)
			if len(out.Accounts) == expectedAccounts && !out.Pool.AnySyncing {
				return out.Accounts
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %d idle accounts, last=%+v", expectedAccounts, out)
			}
			time.Sleep(15 * time.Millisecond)
		}
	}

	// 1. Device A signs in (primary Drive) + links secondary work Drive + uploads a file
	googleSignIn(clientA, "devA_login")
	waitForAccountsIdle(clientA, 1)

	// Connect 2nd Google Drive (alice.work@example.com) on Device A
	_, linkBody := clientA.doJSON(http.MethodPost, "/api/oauth/google/start", `{}`)
	var lp struct {
		AuthURL string `json:"authUrl"`
	}
	_ = json.Unmarshal(linkBody, &lp)
	lu, _ := url.Parse(lp.AuthURL)
	clientA.doJSON(http.MethodGet, "/api/oauth/google/callback?code=secondary_connect&state="+url.QueryEscape(lu.Query().Get("state")), "")
	accsA := waitForAccountsIdle(clientA, 2)
	if fullTreeScans.Load() != 2 {
		t.Fatalf("expected 2 initial full Drive scans on Device A (1 per connected Drive), got %d", fullTreeScans.Load())
	}

	clientA.uploadText("laptop-memo.txt", "created on laptop", "")

	// Wait for Device A's debounced appDataFolder snapshot push to complete
	pushDeadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		_, hasVaultSnap := appDataByAccount["gid_primary"]["tessera-vault-v1.sqlite.gz.enc"]
		mu.Unlock()
		if hasVaultSnap {
			break
		}
		if time.Now().After(pushDeadline) {
			t.Fatal("timed out waiting for Device A to push vault snapshot to appDataFolder")
		}
		time.Sleep(15 * time.Millisecond)
	}

	// =========================================================================
	// DEVICE B (Android APK): Completely separate dirB & different masterKeyB!
	// =========================================================================
	dirB := t.TempDir()
	vaultB, err := crypto.LoadOrCreateVault(filepath.Join(dirB, "master.key"), "")
	if err != nil {
		t.Fatalf("vaultB: %v", err)
	}
	srvB := server.New(nil, vaultB, newGD(), server.Config{
		DataDir:                  dirB,
		ListenAddr:               "127.0.0.1:8480",
		BuiltinOAuthClientID:     "builtin-cid",
		BuiltinOAuthClientSecret: "builtin-csec",
		CloudSyncDebounce:        20 * time.Millisecond,
		DisableBackgroundLoops:   true,
	})
	defer srvB.Close()

	scansBeforeDeviceB := fullTreeScans.Load()
	clientB := newTestUserClient(t, srvB, "10.50.0.2")

	// 2. Alice taps "Continue with Google" on Device B -> pulls appDataFolder snapshot in 1 call, ZERO full Drive crawls!
	googleSignIn(clientB, "devB_login")
	accsB := waitForAccountsIdle(clientB, 2)

	if fullTreeScans.Load() != scansBeforeDeviceB {
		t.Fatalf("EXPECTED ZERO repeated full Drive crawls on Device B login! scans went %d -> %d", scansBeforeDeviceB, fullTreeScans.Load())
	}
	if len(accsB) != 2 {
		t.Fatalf("expected both primary and secondary Google Drives restored on Device B, got %+v", accsB)
	}

	// Verify all indexed files from both Drives + Device A's upload are immediately searchable on Device B
	for _, query := range []string{"inv-2026.pdf", "architecture.md", "laptop-memo.txt"} {
		_, sb := clientB.doJSON(http.MethodGet, "/api/search?q="+url.QueryEscape(query), "")
		if !strings.Contains(string(sb), query) {
			t.Fatalf("expected Device B to find %q immediately from appDataFolder snapshot, got %s", query, string(sb))
		}
	}

	// Prove secondary Drive OAuth tokens were cleanly re-encrypted under Device B's distinct local masterKeyB
	var secondaryAccID string
	for _, a := range accsB {
		if a.Email == "alice.work@example.com" {
			secondaryAccID = a.ID
		}
	}
	if secondaryAccID == "" {
		t.Fatalf("missing alice.work@example.com on Device B: %+v (Device A was %+v)", accsB, accsA)
	}
	var upBuf strings.Builder
	upBuf.WriteString("--boundary123\r\n")
	upBuf.WriteString(`Content-Disposition: form-data; name="file"; filename="from-android.txt"` + "\r\n")
	upBuf.WriteString("Content-Type: text/plain\r\n\r\n")
	upBuf.WriteString("uploaded from Android using re-encrypted secondary Drive credentials\r\n")
	upBuf.WriteString("--boundary123--\r\n")
	upReq, _ := http.NewRequest(
		http.MethodPost,
		clientB.base+"/api/files/upload?targetAccountId="+url.QueryEscape(secondaryAccID),
		strings.NewReader(upBuf.String()),
	)
	upReq.Header.Set("Content-Type", "multipart/form-data; boundary=boundary123")
	upReq.Header.Set("X-Tessera-CSRF", clientB.csrf)
	upRes, err := clientB.http.Do(upReq)
	if err != nil {
		t.Fatalf("Device B secondary Drive upload request: %v", err)
	}
	upBody, _ := io.ReadAll(upRes.Body)
	upRes.Body.Close()
	if upRes.StatusCode != http.StatusCreated || !strings.Contains(string(upBody), "alice.work@example.com") {
		t.Fatalf("expected Device B upload to secondary Drive to succeed (201), got %d: %s", upRes.StatusCode, string(upBody))
	}

	// =========================================================================
	// PART 3: Incremental changes.list Delta Sync (Create, Rename, Trash — ZERO full scans!)
	// =========================================================================
	mu.Lock()
	primaryCurrentToken = "ptok_105"
	primaryPendingChanges = []map[string]any{
		{
			"fileId":  "df_receipts",
			"removed": false,
			"file": map[string]any{
				"id":       "df_receipts",
				"name":     "Receipts",
				"mimeType": "application/vnd.google-apps.folder",
				"parents":  []string{"mydrive_root"},
				"trashed":  false,
			},
		},
		{
			"fileId":  "dfile_dec_receipt",
			"removed": false,
			"file": map[string]any{
				"id":       "dfile_dec_receipt",
				"name":     "december-receipt.pdf",
				"mimeType": "application/pdf",
				"size":     "98100",
				"parents":  []string{"df_receipts"},
				"trashed":  false,
			},
		},
		{
			"fileId":  "dfile_inv_2026",
			"removed": false,
			"file": map[string]any{
				"id":       "dfile_inv_2026",
				"name":     "inv-2026-paid.pdf", // renamed in Google Drive!
				"mimeType": "application/pdf",
				"size":     "240000",
				"parents":  []string{"df_invoices"},
				"trashed":  false,
			},
		},
	}
	mu.Unlock()

	deltaBefore := deltaChangesCalls.Load()
	syncRes, syncBody := clientB.doJSON(http.MethodPost, "/api/accounts/sync-all?wait=1", `{}`)
	if syncRes.StatusCode != http.StatusOK {
		t.Fatalf("Device B incremental sync-all failed (%d): %s", syncRes.StatusCode, string(syncBody))
	}
	if fullTreeScans.Load() != scansBeforeDeviceB {
		t.Fatalf("expected incremental delta sync to perform ZERO full tree scans, got %d -> %d", scansBeforeDeviceB, fullTreeScans.Load())
	}
	if deltaChangesCalls.Load() <= deltaBefore {
		t.Fatal("expected changes.list delta endpoint to be called")
	}

	_, sNew := clientB.doJSON(http.MethodGet, "/api/search?q=december-receipt.pdf", "")
	if !strings.Contains(string(sNew), "december-receipt.pdf") {
		t.Fatalf("expected delta-added file 'december-receipt.pdf' in search index, got %s", string(sNew))
	}
	_, sRenamed := clientB.doJSON(http.MethodGet, "/api/search?q=inv-2026-paid.pdf", "")
	if !strings.Contains(string(sRenamed), "inv-2026-paid.pdf") {
		t.Fatalf("expected delta-renamed file 'inv-2026-paid.pdf' in search index, got %s", string(sRenamed))
	}

	// Wait briefly for Device B's debounced push of rev ptok_105, then refresh Device A:
	// Device A pulls Device B's snapshot (getting both 'from-android.txt' AND 'december-receipt.pdf' + ptok_105) with ZERO full scans!
	time.Sleep(80 * time.Millisecond)
	clientA.doJSON(http.MethodPost, "/api/accounts/sync-all?wait=1", `{}`)
	if fullTreeScans.Load() != scansBeforeDeviceB {
		t.Fatalf("expected Device A refresh after Device B push to perform ZERO full scans, got %d -> %d", scansBeforeDeviceB, fullTreeScans.Load())
	}
	_, aSearch := clientA.doJSON(http.MethodGet, "/api/search?q=from-android.txt", "")
	if !strings.Contains(string(aSearch), "from-android.txt") {
		t.Fatalf("expected Device A to receive 'from-android.txt' synced from Device B via appDataFolder, got %s", string(aSearch))
	}
}
