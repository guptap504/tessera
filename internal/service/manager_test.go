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
