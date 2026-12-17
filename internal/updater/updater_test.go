package updater_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tessera/internal/updater"
)

func buildTarGzAsset(t *testing.T, binName string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name: binName,
		Mode: 0o755,
		Size: int64(len(content)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatalf("tar header: %v", err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatalf("tar write: %v", err)
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func buildZipAsset(t *testing.T, binName string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(binName)
	if err != nil {
		t.Fatalf("zip create: %v", err)
	}
	if _, err := w.Write(content); err != nil {
		t.Fatalf("zip write: %v", err)
	}
	_ = zw.Close()
	return buf.Bytes()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestSemverAndExpectedAssetNames(t *testing.T) {
	if !updater.IsNewerRelease("v0.1.0", "v0.2.0") {
		t.Fatal("expected v0.2.0 > v0.1.0")
	}
	if !updater.IsNewerRelease("v0.1.0-4-ga42edeb", "v0.1.1") {
		t.Fatal("expected v0.1.1 > git-describe v0.1.0-4-ga42edeb")
	}
	if updater.IsNewerRelease("v0.1.0-4-ga42edeb", "v0.1.0") {
		t.Fatal("expected git-describe v0.1.0-4-ga42edeb not to be older than v0.1.0")
	}
	if updater.IsNewerRelease("dev", "v0.2.0") {
		t.Fatal("expected dev build not to report automatic semver overwrite")
	}
	if updater.IsNewerRelease("v1.2.0", "v1.1.9") {
		t.Fatal("expected v1.1.9 not newer than v1.2.0")
	}

	arch, bin, isZip, err := updater.ExpectedAssetName("darwin", "arm64")
	if err != nil || arch != "tessera-macos-arm64.tar.gz" || bin != "tessera" || isZip {
		t.Fatalf("unexpected darwin/arm64 mapping: %s %s %v %v", arch, bin, isZip, err)
	}
	archW, binW, isZipW, errW := updater.ExpectedAssetName("windows", "amd64")
	if errW != nil || archW != "tessera-windows-amd64.zip" || binW != "tessera.exe" || !isZipW {
		t.Fatalf("unexpected windows/amd64 mapping: %s %s %v %v", archW, binW, isZipW, errW)
	}
}

func TestSelfUpdaterChecksumVerificationAndAtomicSwap(t *testing.T) {
	newMacBin := []byte("#!/bin/sh\necho 'tessera v0.2.0'\n")
	newWinBin := []byte("MZ-mock-windows-v0.2.0-binary")
	macTarGz := buildTarGzAsset(t, "tessera", newMacBin)
	winZip := buildZipAsset(t, "tessera.exe", newWinBin)

	tamperChecksums := true

	var ghSrv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/guptap504/tessera/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name":     "v0.2.0",
			"draft":        false,
			"prerelease":   false,
			"html_url":     ghSrv.URL + "/releases/tag/v0.2.0",
			"published_at": "2026-12-15T12:00:00Z",
			"assets": []map[string]any{
				{
					"name":                 "tessera-macos-arm64.tar.gz",
					"browser_download_url": ghSrv.URL + "/download/tessera-macos-arm64.tar.gz",
				},
				{
					"name":                 "tessera-windows-amd64.zip",
					"browser_download_url": ghSrv.URL + "/download/tessera-windows-amd64.zip",
				},
				{
					"name":                 "checksums.txt",
					"browser_download_url": ghSrv.URL + "/download/checksums.txt",
				},
			},
		})
	})
	mux.HandleFunc("GET /download/tessera-macos-arm64.tar.gz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(macTarGz)
	})
	mux.HandleFunc("GET /download/tessera-windows-amd64.zip", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(winZip)
	})
	mux.HandleFunc("GET /download/checksums.txt", func(w http.ResponseWriter, _ *http.Request) {
		macHash := sha256Hex(macTarGz)
		if tamperChecksums {
			macHash = strings.Repeat("0", 64)
		}
		winHash := sha256Hex(winZip)
		fmt.Fprintf(w, "%s  tessera-macos-arm64.tar.gz\n%s  tessera-windows-amd64.zip\n", macHash, winHash)
	})

	ghSrv = httptest.NewServer(mux)
	defer ghSrv.Close()

	tmpDir := t.TempDir()
	macExe := filepath.Join(tmpDir, "tessera")
	origContent := []byte("original-v0.1.0-binary")
	if err := os.WriteFile(macExe, origContent, 0o755); err != nil {
		t.Fatalf("write dummy exe: %v", err)
	}

	var appliedVersion string
	mgr := updater.NewManager(updater.Config{
		Repo:             "guptap504/tessera",
		APIBaseURL:       ghSrv.URL,
		CurrentVersion:   "v0.1.0",
		GOOS:             "darwin",
		GOARCH:           "arm64",
		ExecutablePath:   macExe,
		VerifyBinaryExec: true,
		OnApplied: func(newVersion, _ string) {
			appliedVersion = newVersion
		},
	})

	// 1. Tampered SHA-256 checksum MUST fail closed without modifying original executable
	applied, _, err := mgr.ApplyLatest(context.Background(), false)
	if err == nil || applied {
		t.Fatalf("expected SHA-256 mismatch error, got applied=%v err=%v", applied, err)
	}
	diskBytes, _ := os.ReadFile(macExe)
	if !bytes.Equal(diskBytes, origContent) {
		t.Fatal("original executable was modified despite checksum failure!")
	}

	// 2. Valid SHA-256 checksum + passing `--version` preflight replaces executable atomically
	tamperChecksums = false
	applied, ver, err := mgr.ApplyLatest(context.Background(), false)
	if err != nil || !applied || ver != "v0.2.0" || appliedVersion != "v0.2.0" {
		t.Fatalf("expected successful v0.2.0 self-update, got applied=%v ver=%q err=%v", applied, ver, err)
	}
	diskBytes, _ = os.ReadFile(macExe)
	if !bytes.Equal(diskBytes, newMacBin) {
		t.Fatalf("expected updated binary on disk, got %q", string(diskBytes))
	}

	// 3. Windows .zip + .old rename swap flow
	winExe := filepath.Join(tmpDir, "tessera.exe")
	if err := os.WriteFile(winExe, origContent, 0o755); err != nil {
		t.Fatalf("write win exe: %v", err)
	}
	winMgr := updater.NewManager(updater.Config{
		Repo:             "guptap504/tessera",
		APIBaseURL:       ghSrv.URL,
		CurrentVersion:   "v0.1.0",
		GOOS:             "windows",
		GOARCH:           "amd64",
		ExecutablePath:   winExe,
		VerifyBinaryExec: false, // MZ mock binary cannot exec on macOS/Linux test host
	})
	wApplied, wVer, wErr := winMgr.ApplyLatest(context.Background(), false)
	if wErr != nil || !wApplied || wVer != "v0.2.0" {
		t.Fatalf("expected Windows zip self-update to succeed, got applied=%v ver=%q err=%v", wApplied, wVer, wErr)
	}
	winBytes, _ := os.ReadFile(winExe)
	if !bytes.Equal(winBytes, newWinBin) {
		t.Fatalf("expected updated Windows binary, got %q", string(winBytes))
	}
	if _, err := os.Stat(winExe + ".old"); err != nil {
		t.Fatalf("expected tessera.exe.old backup before restart cleanup: %v", err)
	}
	updater.CleanupStaleOldBinary(winExe)
	if _, err := os.Stat(winExe + ".old"); !os.IsNotExist(err) {
		t.Fatal("expected CleanupStaleOldBinary to remove tessera.exe.old")
	}
}

type handlerTransport struct {
	h http.Handler
}

func (tr handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	tr.h.ServeHTTP(rec, req)
	res := rec.Result()
	res.Request = req
	return res, nil
}

func TestDownloadVerifiedAndroidAPK(t *testing.T) {
	apkBytes := []byte("PK\x03\x04-mock-signed-tessera-android-v0.3.0.apk")
	tamper := true

	const base = "http://mock-gh.internal"
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/guptap504/tessera/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name":     "v0.3.0",
			"draft":        false,
			"prerelease":   false,
			"html_url":     base + "/releases/tag/v0.3.0",
			"published_at": "2026-12-17T12:00:00Z",
			"assets": []map[string]any{
				{
					"name":                 "tessera-android.apk",
					"browser_download_url": base + "/dl/tessera-android.apk",
				},
				{
					"name":                 "checksums.txt",
					"browser_download_url": base + "/dl/checksums.txt",
				},
			},
		})
	})
	mux.HandleFunc("GET /dl/tessera-android.apk", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(apkBytes)
	})
	mux.HandleFunc("GET /dl/checksums.txt", func(w http.ResponseWriter, _ *http.Request) {
		hash := sha256Hex(apkBytes)
		if tamper {
			hash = strings.Repeat("f", 64)
		}
		fmt.Fprintf(w, "%s  tessera-android.apk\n", hash)
	})

	mgr := updater.NewManager(updater.Config{
		Repo:           "guptap504/tessera",
		APIBaseURL:     base,
		CurrentVersion: "v0.2.0",
		GOOS:           "android",
		GOARCH:         "arm64",
		HTTPClient:     &http.Client{Transport: handlerTransport{h: mux}},
	})

	if !mgr.Status().IsAndroidAPK {
		t.Fatal("expected IsAndroidAPK=true on GOOS=android")
	}

	destAPK := filepath.Join(t.TempDir(), "updates", "tessera-update.apk")

	// 1. Tampered checksum must fail closed without leaving an APK file behind
	if _, err := mgr.DownloadVerifiedAPK(context.Background(), destAPK); err == nil {
		t.Fatal("expected checksum mismatch error on tampered APK")
	}
	if _, err := os.Stat(destAPK); !os.IsNotExist(err) {
		t.Fatal("expected no APK file written when SHA-256 verification fails")
	}

	// 2. Valid SHA-256 checksum writes verified APK ready for Android PackageInstaller
	tamper = false
	ver, err := mgr.DownloadVerifiedAPK(context.Background(), destAPK)
	if err != nil || ver != "v0.3.0" {
		t.Fatalf("expected verified v0.3.0 APK download, got ver=%q err=%v", ver, err)
	}
	gotBytes, err := os.ReadFile(destAPK)
	if err != nil || !bytes.Equal(gotBytes, apkBytes) {
		t.Fatalf("expected verified APK bytes on disk, err=%v", err)
	}
}
