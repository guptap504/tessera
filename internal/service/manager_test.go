package service_test

import (
	"strings"
	"testing"

	"tessera/internal/service"
)

func TestServiceGenerators(t *testing.T) {
	args := service.BuildServiceArgs(service.Options{
		Addr:      "127.0.0.1:8480",
		Tailscale: true,
	}, "/Users/alice/Library/Application Support/Tessera/data")

	plist := service.RenderMacPlist(
		"/Users/alice/Library/Application Support/Tessera/bin/tessera",
		args,
		"/Users/alice/Library/Application Support/Tessera/data",
		"/Users/alice/Library/Application Support/Tessera/data/service.log",
	)
	if !strings.Contains(plist, "<string>io.tessera.drive</string>") || !strings.Contains(plist, "<string>-tailscale</string>") {
		t.Fatalf("unexpected macOS plist:\n%s", plist)
	}

	unit := service.RenderSystemdUnit(
		"/home/alice/.local/share/tessera/bin/tessera",
		args,
		"/home/alice/.local/share/tessera/data",
		false,
	)
	if !strings.Contains(unit, "ExecStart=/home/alice/.local/share/tessera/bin/tessera") || !strings.Contains(unit, "WantedBy=default.target") {
		t.Fatalf("unexpected systemd unit:\n%s", unit)
	}

	vbs := service.RenderWindowsVBScript(
		`C:\Users\Alice\AppData\Local\Tessera\bin\tessera.exe`,
		args,
		`C:\Users\Alice\AppData\Local\Tessera\data`,
	)
	if !strings.Contains(vbs, "tessera.exe") || !strings.Contains(vbs, ", 0, False") {
		t.Fatalf("unexpected Windows VBScript:\n%s", vbs)
	}
}

func TestWindowsAndUnixPathHelpers(t *testing.T) {
	winTarget := `C:\Users\Alice\AppData\Local\Tessera\bin`

	// 1. Empty User Path -> adds clean entry without leading semicolon
	p1, ch1 := service.MergeWindowsUserPath("", winTarget)
	if !ch1 || p1 != winTarget {
		t.Fatalf("expected %q, got %q (changed=%v)", winTarget, p1, ch1)
	}

	// 2. Existing User Path -> appends once, idempotent case-insensitively and ignoring trailing slash
	existing := `C:\Users\Alice\AppData\Local\Microsoft\WindowsApps;C:\Tools\bin`
	p2, ch2 := service.MergeWindowsUserPath(existing, winTarget)
	if !ch2 || p2 != existing+";"+winTarget {
		t.Fatalf("unexpected merged path: %q", p2)
	}
	p3, ch3 := service.MergeWindowsUserPath(p2, `c:\users\alice\appdata\local\tessera\bin\`)
	if ch3 || p3 != p2 {
		t.Fatalf("expected idempotent no-op on duplicate Windows PATH entry, got changed=%v %q", ch3, p3)
	}

	// 3. Uninstall strips ONLY Tessera's bin directory while preserving all other user PATH entries
	stripped, chStrip := service.StripWindowsUserPath(p2, `c:\users\alice\AppData\Local\Tessera\bin\`)
	if !chStrip || stripped != existing {
		t.Fatalf("expected stripped path %q, got %q (changed=%v)", existing, stripped, chStrip)
	}

	// 4. Unix shell profile managed PATH block is idempotent and strips cleanly
	origRC := "# User zshrc\nalias ll='ls -la'\n"
	withBlock := service.UpsertShellProfilePathBlock(origRC, "$HOME/.local/bin")
	if !strings.Contains(withBlock, `export PATH="$HOME/.local/bin:$PATH"`) {
		t.Fatalf("missing PATH export in rc:\n%s", withBlock)
	}
	withBlockAgain := service.UpsertShellProfilePathBlock(withBlock, "$HOME/.local/bin")
	if strings.Count(withBlockAgain, "tessera path") != 2 {
		t.Fatalf("expected single managed block after re-run, got:\n%s", withBlockAgain)
	}
	restoredRC := service.StripShellProfilePathBlock(withBlockAgain)
	if restoredRC != origRC {
		t.Fatalf("expected exact original rc %q after uninstall strip, got %q", origRC, restoredRC)
	}
}
