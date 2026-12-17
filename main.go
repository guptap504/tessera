package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"tessera/internal/crypto"
	"tessera/internal/gdrive"
	"tessera/internal/netinfo"
	"tessera/internal/server"
	"tessera/internal/service"
	"tessera/internal/updater"
)

// Populated at compile time via -ldflags "-X main.buildVersion=... -X main.buildOAuthClientID=... -X main.buildOAuthClientSecret=..."
var (
	buildVersion           = "dev"
	buildOAuthClientID     string
	buildOAuthClientSecret string
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "--version", "-version", "-v":
			fmt.Printf("tessera %s (%s/%s)\n", buildVersion, runtime.GOOS, runtime.GOARCH)
			return
		case "service":
			runServiceCLI(os.Args[2:])
			return
		}
	}

	addrFlag := flag.String("addr", "127.0.0.1:8480", "HTTP listen address (e.g. 127.0.0.1:8480 or 0.0.0.0:8480)")
	tailscaleFlag := flag.Bool("tailscale", false, "Bind on all interfaces (:8480) and restrict access strictly to Tailscale mesh + localhost")
	tailscaleOnlyFlag := flag.Bool("tailscale-only", false, "Reject requests outside Tailscale CGNAT/ULA and localhost")
	dataDirFlag := flag.String("data", "", "Directory for per-user SQLite databases (users/<id>/vault.db) and master.key")
	maxUploadGB := flag.Int64("max-upload-gb", 15, "Maximum single-file upload size in GiB")
	allowSignupFlag := flag.Bool("allow-signup", true, "Allow new users to register isolated per-user SQLite vaults")
	flag.Parse()

	loadDotEnv(".env")

	allowSignup := *allowSignupFlag
	if envSignup := strings.ToLower(strings.TrimSpace(os.Getenv("TESSERA_ALLOW_SIGNUP"))); envSignup == "0" || envSignup == "false" || envSignup == "no" {
		allowSignup = false
	}

	dataDir := resolveDefaultRuntimeDataDir(*dataDirFlag)

	listenAddr := *addrFlag
	tailscaleOnly := *tailscaleOnlyFlag
	if *tailscaleFlag {
		tailscaleOnly = true
		if listenAddr == "127.0.0.1:8480" {
			listenAddr = "0.0.0.0:8480"
		}
	}

	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		log.Fatalf("failed to create data directory %s: %v", dataDir, err)
	}

	vault, err := crypto.LoadOrCreateVault(
		filepath.Join(dataDir, "master.key"),
		os.Getenv("TESSERA_MASTER_KEY"),
	)
	if err != nil {
		log.Fatalf("failed to initialize encryption vault: %v", err)
	}

	staticAssets, err := frontendFS()
	if err != nil {
		log.Fatalf("failed to load embedded frontend assets: %v", err)
	}

	builtinClientID := firstNonEmpty(os.Getenv("OAUTH_CLIENT_ID"), buildOAuthClientID)
	builtinClientSecret := firstNonEmpty(os.Getenv("OAUTH_CLIENT_SECRET"), buildOAuthClientSecret)

	type selfUpdateTarget struct {
		version string
		exePath string
	}
	restartCh := make(chan selfUpdateTarget, 1)

	srvHandler := server.New(nil, vault, gdrive.NewClient(), server.Config{
		DataDir:                  dataDir,
		DisallowSignup:           !allowSignup,
		ListenAddr:               listenAddr,
		TailscaleOnly:            tailscaleOnly,
		MaxUploadBytes:           (*maxUploadGB) * 1024 * 1024 * 1024,
		SessionTTL:               14 * 24 * time.Hour,
		StaticFS:                 staticAssets,
		BuiltinOAuthClientID:     builtinClientID,
		BuiltinOAuthClientSecret: builtinClientSecret,
		AppVersion:               buildVersion,
		OnSelfUpdateReady: func(newVersion, exePath string) {
			select {
			case restartCh <- selfUpdateTarget{version: newVersion, exePath: exePath}:
			default:
			}
		},
	})
	defer srvHandler.Close()

	httpSrv := &http.Server{
		Addr:              listenAddr,
		Handler:           srvHandler,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	printStartupBanner(listenAddr, dataDir, tailscaleOnly, builtinClientID != "" && builtinClientSecret != "")

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		if err != nil {
			log.Fatalf("server stopped with error: %v", err)
		}
	case target := <-restartCh:
		fmt.Printf("\nInstalling update %s — restarting Tessera...\n", target.version)
		srvHandler.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = httpSrv.Shutdown(ctx)
		cancel()
		if err := updater.ExecOrSpawnSelf(target.exePath, os.Args, os.Environ()); err != nil {
			log.Fatalf("failed to restart into updated binary %s: %v", target.exePath, err)
		}
		return
	case sig := <-sigCh:
		fmt.Printf("\nReceived %s, shutting down gracefully...\n", sig)
		srvHandler.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	}
}

func runServiceCLI(args []string) {
	if len(args) == 0 {
		printServiceUsage()
		os.Exit(1)
	}
	action := args[0]
	fs := flag.NewFlagSet("tessera service "+action, flag.ExitOnError)
	addrFlag := fs.String("addr", "127.0.0.1:8480", "HTTP listen address for background service")
	tailscaleFlag := fs.Bool("tailscale", false, "Enable Tailscale mesh access (:8480 restricted to Tailnet + localhost)")
	tailscaleOnlyFlag := fs.Bool("tailscale-only", false, "Reject requests outside Tailscale CGNAT/ULA and localhost")
	dataDirFlag := fs.String("data", "", "Custom data directory (defaults to existing ./data or OS app data directory)")
	maxUploadGB := fs.Int64("max-upload-gb", 15, "Maximum single-file upload size in GiB")
	_ = fs.Parse(args[1:])

	opts := service.Options{
		Addr:          *addrFlag,
		DataDir:       *dataDirFlag,
		Tailscale:     *tailscaleFlag,
		TailscaleOnly: *tailscaleOnlyFlag,
		MaxUploadGB:   *maxUploadGB,
	}
	if opts.Tailscale && opts.Addr == "127.0.0.1:8480" {
		opts.Addr = "0.0.0.0:8480"
	}

	switch action {
	case "install":
		paths, err := service.Install(opts)
		if err != nil {
			log.Fatalf("service install failed: %v", err)
		}
		_, port, _ := net.SplitHostPort(opts.Addr)
		if port == "" {
			port = "8480"
		}
		fmt.Println("✓ Tessera background service installed and started!")
		fmt.Printf("  Binary : %s\n", paths.InstallBinPath)
		if paths.PathNote != "" {
			fmt.Printf("  CLI    : %s\n", paths.PathNote)
		}
		fmt.Printf("  Data   : %s\n", paths.DataDir)
		fmt.Printf("  Config : %s\n", paths.ConfigPath)
		fmt.Printf("  Open   : http://localhost:%s\n", port)
		if opts.Tailscale {
			if mesh := netinfo.Detect(opts.Addr, true); mesh.Detected && len(mesh.IPv4) > 0 {
				fmt.Printf("  Remote : http://%s:%s (Tailscale)\n", mesh.IPv4[0], port)
			}
		}
	case "uninstall":
		if err := service.Uninstall(opts); err != nil {
			log.Fatalf("service uninstall failed: %v", err)
		}
		fmt.Println("✓ Tessera background service stopped and removed. (Your data directory was preserved.)")
	case "start":
		if err := service.Start(opts); err != nil {
			log.Fatalf("service start failed: %v", err)
		}
		fmt.Println("✓ Tessera service started.")
	case "stop":
		if err := service.Stop(opts); err != nil {
			log.Fatalf("service stop failed: %v", err)
		}
		fmt.Println("✓ Tessera service stopped.")
	case "status":
		st, err := service.Status(opts)
		if err != nil {
			log.Fatalf("service status failed: %v", err)
		}
		fmt.Println(st)
	default:
		printServiceUsage()
		os.Exit(1)
	}
}

func printServiceUsage() {
	fmt.Println("Usage: tessera service <command> [flags]")
	fmt.Println()
	fmt.Println("Commands:")
	fmt.Println("  install [-tailscale] [-addr 127.0.0.1:8480] [-data /path]   Install, enable on boot/login, and start")
	fmt.Println("  uninstall                                                   Stop and remove background service")
	fmt.Println("  start                                                       Start installed service")
	fmt.Println("  stop                                                        Stop running service")
	fmt.Println("  status                                                      Check background service status")
}

func resolveDefaultRuntimeDataDir(explicit string) string {
	if strings.TrimSpace(explicit) != "" {
		return explicit
	}
	cwd, err := os.Getwd()
	if err == nil && cwd != "/" {
		// Standard CLI invocation in a writable folder uses ./data
		if info, err := os.Stat(filepath.Join(cwd, "data")); err == nil && info.IsDir() {
			return "./data"
		}
		// If double-clicked from Finder on macOS, cwd is often "/" — fall back to OS user app data
		return "./data"
	}
	if paths, err := service.ResolvePaths(service.Options{GOOS: runtime.GOOS}); err == nil {
		return paths.DataDir
	}
	return "./data"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.Trim(strings.TrimSpace(val), `"'`)
		if key != "" && os.Getenv(key) == "" {
			_ = os.Setenv(key, val)
		}
	}
}

func printStartupBanner(listenAddr, dataDir string, tailscaleOnly, hasBuiltinOAuth bool) {
	_, port, err := net.SplitHostPort(listenAddr)
	if err != nil || port == "" {
		port = "8480"
	}
	mesh := netinfo.Detect(listenAddr, tailscaleOnly)

	fmt.Println("╭──────────────────────────────────────────────────────────────╮")
	fmt.Println("│  TESSERA · Unified Multi-Account Google Drive Gateway        │")
	fmt.Println("╰──────────────────────────────────────────────────────────────╯")
	fmt.Printf("  Version    : %s\n", buildVersion)
	fmt.Printf("  Data root  : %s (1 SQLite DB per user)\n", dataDir)
	fmt.Printf("  Local URL  : http://localhost:%s\n", port)
	if hasBuiltinOAuth {
		fmt.Println("  OAuth app  : built-in credentials active (zero-config Drive linking)")
	}
	if mesh.Detected && len(mesh.IPv4) > 0 {
		fmt.Printf("  Tailscale  : detected (%s -> %s)\n", mesh.InterfaceName, mesh.IPv4[0])
		if listenAddr == "0.0.0.0:"+port || listenAddr == ":"+port || listenAddr == mesh.IPv4[0]+":"+port {
			fmt.Printf("  Tailnet URL: http://%s:%s\n", mesh.IPv4[0], port)
		} else {
			fmt.Printf("  Remote tip : run `./tessera -tailscale` or `./tessera service install -tailscale`\n")
		}
	} else {
		fmt.Println("  Tailscale  : no active tailnet interface detected")
	}
	if tailscaleOnly {
		fmt.Println("  Mesh guard : ENABLED (only Tailscale 100.64.0.0/10 + localhost permitted)")
	}
	fmt.Println()
}
