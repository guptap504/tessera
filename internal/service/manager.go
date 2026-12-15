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
)

const (
	macLabel        = "io.tessera.drive"
	linuxUnitName   = "tessera.service"
	windowsTaskName = "TesseraDrive"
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
		// Preserve an existing ./data directory if the user already configured accounts locally
		if info, err := os.Stat("./data"); err == nil && info.IsDir() {
			if abs, err := filepath.Abs("./data"); err == nil {
				dataDir = abs
			}
		}
		if dataDir == "" {
			dataDir = filepath.Join(baseDir, "data")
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
Restart=on-failure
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

	if err := copyBinaryAtomically(srcBin, paths.InstallBinPath); err != nil {
		return paths, fmt.Errorf("install binary to %s: %w", paths.InstallBinPath, err)
	}

	args := BuildServiceArgs(opts, paths.DataDir)

	switch opts.GOOS {
	case "darwin":
		plist := RenderMacPlist(paths.InstallBinPath, args, paths.DataDir, paths.LogPath)
		_ = exec.Command("launchctl", "unload", paths.ConfigPath).Run()
		if err := os.WriteFile(paths.ConfigPath, []byte(plist), 0o644); err != nil {
			return paths, fmt.Errorf("write launchd plist: %w", err)
		}
		if out, err := exec.Command("launchctl", "load", "-w", paths.ConfigPath).CombinedOutput(); err != nil {
			return paths, fmt.Errorf("launchctl load failed: %v (%s)", err, strings.TrimSpace(string(out)))
		}

	case "linux":
		isRoot := os.Geteuid() == 0
		unit := RenderSystemdUnit(paths.InstallBinPath, args, paths.DataDir, isRoot)
		if err := os.WriteFile(paths.ConfigPath, []byte(unit), 0o644); err != nil {
			return paths, fmt.Errorf("write systemd unit: %w", err)
		}
		if err := runSystemctl(isRoot, "daemon-reload"); err != nil {
			return paths, err
		}
		if err := runSystemctl(isRoot, "enable", "--now", linuxUnitName); err != nil {
			return paths, err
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
		_ = exec.Command("taskkill", "/IM", "tessera.exe", "/F").Run()
		if err := exec.Command("wscript.exe", paths.ConfigPath).Start(); err != nil {
			return paths, fmt.Errorf("start background task: %w", err)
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
	case "linux":
		isRoot := os.Geteuid() == 0
		_ = runSystemctl(isRoot, "disable", "--now", linuxUnitName)
		_ = os.Remove(paths.ConfigPath)
		_ = runSystemctl(isRoot, "daemon-reload")
	case "windows":
		_ = exec.Command("schtasks", "/Delete", "/TN", windowsTaskName, "/F").Run()
		_ = exec.Command("taskkill", "/IM", "tessera.exe", "/F").Run()
		_ = os.Remove(paths.ConfigPath)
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
		out, err := exec.Command("taskkill", "/IM", "tessera.exe", "/F").CombinedOutput()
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
	return os.Rename(tmp, dst)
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
