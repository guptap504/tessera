package server_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tessera/internal/crypto"
	"tessera/internal/gdrive"
	"tessera/internal/server"
	"tessera/internal/store"
)

func makeMockReleaseTarGz(t *testing.T, content []byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{
		Name: "tessera",
		Mode: 0o755,
		Size: int64(len(content)),
	})
	_, _ = tw.Write(content)
	_ = tw.Close()
	_ = gz.Close()
	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func TestConfigurableAutoSyncAndBackgroundAutoUpdateToggle(t *testing.T) {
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

	// Pre-disable background auto-update BEFORE server boots so we can prove toggling it OFF prevents
	// automatic installation even when v0.2.0 is published, and toggling it ON installs v0.2.0 automatically!
	if _, err := st.SaveSystemSettings(t.Context(), false, 60, false); err != nil {
		t.Fatalf("seed system settings: %v", err)
	}

	mockGoogle, _ := newMockGoogleServer(t)
	defer mockGoogle.Close()

	var driveScanHits atomic.Int64
	wrappedGoogle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/drive/v3/files" && strings.Contains(r.URL.Query().Get("q"), "'me' in owners") {
			driveScanHits.Add(1)
		}
		// Forward to mockGoogle
		u := mockGoogle.URL + r.URL.RequestURI()
		proxyReq, _ := http.NewRequestWithContext(r.Context(), r.Method, u, r.Body)
		proxyReq.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(proxyReq)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer wrappedGoogle.Close()

	// Mock GitHub Releases API serving v0.2.0
	newBinPayload := []byte("#!/bin/sh\necho 'tessera v0.2.0'\n")
	archiveBytes, archiveSHA := makeMockReleaseTarGz(t, newBinPayload)
	var ghSrv *httptest.Server
	ghMux := http.NewServeMux()
	ghMux.HandleFunc("GET /repos/guptap504/tessera/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name":     "v0.2.0",
			"draft":        false,
			"prerelease":   false,
			"html_url":     ghSrv.URL + "/releases/tag/v0.2.0",
			"published_at": "2026-12-15T12:00:00Z",
			"assets": []map[string]any{
				{
					"name":                 "tessera-macos-arm64.tar.gz",
					"browser_download_url": ghSrv.URL + "/dl/tessera-macos-arm64.tar.gz",
				},
				{
					"name":                 "checksums.txt",
					"browser_download_url": ghSrv.URL + "/dl/checksums.txt",
				},
			},
		})
	})
	ghMux.HandleFunc("GET /dl/tessera-macos-arm64.tar.gz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(archiveBytes)
	})
	ghMux.HandleFunc("GET /dl/checksums.txt", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "%s  tessera-macos-arm64.tar.gz\n", archiveSHA)
	})
	ghSrv = httptest.NewServer(ghMux)
	defer ghSrv.Close()

	dummyExe := filepath.Join(tmpDir, "tessera-live")
	origBin := []byte("v0.1.0-initial")
	if err := os.WriteFile(dummyExe, origBin, 0o755); err != nil {
		t.Fatalf("write dummy exe: %v", err)
	}

	gd := gdrive.NewClient()
	gd.AuthBaseURL = wrappedGoogle.URL + "/auth"
	gd.TokenURL = wrappedGoogle.URL + "/token"
	gd.RevokeURL = wrappedGoogle.URL + "/revoke"
	gd.UserInfoURL = wrappedGoogle.URL + "/userinfo"
	gd.DriveAPIBaseURL = wrappedGoogle.URL + "/drive/v3"
	gd.DriveUploadBaseURL = wrappedGoogle.URL + "/upload/drive/v3"

	restartedCh := make(chan string, 1)

	srvHandler := server.New(st, vault, gd, server.Config{
		ListenAddr:               "127.0.0.1:8480",
		BuiltinOAuthClientID:     "builtin-cid",
		BuiltinOAuthClientSecret: "builtin-csec",
		AppVersion:               "v0.1.0",
		GitHubRepo:               "guptap504/tessera",
		GitHubAPIBaseURL:         ghSrv.URL,
		UpdaterExecutablePath:    dummyExe,
		UpdaterGOOS:              "darwin",
		UpdaterGOARCH:            "arm64",
		UpdaterSkipExecVerify:    false,
		UpdateInitialDelay:       40 * time.Millisecond,
		UpdateCheckInterval:      10 * time.Second,
		AutoSyncTickUnit:         12 * time.Millisecond, // 5 units = 60ms in test
		OnSelfUpdateReady: func(newVersion, _ string) {
			select {
			case restartedCh <- newVersion:
			default:
			}
		},
	})
	defer srvHandler.Close()

	appSrv := httptest.NewServer(srvHandler)
	defer appSrv.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	resp, err := client.Post(appSrv.URL+"/api/auth/setup", "application/json", strings.NewReader(`{"username":"admin","password":"strong-password-123"}`))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("auth setup: %v", err)
	}
	var setupRes struct {
		CSRFToken string `json:"csrfToken"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&setupRes)
	resp.Body.Close()

	doJSON := func(method, path, body string) (*http.Response, []byte) {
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
			t.Fatalf("%s %s: %v", method, path, err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res, b
	}

	// Connect one Google Drive account and wait for its initial connect sync to finish
	_, startB := doJSON(http.MethodPost, "/api/oauth/google/start", `{}`)
	var startP struct {
		AuthURL string `json:"authUrl"`
	}
	_ = json.Unmarshal(startB, &startP)
	u, _ := url.Parse(startP.AuthURL)
	cbURL := fmt.Sprintf("http://localhost:8480/api/oauth/google/callback?code=c1&state=%s", url.QueryEscape(u.Query().Get("state")))
	doJSON(http.MethodPost, "/api/oauth/google/manual-exchange", fmt.Sprintf(`{"callbackUrl":%q}`, cbURL))

	for i := 0; i < 50; i++ {
		_, b := doJSON(http.MethodGet, "/api/accounts", "")
		var p struct {
			Pool struct {
				AnySyncing bool `json:"anySyncing"`
			} `json:"pool"`
		}
		_ = json.Unmarshal(b, &p)
		if !p.Pool.AnySyncing && driveScanHits.Load() >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	baseScans := driveScanHits.Load()

	// 1. Wait 120ms while autoSyncEnabled=false and autoUpdateEnabled=false:
	//    - No scheduled auto-sync should fire
	//    - Background update check SHOULD detect v0.2.0, but MUST NOT overwrite binary while autoUpdateEnabled=false!
	time.Sleep(120 * time.Millisecond)
	if driveScanHits.Load() != baseScans {
		t.Fatalf("expected 0 auto-sync runs while disabled, got %d -> %d", baseScans, driveScanHits.Load())
	}

	_, sysB := doJSON(http.MethodGet, "/api/system/settings", "")
	var sysState struct {
		Settings struct {
			AutoSyncEnabled     bool `json:"autoSyncEnabled"`
			AutoUpdateEnabled   bool `json:"autoUpdateEnabled"`
			AutoSyncIntervalMin int  `json:"autoSyncIntervalMinutes"`
		} `json:"settings"`
		Update struct {
			CurrentVersion  string `json:"currentVersion"`
			LatestVersion   string `json:"latestVersion"`
			UpdateAvailable bool   `json:"updateAvailable"`
		} `json:"update"`
	}
	_ = json.Unmarshal(sysB, &sysState)
	if !sysState.Update.UpdateAvailable || sysState.Update.LatestVersion != "v0.2.0" {
		t.Fatalf("expected background check to discover v0.2.0, got %+v", sysState.Update)
	}
	diskNow, _ := os.ReadFile(dummyExe)
	if !bytes.Equal(diskNow, origBin) {
		t.Fatal("binary was updated even though autoUpdateEnabled was false!")
	}

	// 2. Enable Auto-Sync (interval=5 units = 60ms) AND enable Background Auto-Update via PUT /api/system/settings!
	putRes, _ := doJSON(http.MethodPut, "/api/system/settings", `{"autoSyncEnabled":true,"autoSyncIntervalMinutes":5,"autoUpdateEnabled":true}`)
	if putRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on PUT /api/system/settings, got %d", putRes.StatusCode)
	}

	// Verify scheduled auto-sync fires automatically AND background self-updater installs v0.2.0 & signals restart!
	select {
	case ver := <-restartedCh:
		if ver != "v0.2.0" {
			t.Fatalf("expected self-update restart into v0.2.0, got %s", ver)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for background auto-update to install v0.2.0")
	}

	// Wait up to 500ms for at least one scheduled auto-sync tick to fire as well
	syncDeadline := time.Now().Add(600 * time.Millisecond)
	for driveScanHits.Load() <= baseScans && time.Now().Before(syncDeadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if driveScanHits.Load() <= baseScans {
		t.Fatalf("expected scheduled auto-sync to trigger Drive scan (> %d), got %d", baseScans, driveScanHits.Load())
	}

	updatedBin, _ := os.ReadFile(dummyExe)
	if !bytes.Equal(updatedBin, newBinPayload) {
		t.Fatalf("expected updated v0.2.0 binary on disk, got %q", string(updatedBin))
	}
}
