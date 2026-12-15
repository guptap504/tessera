# <img src="./logo-120x120.png" alt="Tessera" width="32" align="top" /> Tessera

**Website & Downloads:** [https://guptap504.github.io/tessera/](https://guptap504.github.io/tessera/)

**Tessera** is a single-binary, responsive **multi-account Google Drive viewer and uploader** built with **Go + Svelte 5** (`//go:embed`). It combines multiple Google Drive accounts into one compact, searchable file tree—clearly showing which email account owns every file and folder—with native **Tailscale** remote access for phones, tablets, and desktops.

---

## Key Features

- **Single Portable Executable:** Compiled Svelte 5 UI + pure-Go SQLite (`WAL` mode) embedded into one binary (`tessera` / `tessera.exe`). Zero Docker or external database required.
- **Metadata-Only Existing Drive Tree (`drive.metadata.readonly` + `drive.file`):** Automatically indexes all existing folders and files across connected Google Drives without downloading any pre-existing file contents.
- **Responsive Mobile & Tablet UI:** Compact expandable file tree with `0ms` instant client-side search, email-based account identification, 1-click Google Drive link copying, and touch-friendly layouts for phones and iPads.
- **Zero-Buffer Streaming Uploads (`O(1)` RAM):** Streams uploads directly into Google Drive's resumable API using automatic free-space routing or an explicit target email dropdown.
- **Built-In Background Service Installer:** Install and auto-start Tessera on boot/login across **macOS (`launchd`)**, **Linux (`systemd`)**, and **Windows (`Task Scheduler`)** with a single command.

---

## Install & Run as a Background Service

Download the prebuilt archive for your platform from **GitHub Actions / Releases** (or build from source with `make all`), then install and enable the background service:

### macOS & Linux

```bash
# Local-only background service (http://localhost:8480)
./tessera service install

# Or accessible across your Tailscale mesh for phones/tablets (http://<tailscale-ip>:8480 + localhost)
./tessera service install -tailscale
```

### Windows (PowerShell / Command Prompt)

```powershell
# Local-only background service
.\tessera.exe service install

# Or accessible across your Tailscale mesh for phones/tablets
.\tessera.exe service install -tailscale
```

### Manage the Service

```bash
tessera service status      # check running status
tessera service stop        # stop background service
tessera service start       # start background service
tessera service uninstall   # stop and remove auto-start (preserves your data vault)
```

`service install` copies the binary into a permanent OS application directory (`~/Library/Application Support/Tessera/bin` on macOS, `~/.local/share/tessera/bin` or `/usr/local/bin` on Linux, `%LOCALAPPDATA%\Tessera\bin` on Windows) and adds `tessera` to your user `PATH` so deleting the downloaded file from `Downloads` will not break the service and `tessera service status|stop|start|uninstall` works from any terminal (`service uninstall` removes the `PATH` entry cleanly).

---

## Run Directly (Foreground)

```bash
./tessera               # http://localhost:8480
./tessera -tailscale    # http://<tailscale-ip>:8480 (restricted strictly to Tailscale + localhost)
```

### CLI Flags

| Flag | Default | Description |
| --- | --- | --- |
| `-addr` | `127.0.0.1:8480` | HTTP listen address |
| `-tailscale` | `false` | Listen on `0.0.0.0:8480` and enforce `-tailscale-only` |
| `-tailscale-only` | `false` | Reject connections outside Tailscale (`100.64.0.0/10`) + loopback |
| `-data` | `./data` (or OS app dir) | Directory for `tessera.db` and `master.key` (`0600`) |
| `-max-upload-gb` | `15` | Maximum single-file upload size in GiB |

---

## Build From Source & GitHub Actions Secrets

Requirements: **Go 1.24+** and **Node.js 20+**.

```bash
make all
```

If `.env` contains `OAUTH_CLIENT_ID` and `OAUTH_CLIENT_SECRET`, `make` embeds them into the binary via `-ldflags`. In GitHub Actions (`.github/workflows/build.yml`), add `OAUTH_CLIENT_ID` and `OAUTH_CLIENT_SECRET` under **Repository Settings → Secrets and variables → Actions** so automated Windows, macOS, and Linux builds include zero-config Google sign-in. Push a `v*` tag (e.g. `git tag v1.0.0 && git push origin v1.0.0`) to publish a GitHub Release automatically.
