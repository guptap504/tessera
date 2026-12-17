package service

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	macLabel         = "io.tessera.drive"
	linuxUnitName    = "tessera.service"
	windowsTaskName  = "TesseraDrive"
	shellBlockStart  = "# >>> tessera path >>>"
	shellBlockEnd    = "# <<< tessera path <<<"
)

// Options configures how Tessera is registered as an OS background service.
type Options struct {
	GOOS          string // defaults to runtime.GOOS
	SourceBinPath string // defaults to os.Executable()
	Addr          string
	DataDir       string
	Tailscale     bool
	TailscaleOnly bool
	MaxUploadGB   int64
}

type ResolvedPaths struct {
	InstallBinPath string
	DataDir        string
	ConfigPath     string
	LogPath        string
	PathNote       string
}

// ResolvePaths determines stable OS-appropriate installation and data directories
// so deleting the downloaded binary from ~/Downloads never breaks the background service.
func ResolvePaths(opts Options) (ResolvedPaths, error) {
	goos := opts.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ResolvedPaths{}, fmt.Errorf("resolve user home dir: %w", err)
	}

	var baseDir, binName, configPath string
	switch goos {
	case "darwin":
		baseDir = filepath.Join(home, "Library", "Application Support", "Tessera")
		binName = "tessera"
		configPath = filepath.Join(home, "Library", "LaunchAgents", macLabel+".plist")
	case "linux":
		if os.Geteuid() == 0 {
			baseDir = "/var/lib/tessera"
			binName = "tessera"
			configPath = filepath.Join("/etc/systemd/system", linuxUnitName)
		} else {
			baseDir = filepath.Join(home, ".local", "share", "tessera")
			binName = "tessera"
			configPath = filepath.Join(home, ".config", "systemd", "user", linuxUnitName)
		}
	case "windows":
		localAppData := os.Getenv("LOCALAPPDATA")
		if localAppData == "" {
			localAppData = filepath.Join(home, "AppData", "Local")
		}
		baseDir = filepath.Join(localAppData, "Tessera")
		binName = "tessera.exe"
		configPath = filepath.Join(baseDir, "launch-hidden.vbs")
	default:
		return ResolvedPaths{}, fmt.Errorf("unsupported operating system for service management: %s", goos)
	}

	installBin := filepath.Join(baseDir, "bin", binName)
	if goos == "linux" && os.Geteuid() == 0 {
		installBin = "/usr/local/bin/tessera"
	}

	dataDir := strings.TrimSpace(opts.DataDir)
	if dataDir == "" {
		defaultOSData := filepath.Join(baseDir, "data")
		// If the permanent OS service vault already exists, keep using it across upgrades
		_, hasLegacyDB := os.Stat(filepath.Join(defaultOSData, "tessera.db"))
		_, hasUsersDir := os.Stat(filepath.Join(defaultOSData, "users"))
		if hasLegacyDB == nil || hasUsersDir == nil {
			dataDir = defaultOSData
		} else if info, err := os.Stat("./data"); err == nil && info.IsDir() {
			// Otherwise preserve an existing ./data directory if the user configured accounts locally first
			if abs, err := filepath.Abs("./data"); err == nil {
				dataDir = abs
			}
		}
		if dataDir == "" {
			dataDir = defaultOSData
		}
	} else {
		abs, err := filepath.Abs(dataDir)
		if err != nil {
			return ResolvedPaths{}, err
		}
		dataDir = abs
	}

	return ResolvedPaths{
		InstallBinPath: installBin,
		DataDir:        dataDir,
		ConfigPath:     configPath,
		LogPath:        filepath.Join(dataDir, "service.log"),
	}, nil
}

// BuildServiceArgs constructs the CLI flags passed to the background daemon process.
func BuildServiceArgs(opts Options, dataDir string) []string {
	addr := opts.Addr
	if addr == "" {
		addr = "127.0.0.1:8480"
	}
	args := []string{"-addr", addr, "-data", dataDir}
	if opts.Tailscale {
		args = append(args, "-tailscale")
	} else if opts.TailscaleOnly {
		args = append(args, "-tailscale-only")
	}
	if opts.MaxUploadGB > 0 && opts.MaxUploadGB != 15 {
		args = append(args, "-max-upload-gb", fmt.Sprintf("%d", opts.MaxUploadGB))
	}
	return args
}

// RenderMacPlist generates the launchd LaunchAgent XML plist.
func RenderMacPlist(binPath string, args []string, dataDir, logPath string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0">` + "\n<dict>\n")
	b.WriteString("\t<key>Label</key>\n\t<string>" + macLabel + "</string>\n")
	b.WriteString("\t<key>ProgramArguments</key>\n\t<array>\n")
	b.WriteString("\t\t<string>" + xmlEscape(binPath) + "</string>\n")
	for _, a := range args {
		b.WriteString("\t\t<string>" + xmlEscape(a) + "</string>\n")
	}
	b.WriteString("\t</array>\n")
	b.WriteString("\t<key>WorkingDirectory</key>\n\t<string>" + xmlEscape(dataDir) + "</string>\n")
	b.WriteString("\t<key>RunAtLoad</key>\n\t<true/>\n")
	b.WriteString("\t<key>KeepAlive</key>\n\t<true/>\n")
	b.WriteString("\t<key>StandardOutPath</key>\n\t<string>" + xmlEscape(logPath) + "</string>\n")
	b.WriteString("\t<key>StandardErrorPath</key>\n\t<string>" + xmlEscape(logPath) + "</string>\n")
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

// RenderSystemdUnit generates a Linux systemd service unit file.
func RenderSystemdUnit(binPath string, args []string, dataDir string, isRoot bool) string {
	quotedArgs := make([]string, 0, len(args)+1)
	quotedArgs = append(quotedArgs, systemdQuote(binPath))
	for _, a := range args {
		quotedArgs = append(quotedArgs, systemdQuote(a))
	}
	wantedBy := "default.target"
	if isRoot {
		wantedBy = "multi-user.target"
	}
	return fmt.Sprintf(`[Unit]
Description=Tessera Unified Google Drive Web Service
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=%s
WorkingDirectory=%s
Restart=always
RestartSec=3

[Install]
WantedBy=%s
`, strings.Join(quotedArgs, " "), dataDir, wantedBy)
}

// RenderWindowsVBScript generates a windowless background launcher for Windows Task Scheduler.
func RenderWindowsVBScript(binPath string, args []string, dataDir string) string {
	escapeVBS := func(s string) string {
		return strings.ReplaceAll(s, `"`, `""`)
	}
	var cmdParts []string
	cmdParts = append(cmdParts, `""`+escapeVBS(binPath)+`""`)
	for _, a := range args {
		if strings.ContainsAny(a, " \t") {
			cmdParts = append(cmdParts, `""`+escapeVBS(a)+`""`)
		} else {
			cmdParts = append(cmdParts, escapeVBS(a))
		}
	}
	return fmt.Sprintf(
		"Set sh = CreateObject(\"WScript.Shell\")\r\nsh.CurrentDirectory = \"%s\"\r\nsh.Run \"%s\", 0, False\r\n",
		escapeVBS(dataDir),
		strings.Join(cmdParts, " "),
	)
}

// Install copies the Tessera executable to a stable path, writes the OS service configuration,
// enables start-on-login/boot, and starts the background service immediately.
func Install(opts Options) (ResolvedPaths, error) {
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	srcBin := opts.SourceBinPath
	if srcBin == "" {
		exe, err := os.Executable()
		if err != nil {
			return ResolvedPaths{}, fmt.Errorf("locate current executable: %w", err)
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		srcBin = exe
	}

	paths, err := ResolvePaths(opts)
	if err != nil {
		return ResolvedPaths{}, err
	}

	if err := os.MkdirAll(filepath.Dir(paths.InstallBinPath), 0o755); err != nil {
		return paths, fmt.Errorf("create binary dir: %w", err)
	}
	if err := os.MkdirAll(paths.DataDir, 0o700); err != nil {
		return paths, fmt.Errorf("create data dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.ConfigPath), 0o755); err != nil {
		return paths, fmt.Errorf("create service config dir: %w", err)
	}

	// Stop any currently running service process BEFORE replacing the executable so in-place upgrades work in one command
	switch opts.GOOS {
	case "darwin":
		_ = exec.Command("launchctl", "unload", paths.ConfigPath).Run()
	case "windows":
		stopOtherWindowsTesseraProcs(os.Getpid())
	}

	if err := copyBinaryAtomically(srcBin, paths.InstallBinPath); err != nil {
		return paths, fmt.Errorf("install binary to %s: %w", paths.InstallBinPath, err)
	}

	args := BuildServiceArgs(opts, paths.DataDir)

	switch opts.GOOS {
	case "darwin":
		plist := RenderMacPlist(paths.InstallBinPath, args, paths.DataDir, paths.LogPath)
		if err := os.WriteFile(paths.ConfigPath, []byte(plist), 0o644); err != nil {
			return paths, fmt.Errorf("write launchd plist: %w", err)
		}
		if out, err := exec.Command("launchctl", "load", "-w", paths.ConfigPath).CombinedOutput(); err != nil {
			return paths, fmt.Errorf("launchctl load failed: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		paths.PathNote = ensureUnixCLIOnPath(paths.InstallBinPath)

	case "linux":
		isRoot := os.Geteuid() == 0
		unit := RenderSystemdUnit(paths.InstallBinPath, args, paths.DataDir, isRoot)
		if err := os.WriteFile(paths.ConfigPath, []byte(unit), 0o644); err != nil {
			return paths, fmt.Errorf("write systemd unit: %w", err)
		}
		if err := runSystemctl(isRoot, "daemon-reload"); err != nil {
			return paths, err
		}
		if err := runSystemctl(isRoot, "enable", linuxUnitName); err != nil {
			return paths, err
		}
		// Use restart so both fresh installs and upgrades from an already-running version launch the new binary
		if err := runSystemctl(isRoot, "restart", linuxUnitName); err != nil {
			return paths, err
		}
		if isRoot {
			paths.PathNote = "/usr/local/bin/tessera (in PATH)"
		} else {
			paths.PathNote = ensureUnixCLIOnPath(paths.InstallBinPath)
		}

	case "windows":
		vbs := RenderWindowsVBScript(paths.InstallBinPath, args, paths.DataDir)
		if err := os.WriteFile(paths.ConfigPath, []byte(vbs), 0o644); err != nil {
			return paths, fmt.Errorf("write windows launcher: %w", err)
		}
		tr := fmt.Sprintf(`wscript.exe "%s"`, paths.ConfigPath)
		if out, err := exec.Command("schtasks", "/Create", "/TN", windowsTaskName, "/TR", tr, "/SC", "ONLOGON", "/F").CombinedOutput(); err != nil {
			return paths, fmt.Errorf("schtasks register failed: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		stopOtherWindowsTesseraProcs(os.Getpid())
		if err := exec.Command("wscript.exe", paths.ConfigPath).Start(); err != nil {
			return paths, fmt.Errorf("start background task: %w", err)
		}
		winBinDir := filepath.Dir(paths.InstallBinPath)
		if err := ensureWindowsUserPath(winBinDir); err == nil {
			paths.PathNote = winBinDir + " (added to User PATH — open a new terminal to run `tessera` anywhere)"
		}
	}

	return paths, nil
}

func Uninstall(opts Options) error {
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	paths, err := ResolvePaths(opts)
	if err != nil {
		return err
	}

	switch opts.GOOS {
	case "darwin":
		_ = exec.Command("launchctl", "unload", "-w", paths.ConfigPath).Run()
		_ = os.Remove(paths.ConfigPath)
		removeUnixCLIPATH(paths.InstallBinPath)
	case "linux":
		isRoot := os.Geteuid() == 0
		_ = runSystemctl(isRoot, "disable", "--now", linuxUnitName)
		_ = os.Remove(paths.ConfigPath)
		_ = runSystemctl(isRoot, "daemon-reload")
		if !isRoot {
			removeUnixCLIPATH(paths.InstallBinPath)
		}
	case "windows":
		_ = exec.Command("schtasks", "/Delete", "/TN", windowsTaskName, "/F").Run()
		stopOtherWindowsTesseraProcs(os.Getpid())
		_ = os.Remove(paths.ConfigPath)
		_ = removeWindowsUserPath(filepath.Dir(paths.InstallBinPath))
	}
	return nil
}

func Start(opts Options) error {
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	paths, err := ResolvePaths(opts)
	if err != nil {
		return err
	}
	switch opts.GOOS {
	case "darwin":
		if _, err := os.Stat(paths.ConfigPath); err != nil {
			return errors.New("service is not installed yet (run `tessera service install` first)")
		}
		_ = exec.Command("launchctl", "load", "-w", paths.ConfigPath).Run()
		return exec.Command("launchctl", "start", macLabel).Run()
	case "linux":
		return runSystemctl(os.Geteuid() == 0, "start", linuxUnitName)
	case "windows":
		if _, err := os.Stat(paths.ConfigPath); err != nil {
			return errors.New("service is not installed yet (run `tessera service install` first)")
		}
		return exec.Command("wscript.exe", paths.ConfigPath).Start()
	default:
		return fmt.Errorf("unsupported OS: %s", opts.GOOS)
	}
}

func Stop(opts Options) error {
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	paths, err := ResolvePaths(opts)
	if err != nil {
		return err
	}
	switch opts.GOOS {
	case "darwin":
		out, err := exec.Command("launchctl", "unload", paths.ConfigPath).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%v (%s)", err, strings.TrimSpace(string(out)))
		}
		return nil
	case "linux":
		return runSystemctl(os.Geteuid() == 0, "stop", linuxUnitName)
	case "windows":
		out, err := exec.Command(
			"taskkill",
			"/F",
			"/FI", "IMAGENAME eq tessera.exe",
			"/FI", fmt.Sprintf("PID ne %d", os.Getpid()),
		).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%v (%s)", err, strings.TrimSpace(string(out)))
		}
		return nil
	default:
		return fmt.Errorf("unsupported OS: %s", opts.GOOS)
	}
}

func Status(opts Options) (string, error) {
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	paths, err := ResolvePaths(opts)
	if err != nil {
		return "", err
	}
	switch opts.GOOS {
	case "darwin":
		if _, err := os.Stat(paths.ConfigPath); errors.Is(err, os.ErrNotExist) {
			return "Not installed (plist missing at " + paths.ConfigPath + ")", nil
		}
		out, err := exec.Command("launchctl", "list", macLabel).CombinedOutput()
		if err != nil {
			return "Installed (stopped) — " + paths.ConfigPath, nil
		}
		return "Running (" + macLabel + ")\n" + strings.TrimSpace(string(out)), nil
	case "linux":
		args := []string{"status", "--no-pager", linuxUnitName}
		if os.Geteuid() != 0 {
			args = append([]string{"--user"}, args...)
		}
		out, err := exec.Command("systemctl", args...).CombinedOutput()
		if err != nil && len(out) == 0 {
			return "Not running / not installed", nil
		}
		return strings.TrimSpace(string(out)), nil
	case "windows":
		out, err := exec.Command("schtasks", "/Query", "/TN", windowsTaskName).CombinedOutput()
		if err != nil {
			return "Not installed", nil
		}
		procOut, _ := exec.Command("tasklist", "/FI", "IMAGENAME eq tessera.exe").CombinedOutput()
		return strings.TrimSpace(string(out)) + "\n\n" + strings.TrimSpace(string(procOut)), nil
	default:
		return "", fmt.Errorf("unsupported OS: %s", opts.GOOS)
	}
}

func runSystemctl(isRoot bool, args ...string) error {
	fullArgs := args
	if !isRoot {
		fullArgs = append([]string{"--user"}, args...)
	}
	out, err := exec.Command("systemctl", fullArgs...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %s: %v (%s)", strings.Join(fullArgs, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func copyBinaryAtomically(src, dst string) error {
	cleanSrc, err1 := filepath.Abs(src)
	cleanDst, err2 := filepath.Abs(dst)
	if err1 == nil && err2 == nil && cleanSrc == cleanDst {
		return nil
	}

	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}

	// Retry rename briefly on Windows in case a stopped process handle takes a few milliseconds to release
	var renameErr error
	for attempt := 0; attempt < 10; attempt++ {
		renameErr = os.Rename(tmp, dst)
		if renameErr == nil {
			return nil
		}
		time.Sleep(80 * time.Millisecond)
	}
	_ = os.Remove(tmp)
	return renameErr
}

func stopOtherWindowsTesseraProcs(selfPID int) {
	_ = exec.Command(
		"taskkill",
		"/F",
		"/FI", "IMAGENAME eq tessera.exe",
		"/FI", fmt.Sprintf("PID ne %d", selfPID),
	).Run()
}

// --- Cross-Platform User PATH Management ---

func normalizeWinDir(p string) string {
	return strings.TrimRight(strings.TrimSpace(p), `\/`)
}

// MergeWindowsUserPath idempotently appends targetDir to a semicolon-separated Windows User Path string.
func MergeWindowsUserPath(currentUserPath, targetDir string) (updated string, changed bool) {
	cleanTarget := normalizeWinDir(targetDir)
	if cleanTarget == "" {
		return currentUserPath, false
	}
	var kept []string
	for _, raw := range strings.Split(currentUserPath, ";") {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if strings.EqualFold(normalizeWinDir(trimmed), cleanTarget) {
			return currentUserPath, false
		}
		kept = append(kept, trimmed)
	}
	kept = append(kept, cleanTarget)
	return strings.Join(kept, ";"), true
}

// StripWindowsUserPath removes targetDir case-insensitively from a semicolon-separated Windows User Path string.
func StripWindowsUserPath(currentUserPath, targetDir string) (updated string, changed bool) {
	cleanTarget := normalizeWinDir(targetDir)
	if cleanTarget == "" || strings.TrimSpace(currentUserPath) == "" {
		return currentUserPath, false
	}
	var kept []string
	for _, raw := range strings.Split(currentUserPath, ";") {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if strings.EqualFold(normalizeWinDir(trimmed), cleanTarget) {
			changed = true
			continue
		}
		kept = append(kept, trimmed)
	}
	return strings.Join(kept, ";"), changed
}

func ensureWindowsUserPath(binDir string) error {
	// Reads ONLY the User-scoped Path (HKCU\Environment\Path), appends TESSERA_BIN_DIR if missing,
	// and writes back via SetEnvironmentVariable(..., 'User') which broadcasts WM_SETTINGCHANGE automatically.
	const psScript = `
$dir = $env:TESSERA_BIN_DIR.Trim().TrimEnd('\')
if (-not $dir) { exit 0 }
$cur = [Environment]::GetEnvironmentVariable('Path', 'User')
$parts = @()
if ($cur) { $parts = $cur.Split(';') | Where-Object { $_.Trim() -ne '' } }
foreach ($p in $parts) {
  if ($p.Trim().TrimEnd('\') -ieq $dir) { exit 0 }
}
$updated = (($parts + $dir) -join ';')
[Environment]::SetEnvironmentVariable('Path', $updated, 'User')
`
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", psScript)
	cmd.Env = append(os.Environ(), "TESSERA_BIN_DIR="+binDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("update Windows User PATH: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func removeWindowsUserPath(binDir string) error {
	const psScript = `
$dir = $env:TESSERA_BIN_DIR.Trim().TrimEnd('\')
if (-not $dir) { exit 0 }
$cur = [Environment]::GetEnvironmentVariable('Path', 'User')
if (-not $cur) { exit 0 }
$kept = @($cur.Split(';') | Where-Object { $_.Trim() -ne '' -and ($_.Trim().TrimEnd('\') -ine $dir) })
$updated = ($kept -join ';')
if ($updated -ne $cur) {
  [Environment]::SetEnvironmentVariable('Path', $updated, 'User')
}
`
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", psScript)
	cmd.Env = append(os.Environ(), "TESSERA_BIN_DIR="+binDir)
	_, err := cmd.CombinedOutput()
	return err
}

// UpsertShellProfilePathBlock adds or updates a managed PATH block inside a Unix shell profile text.
func UpsertShellProfilePathBlock(existingContent, binDirExpr string) string {
	cleaned := StripShellProfilePathBlock(existingContent)
	block := fmt.Sprintf("%s\nexport PATH=\"%s:$PATH\"\n%s\n", shellBlockStart, binDirExpr, shellBlockEnd)
	if cleaned == "" {
		return block
	}
	if !strings.HasSuffix(cleaned, "\n") {
		cleaned += "\n"
	}
	return cleaned + "\n" + block
}

// StripShellProfilePathBlock removes the managed `# >>> tessera path >>> ... # <<< tessera path <<<` block.
func StripShellProfilePathBlock(existingContent string) string {
	startIdx := strings.Index(existingContent, shellBlockStart)
	if startIdx < 0 {
		return existingContent
	}
	endIdx := strings.Index(existingContent[startIdx:], shellBlockEnd)
	if endIdx < 0 {
		return existingContent
	}
	afterEnd := startIdx + endIdx + len(shellBlockEnd)
	if afterEnd < len(existingContent) && existingContent[afterEnd] == '\r' {
		afterEnd++
	}
	if afterEnd < len(existingContent) && existingContent[afterEnd] == '\n' {
		afterEnd++
	}
	prefix := strings.TrimRight(existingContent[:startIdx], "\r\n")
	suffix := existingContent[afterEnd:]
	if prefix == "" {
		return strings.TrimLeft(suffix, "\r\n")
	}
	if suffix == "" {
		return prefix + "\n"
	}
	return prefix + "\n" + suffix
}

func isDirInCurrentPATH(dir string) bool {
	cleanTarget := filepath.Clean(dir)
	for _, entry := range filepath.SplitList(os.Getenv("PATH")) {
		if entry != "" && filepath.Clean(entry) == cleanTarget {
			return true
		}
	}
	return false
}

func tryCreateSymlink(targetBin, linkPath string) error {
	if existingTarget, err := os.Readlink(linkPath); err == nil {
		if existingTarget == targetBin {
			return nil
		}
		_ = os.Remove(linkPath)
	} else if info, statErr := os.Lstat(linkPath); statErr == nil {
		// Don't clobber an unrelated regular binary in /usr/local/bin or /opt/homebrew/bin unless it's already ours
		if info.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("%s already exists and is not a symlink", linkPath)
		}
		_ = os.Remove(linkPath)
	}
	return os.Symlink(targetBin, linkPath)
}

func ensureUnixCLIOnPath(installBinPath string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}

	// 1. Prefer symlinking into a writable directory ALREADY on the user's current PATH (/opt/homebrew/bin, /usr/local/bin, ~/.local/bin)
	preferredDirs := []string{
		filepath.Join(home, ".local", "bin"),
		"/opt/homebrew/bin",
		"/usr/local/bin",
	}
	for _, dir := range preferredDirs {
		if !isDirInCurrentPATH(dir) {
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			continue
		}
		linkPath := filepath.Join(dir, "tessera")
		if err := tryCreateSymlink(installBinPath, linkPath); err == nil {
			return linkPath + " (in PATH — run `tessera` from any terminal)"
		}
	}

	// 2. Otherwise symlink into ~/.local/bin/tessera and add a managed PATH export block to user's shell rc file(s)
	localBin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(localBin, 0o755); err != nil {
		return ""
	}
	linkPath := filepath.Join(localBin, "tessera")
	if err := tryCreateSymlink(installBinPath, linkPath); err != nil {
		return ""
	}

	for _, rcPath := range candidateUnixShellProfiles(home) {
		raw, _ := os.ReadFile(rcPath)
		updated := UpsertShellProfilePathBlock(string(raw), "$HOME/.local/bin")
		_ = os.WriteFile(rcPath, []byte(updated), 0o644)
	}
	return linkPath + " (added ~/.local/bin to shell PATH — open a new terminal to run `tessera`)"
}

func removeUnixCLIPATH(installBinPath string) {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	dirs := []string{
		filepath.Join(home, ".local", "bin"),
		"/opt/homebrew/bin",
		"/usr/local/bin",
	}
	for _, dir := range dirs {
		linkPath := filepath.Join(dir, "tessera")
		if target, err := os.Readlink(linkPath); err == nil && target == installBinPath {
			_ = os.Remove(linkPath)
		}
	}
	for _, rcPath := range candidateUnixShellProfiles(home) {
		if raw, err := os.ReadFile(rcPath); err == nil {
			cleaned := StripShellProfilePathBlock(string(raw))
			if cleaned != string(raw) {
				_ = os.WriteFile(rcPath, []byte(cleaned), 0o644)
			}
		}
	}
}

func candidateUnixShellProfiles(home string) []string {
	shell := filepath.Base(os.Getenv("SHELL"))
	var targets []string
	switch shell {
	case "zsh":
		targets = append(targets, filepath.Join(home, ".zshrc"))
	case "bash":
		if runtime.GOOS == "darwin" {
			targets = append(targets, filepath.Join(home, ".bash_profile"))
		} else {
			targets = append(targets, filepath.Join(home, ".bashrc"))
		}
	default:
		if runtime.GOOS == "darwin" {
			targets = append(targets, filepath.Join(home, ".zshrc"))
		} else {
			targets = append(targets, filepath.Join(home, ".bashrc"), filepath.Join(home, ".profile"))
		}
	}
	return targets
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	for _, r := range s {
		switch r {
		case '&':
			buf.WriteString("&amp;")
		case '<':
			buf.WriteString("&lt;")
		case '>':
			buf.WriteString("&gt;")
		case '"':
			buf.WriteString("&quot;")
		case '\'':
			buf.WriteString("&apos;")
		default:
			buf.WriteRune(r)
		}
	}
	return buf.String()
}

func systemdQuote(s string) string {
	if !strings.ContainsAny(s, " \t\"\\") {
		return s
	}
	escaped := strings.ReplaceAll(s, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}
