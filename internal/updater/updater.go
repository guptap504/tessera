package updater

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultRepo         = "guptap504/tessera"
	AndroidAPKAssetName = "tessera-android.apk"
)

type Config struct {
	Repo             string
	APIBaseURL       string // defaults to https://api.github.com
	CurrentVersion   string
	GOOS             string // defaults to runtime.GOOS
	GOARCH           string // defaults to runtime.GOARCH
	ExecutablePath   string // defaults to resolved os.Executable()
	HTTPClient       *http.Client
	VerifyBinaryExec bool
	CanApplyNow      func() bool
	OnChecked        func(checkedAt time.Time, latestVersion string)
	OnApplied        func(newVersion, exePath string)
}

type Status struct {
	CurrentVersion  string     `json:"currentVersion"`
	LatestVersion   string     `json:"latestVersion,omitempty"`
	ReleaseURL      string     `json:"releaseUrl,omitempty"`
	APKDownloadURL  string     `json:"apkDownloadUrl,omitempty"`
	IsAndroidAPK    bool       `json:"isAndroidApk,omitempty"`
	PublishedAt     *time.Time `json:"publishedAt,omitempty"`
	UpdateAvailable bool       `json:"updateAvailable"`
	IsDevBuild      bool       `json:"isDevBuild"`
	Checking        bool       `json:"checking"`
	Updating        bool       `json:"updating"`
	Stage           string     `json:"stage,omitempty"`
	LastCheckedAt   *time.Time `json:"lastCheckedAt,omitempty"`
	LastError       string     `json:"lastError,omitempty"`
}

type githubRelease struct {
	TagName     string        `json:"tag_name"`
	Draft       bool          `json:"draft"`
	Prerelease  bool          `json:"prerelease"`
	HTMLURL     string        `json:"html_url"`
	PublishedAt string        `json:"published_at"`
	Assets      []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type Manager struct {
	cfg        Config
	mu         sync.Mutex
	status     Status
	latestRel  *githubRelease
	opInFlight bool
}

func NewManager(cfg Config) *Manager {
	if strings.TrimSpace(cfg.Repo) == "" {
		cfg.Repo = DefaultRepo
	}
	if strings.TrimSpace(cfg.APIBaseURL) == "" {
		cfg.APIBaseURL = "https://api.github.com"
	}
	cfg.APIBaseURL = strings.TrimRight(cfg.APIBaseURL, "/")
	if strings.TrimSpace(cfg.CurrentVersion) == "" {
		cfg.CurrentVersion = "dev"
	}
	if cfg.GOOS == "" {
		cfg.GOOS = runtime.GOOS
	}
	if cfg.GOARCH == "" {
		cfg.GOARCH = runtime.GOARCH
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 2 * time.Minute}
	}
	if cfg.ExecutablePath == "" && cfg.GOOS != "android" {
		if exe, err := os.Executable(); err == nil {
			if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil {
				exe = resolved
			}
			cfg.ExecutablePath = exe
		}
	}
	if cfg.ExecutablePath != "" && cfg.GOOS != "android" {
		CleanupStaleOldBinary(cfg.ExecutablePath)
	}

	_, _, _, okSemver := ParseSemver(cfg.CurrentVersion)
	return &Manager{
		cfg: cfg,
		status: Status{
			CurrentVersion: cfg.CurrentVersion,
			IsAndroidAPK:   cfg.GOOS == "android",
			IsDevBuild:     !okSemver,
		},
	}
}

// CleanupStaleOldBinary removes any leftover "<exe>.old" left behind after a Windows self-update.
func CleanupStaleOldBinary(exePath string) {
	if exePath == "" {
		return
	}
	_ = os.Remove(exePath + ".old")
}

// ParseSemver extracts (major, minor, patch) from tags like "v0.1.0", "0.2.1", or git-describe "v0.1.0-3-ga42edeb".
func ParseSemver(raw string) (major, minor, patch int, ok bool) {
	v := strings.TrimSpace(raw)
	if v == "" || strings.HasPrefix(strings.ToLower(v), "dev") {
		return 0, 0, 0, false
	}
	v = strings.TrimPrefix(strings.TrimPrefix(v, "v"), "V")
	if idx := strings.IndexAny(v, "-+"); idx >= 0 {
		v = v[:idx]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, 0, 0, false
	}
	maj, err1 := strconv.Atoi(parts[0])
	minN, err2 := strconv.Atoi(parts[1])
	pat := 0
	var err3 error
	if len(parts) == 3 {
		pat, err3 = strconv.Atoi(parts[2])
	}
	if err1 != nil || err2 != nil || err3 != nil || maj < 0 || minN < 0 || pat < 0 {
		return 0, 0, 0, false
	}
	return maj, minN, pat, true
}

// IsNewerRelease returns true strictly when both versions are valid semver and latest > current.
func IsNewerRelease(current, latest string) bool {
	cMaj, cMin, cPat, okC := ParseSemver(current)
	lMaj, lMin, lPat, okL := ParseSemver(latest)
	if !okC || !okL {
		return false
	}
	if lMaj != cMaj {
		return lMaj > cMaj
	}
	if lMin != cMin {
		return lMin > cMin
	}
	return lPat > cPat
}

// ExpectedAssetName maps GOOS/GOARCH to the exact GitHub Release archive published by .github/workflows/build.yml.
func ExpectedAssetName(goos, goarch string) (archiveName, binaryName string, isZip bool, err error) {
	var osLabel string
	switch goos {
	case "darwin":
		osLabel = "macos"
		binaryName = "tessera"
	case "linux":
		osLabel = "linux"
		binaryName = "tessera"
	case "windows":
		osLabel = "windows"
		binaryName = "tessera.exe"
		isZip = true
	default:
		return "", "", false, fmt.Errorf("self-update unsupported on OS %q", goos)
	}

	switch goarch {
	case "amd64", "arm64":
	default:
		return "", "", false, fmt.Errorf("self-update unsupported on architecture %q", goarch)
	}

	ext := ".tar.gz"
	if isZip {
		ext = ".zip"
	}
	return fmt.Sprintf("tessera-%s-%s%s", osLabel, goarch, ext), binaryName, isZip, nil
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

func (m *Manager) SeedPersistedState(lastCheckedAt *time.Time, latestSeenVersion string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if lastCheckedAt != nil && m.status.LastCheckedAt == nil {
		t := *lastCheckedAt
		m.status.LastCheckedAt = &t
	}
	if latestSeenVersion != "" && m.status.LatestVersion == "" {
		m.status.LatestVersion = latestSeenVersion
		m.status.UpdateAvailable = IsNewerRelease(m.cfg.CurrentVersion, latestSeenVersion)
	}
}

func (m *Manager) setStage(stage string) {
	m.mu.Lock()
	m.status.Stage = stage
	m.mu.Unlock()
}

// CheckLatest queries GitHub's latest release endpoint and updates internal availability state.
func (m *Manager) CheckLatest(ctx context.Context) (Status, error) {
	m.mu.Lock()
	m.status.Checking = true
	m.status.LastError = ""
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.status.Checking = false
		m.mu.Unlock()
	}()

	rel, err := m.fetchLatestRelease(ctx)
	now := time.Now().UTC()

	m.mu.Lock()
	m.status.LastCheckedAt = &now
	if err != nil {
		m.status.LastError = err.Error()
		snap := m.status
		m.mu.Unlock()
		return snap, err
	}

	m.latestRel = rel
	m.status.LatestVersion = rel.TagName
	m.status.ReleaseURL = rel.HTMLURL
	m.status.APKDownloadURL = findAssetURL(rel, AndroidAPKAssetName)
	if rel.PublishedAt != "" {
		if pub, pErr := time.Parse(time.RFC3339, rel.PublishedAt); pErr == nil {
			m.status.PublishedAt = &pub
		}
	}
	m.status.UpdateAvailable = IsNewerRelease(m.cfg.CurrentVersion, rel.TagName)
	snap := m.status
	m.mu.Unlock()

	if m.cfg.OnChecked != nil {
		m.cfg.OnChecked(now, rel.TagName)
	}
	return snap, nil
}

func (m *Manager) fetchLatestRelease(ctx context.Context) (*githubRelease, error) {
	url := fmt.Sprintf("%s/repos/%s/releases/latest", m.cfg.APIBaseURL, m.cfg.Repo)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Tessera-Updater/"+m.cfg.CurrentVersion)

	resp, err := m.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reach GitHub Releases: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, errors.New("no published GitHub releases found yet")
	}
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("GitHub Releases HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var rel githubRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&rel); err != nil {
		return nil, fmt.Errorf("parse GitHub release JSON: %w", err)
	}
	if rel.Draft || rel.Prerelease || strings.TrimSpace(rel.TagName) == "" {
		return nil, errors.New("latest GitHub release is not a stable tagged release")
	}
	return &rel, nil
}

// ApplyLatest downloads, SHA-256-verifies, extracts, preflight-checks, and installs the latest GitHub Release binary.
// If allowFromDev is false, dev builds and already-up-to-date builds return nil without replacing the binary.
func (m *Manager) ApplyLatest(ctx context.Context, allowFromDev bool) (applied bool, newVersion string, err error) {
	m.mu.Lock()
	if m.opInFlight {
		m.mu.Unlock()
		return false, "", errors.New("an update operation is already in progress")
	}
	m.opInFlight = true
	m.status.Updating = true
	m.status.LastError = ""
	m.status.Stage = "Checking latest GitHub release…"
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.opInFlight = false
		m.status.Updating = false
		if err != nil {
			m.status.LastError = err.Error()
			m.status.Stage = ""
		}
		m.mu.Unlock()
	}()

	rel, err := m.fetchLatestRelease(ctx)
	if err != nil {
		return false, "", err
	}

	now := time.Now().UTC()
	_, _, _, isCurSemver := ParseSemver(m.cfg.CurrentVersion)
	isNewer := IsNewerRelease(m.cfg.CurrentVersion, rel.TagName)

	m.mu.Lock()
	m.latestRel = rel
	m.status.LastCheckedAt = &now
	m.status.LatestVersion = rel.TagName
	m.status.ReleaseURL = rel.HTMLURL
	m.status.UpdateAvailable = isNewer
	m.mu.Unlock()

	if m.cfg.OnChecked != nil {
		m.cfg.OnChecked(now, rel.TagName)
	}

	if !isNewer && !(allowFromDev && !isCurSemver) {
		m.setStage("")
		return false, rel.TagName, nil
	}

	if m.cfg.GOOS == "android" {
		return false, "", errors.New("on Android, install signed APK updates via the system package installer")
	}
	if m.cfg.ExecutablePath == "" {
		return false, "", errors.New("cannot determine current executable path for self-update")
	}

	archiveName, binName, isZip, err := ExpectedAssetName(m.cfg.GOOS, m.cfg.GOARCH)
	if err != nil {
		return false, "", err
	}

	var archiveURL, checksumsURL string
	for _, a := range rel.Assets {
		switch a.Name {
		case archiveName:
			archiveURL = a.BrowserDownloadURL
		case "checksums.txt":
			checksumsURL = a.BrowserDownloadURL
		}
	}
	if archiveURL == "" {
		return false, "", fmt.Errorf("release %s does not contain asset %s", rel.TagName, archiveName)
	}
	if checksumsURL == "" {
		return false, "", fmt.Errorf("release %s is missing checksums.txt for SHA-256 verification", rel.TagName)
	}

	m.setStage(fmt.Sprintf("Verifying checksum manifest for %s…", rel.TagName))
	expectedSHA, err := m.fetchExpectedChecksum(ctx, checksumsURL, archiveName)
	if err != nil {
		return false, "", err
	}

	exeDir := filepath.Dir(m.cfg.ExecutablePath)
	archiveTmp, err := os.CreateTemp(exeDir, ".tessera-update-archive-*")
	if err != nil {
		// If executable directory isn't writable, fall back to os.TempDir for archive download
		// before attempting atomic install (which will surface a clear permission error if needed).
		archiveTmp, err = os.CreateTemp("", "tessera-update-archive-*")
		if err != nil {
			return false, "", fmt.Errorf("create temp archive file: %w", err)
		}
	}
	archiveTmpPath := archiveTmp.Name()
	_ = archiveTmp.Close()
	defer os.Remove(archiveTmpPath)

	m.setStage(fmt.Sprintf("Downloading %s (%s)…", rel.TagName, archiveName))
	actualSHA, err := m.downloadWithSHA256(ctx, archiveURL, archiveTmpPath)
	if err != nil {
		return false, "", err
	}
	if !strings.EqualFold(actualSHA, expectedSHA) {
		return false, "", fmt.Errorf("SHA-256 checksum mismatch for %s (expected %s, got %s)", archiveName, expectedSHA, actualSHA)
	}

	m.setStage("Extracting verified executable…")
	stagedBinPath := fmt.Sprintf("%s.new.%d", m.cfg.ExecutablePath, os.Getpid())
	defer os.Remove(stagedBinPath)

	if isZip {
		err = extractBinaryFromZip(archiveTmpPath, binName, stagedBinPath)
	} else {
		err = extractBinaryFromTarGz(archiveTmpPath, binName, stagedBinPath)
	}
	if err != nil {
		return false, "", err
	}

	if m.cfg.VerifyBinaryExec {
		m.setStage("Verifying new executable…")
		vCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		out, vErr := exec.CommandContext(vCtx, stagedBinPath, "--version").CombinedOutput()
		cancel()
		if vErr != nil {
			return false, "", fmt.Errorf("new binary preflight check failed: %v (%s)", vErr, strings.TrimSpace(string(out)))
		}
	}

	if m.cfg.CanApplyNow != nil {
		waitDeadline := time.Now().Add(5 * time.Minute)
		for !m.cfg.CanApplyNow() {
			m.setStage("Waiting for active file upload or Drive sync to finish…")
			if time.Now().After(waitDeadline) {
				return false, "", errors.New("deferred self-update because uploads or Drive sync remained busy")
			}
			select {
			case <-ctx.Done():
				return false, "", ctx.Err()
			case <-time.After(1 * time.Second):
			}
		}
	}

	m.setStage(fmt.Sprintf("Installing %s and restarting…", rel.TagName))
	if err := replaceExecutable(m.cfg.ExecutablePath, stagedBinPath, m.cfg.GOOS == "windows"); err != nil {
		return false, "", fmt.Errorf("replace executable at %s: %w", m.cfg.ExecutablePath, err)
	}

	m.mu.Lock()
	m.cfg.CurrentVersion = rel.TagName
	m.status.CurrentVersion = rel.TagName
	m.status.UpdateAvailable = false
	m.status.IsDevBuild = false
	m.mu.Unlock()

	if m.cfg.OnApplied != nil {
		m.cfg.OnApplied(rel.TagName, m.cfg.ExecutablePath)
	}
	return true, rel.TagName, nil
}

func findAssetURL(rel *githubRelease, assetName string) string {
	if rel == nil {
		return ""
	}
	for _, a := range rel.Assets {
		if a.Name == assetName {
			return a.BrowserDownloadURL
		}
	}
	return ""
}

// DownloadVerifiedAPK downloads tessera-android.apk from the latest GitHub Release and verifies
// its SHA-256 checksum against checksums.txt before writing destPath for Android's PackageInstaller.
func (m *Manager) DownloadVerifiedAPK(ctx context.Context, destPath string) (newVersion string, err error) {
	if strings.TrimSpace(destPath) == "" {
		return "", errors.New("destination APK path is required")
	}

	m.mu.Lock()
	if m.opInFlight {
		m.mu.Unlock()
		return "", errors.New("an update download is already in progress")
	}
	m.opInFlight = true
	m.status.Updating = true
	m.status.LastError = ""
	m.status.Stage = "Checking latest GitHub release…"
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.opInFlight = false
		m.status.Updating = false
		if err != nil {
			m.status.LastError = err.Error()
		}
		m.status.Stage = ""
		m.mu.Unlock()
	}()

	rel, err := m.fetchLatestRelease(ctx)
	if err != nil {
		return "", err
	}

	now := time.Now().UTC()
	isNewer := IsNewerRelease(m.cfg.CurrentVersion, rel.TagName)
	apkURL := findAssetURL(rel, AndroidAPKAssetName)
	checksumsURL := findAssetURL(rel, "checksums.txt")

	m.mu.Lock()
	m.latestRel = rel
	m.status.LastCheckedAt = &now
	m.status.LatestVersion = rel.TagName
	m.status.ReleaseURL = rel.HTMLURL
	m.status.APKDownloadURL = apkURL
	m.status.UpdateAvailable = isNewer
	m.mu.Unlock()

	if m.cfg.OnChecked != nil {
		m.cfg.OnChecked(now, rel.TagName)
	}

	if apkURL == "" {
		return "", fmt.Errorf("release %s does not include %s", rel.TagName, AndroidAPKAssetName)
	}
	if checksumsURL == "" {
		return "", fmt.Errorf("release %s is missing checksums.txt for SHA-256 verification", rel.TagName)
	}

	m.setStage(fmt.Sprintf("Verifying SHA-256 manifest for %s…", rel.TagName))
	expectedSHA, err := m.fetchExpectedChecksum(ctx, checksumsURL, AndroidAPKAssetName)
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return "", fmt.Errorf("create APK staging directory: %w", err)
	}
	partPath := destPath + ".part"
	_ = os.Remove(partPath)
	defer os.Remove(partPath)

	m.setStage(fmt.Sprintf("Downloading %s (%s)…", rel.TagName, AndroidAPKAssetName))
	actualSHA, err := m.downloadWithSHA256(ctx, apkURL, partPath)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(actualSHA, expectedSHA) {
		return "", fmt.Errorf("APK SHA-256 checksum mismatch (expected %s, got %s)", expectedSHA, actualSHA)
	}

	m.setStage("Preparing Android package installer…")
	_ = os.Remove(destPath)
	if err := os.Rename(partPath, destPath); err != nil {
		return "", fmt.Errorf("finalize verified APK: %w", err)
	}
	_ = os.Chmod(destPath, 0o644)
	return rel.TagName, nil
}

func (m *Manager) fetchExpectedChecksum(ctx context.Context, checksumsURL, targetAssetName string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, checksumsURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Tessera-Updater/"+m.cfg.CurrentVersion)

	resp, err := m.cfg.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("download checksums.txt: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("checksums.txt HTTP %d", resp.StatusCode)
	}

	scanner := bufio.NewScanner(io.LimitReader(resp.Body, 256<<10))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		hashHex := strings.ToLower(strings.TrimSpace(fields[0]))
		fileField := filepath.Base(strings.TrimPrefix(strings.TrimSpace(fields[len(fields)-1]), "*"))
		if fileField == targetAssetName {
			if len(hashHex) != 64 {
				return "", fmt.Errorf("invalid SHA-256 digest length in checksums.txt for %s", targetAssetName)
			}
			if _, err := hex.DecodeString(hashHex); err != nil {
				return "", fmt.Errorf("malformed SHA-256 hex in checksums.txt for %s", targetAssetName)
			}
			return hashHex, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("asset %s not listed in checksums.txt", targetAssetName)
}

func (m *Manager) downloadWithSHA256(ctx context.Context, assetURL, destPath string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, assetURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Tessera-Updater/"+m.cfg.CurrentVersion)

	resp, err := m.cfg.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("download release archive: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("release archive HTTP %d", resp.StatusCode)
	}

	out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	hasher := sha256.New()
	const maxArchiveBytes = 128 << 20 // 128 MiB safety ceiling
	written, copyErr := io.Copy(io.MultiWriter(out, hasher), io.LimitReader(resp.Body, maxArchiveBytes+1))
	closeErr := out.Close()
	if copyErr != nil {
		return "", copyErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	if written > maxArchiveBytes {
		return "", errors.New("release archive exceeds 128 MiB safety limit")
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func extractBinaryFromTarGz(archivePath, targetName, destPath string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("open gzip archive: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar entry: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if filepath.Base(hdr.Name) == targetName {
			return writeExecutableFile(destPath, tr)
		}
	}
	return fmt.Errorf("binary %q not found inside tar.gz archive", targetName)
}

func extractBinaryFromZip(archivePath, targetName, destPath string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("open zip archive: %w", err)
	}
	defer zr.Close()

	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() {
			continue
		}
		if filepath.Base(zf.Name) == targetName {
			rc, err := zf.Open()
			if err != nil {
				return err
			}
			defer rc.Close()
			return writeExecutableFile(destPath, rc)
		}
	}
	return fmt.Errorf("binary %q not found inside zip archive", targetName)
}

func writeExecutableFile(destPath string, r io.Reader) error {
	out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	const maxBinBytes = 128 << 20
	n, copyErr := io.Copy(out, io.LimitReader(r, maxBinBytes+1))
	if copyErr != nil {
		_ = out.Close()
		_ = os.Remove(destPath)
		return copyErr
	}
	if n > maxBinBytes || n == 0 {
		_ = out.Close()
		_ = os.Remove(destPath)
		return errors.New("extracted binary has invalid file size")
	}
	_ = out.Sync()
	if err := out.Close(); err != nil {
		_ = os.Remove(destPath)
		return err
	}
	return os.Chmod(destPath, 0o755)
}

func replaceExecutable(currentExe, stagedNewExe string, isWindows bool) error {
	if isWindows {
		oldExe := currentExe + ".old"
		_ = os.Remove(oldExe)
		if err := os.Rename(currentExe, oldExe); err != nil {
			return err
		}
		if err := os.Rename(stagedNewExe, currentExe); err != nil {
			// Rollback so original executable remains intact
			_ = os.Rename(oldExe, currentExe)
			return err
		}
		return nil
	}
	return os.Rename(stagedNewExe, currentExe)
}
