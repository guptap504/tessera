package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tessera/internal/crypto"
	"tessera/internal/gdrive"
	"tessera/internal/store"
)

const (
	appDataKeyFileName   = "tessera-cloud-key-v1.bin"
	appDataVaultFileName = "tessera-vault-v1.sqlite.gz.enc"
)

// primaryCloudAccessToken resolves a valid Google OAuth access token for the primary Google account
// that owns this user's vault (where appDataFolder cross-device SQLite snapshots are stored).
func (ws *userWorkspace) primaryCloudAccessToken(ctx context.Context) (string, error) {
	if owner, err := ws.store.GetOwner(ctx); err == nil && owner != nil && strings.TrimSpace(owner.GoogleAccountID) != "" {
		if acc, aErr := ws.store.GetDriveAccountByGoogleID(ctx, owner.GoogleAccountID); aErr == nil && acc != nil {
			tok, _, tErr := ws.getValidAccessToken(ctx, acc.ID)
			if tErr == nil && tok != "" {
				return tok, nil
			}
		}
	}

	accounts, err := ws.store.ListDriveAccounts(ctx)
	if err != nil || len(accounts) == 0 {
		return "", store.ErrNotFound
	}
	for _, acc := range accounts {
		if acc.Status == "active" {
			if tok, _, tErr := ws.getValidAccessToken(ctx, acc.ID); tErr == nil && tok != "" {
				return tok, nil
			}
		}
	}
	return "", store.ErrNotFound
}

func findAppDataEntry(files []gdrive.AppDataFile, name string) *gdrive.AppDataFile {
	for i := range files {
		if files[i].Name == name {
			return &files[i]
		}
	}
	return nil
}

func parseCloudVaultKey(raw []byte) (*crypto.Vault, error) {
	trimmed := strings.TrimSpace(string(raw))
	decoded, err := hex.DecodeString(trimmed)
	if err != nil || len(decoded) != 32 {
		return nil, errors.New("invalid appDataFolder cloud key")
	}
	return crypto.NewVaultFromRawKey(decoded)
}

// PullCloudVaultSnapshot checks the user's primary Google Drive appDataFolder for a newer
// encrypted SQLite snapshot uploaded by another device and hydrates local vault.db if found.
func (ws *userWorkspace) PullCloudVaultSnapshot(ctx context.Context, explicitAccessToken string) (bool, error) {
	ws.cloudMu.Lock()
	defer ws.cloudMu.Unlock()

	accessToken := strings.TrimSpace(explicitAccessToken)
	if accessToken == "" {
		var err error
		accessToken, err = ws.primaryCloudAccessToken(ctx)
		if err != nil || accessToken == "" {
			return false, nil
		}
	}

	files, err := ws.srv.drive.ListAppDataFiles(ctx, accessToken)
	if err != nil || len(files) == 0 {
		return false, nil
	}

	keyEntry := findAppDataEntry(files, appDataKeyFileName)
	vaultEntry := findAppDataEntry(files, appDataVaultFileName)
	if keyEntry == nil || vaultEntry == nil {
		return false, nil
	}

	ws.cachedVaultFID = vaultEntry.ID
	remoteRev := strings.TrimSpace(vaultEntry.AppProperties["rev"])
	if remoteRev == "" {
		remoteRev = firstNonEmptyStr(vaultEntry.MD5Checksum, vaultEntry.ModifiedTime, vaultEntry.ID)
	}

	sysCfg, _ := ws.store.GetSystemSettings(ctx)
	localAccounts, _ := ws.store.ListDriveAccounts(ctx)
	if len(localAccounts) > 0 && remoteRev != "" && sysCfg.CloudSyncRev == remoteRev {
		return false, nil
	}

	cloudVault := ws.cachedCloudVault
	if cloudVault == nil {
		keyRaw, kErr := ws.srv.drive.DownloadAppDataFile(ctx, accessToken, keyEntry.ID)
		if kErr != nil {
			return false, kErr
		}
		cloudVault, kErr = parseCloudVaultKey(keyRaw)
		if kErr != nil {
			return false, kErr
		}
		ws.cachedCloudVault = cloudVault
	}

	sealedPayload, err := ws.srv.drive.DownloadAppDataFile(ctx, accessToken, vaultEntry.ID)
	if err != nil {
		return false, err
	}

	gzBytes, err := cloudVault.OpenBytes(sealedPayload)
	if err != nil {
		// Key may have rotated remotely; re-fetch key once before failing
		if keyRaw, kErr := ws.srv.drive.DownloadAppDataFile(ctx, accessToken, keyEntry.ID); kErr == nil {
			if refreshedVault, pErr := parseCloudVaultKey(keyRaw); pErr == nil {
				ws.cachedCloudVault = refreshedVault
				cloudVault = refreshedVault
				gzBytes, err = cloudVault.OpenBytes(sealedPayload)
			}
		}
		if err != nil {
			return false, err
		}
	}

	gr, err := gzip.NewReader(bytes.NewReader(gzBytes))
	if err != nil {
		return false, fmt.Errorf("gunzip cloud vault snapshot: %w", err)
	}
	sqliteBytes, err := io.ReadAll(io.LimitReader(gr, 256<<20))
	_ = gr.Close()
	if err != nil {
		return false, fmt.Errorf("read gunzipped cloud vault snapshot: %w", err)
	}

	snapDir := filepath.Dir(ws.store.Path())
	tmpSnap := filepath.Join(snapDir, fmt.Sprintf(".tessera-cloud-in-%s-%d.sqlite", ws.userID, time.Now().UnixNano()))
	defer os.Remove(tmpSnap)
	if err := os.WriteFile(tmpSnap, sqliteBytes, 0o600); err != nil {
		return false, err
	}

	if err := ws.store.HydrateFromPortableSnapshot(ctx, tmpSnap, cloudVault, ws.vault, remoteRev); err != nil {
		return false, err
	}
	_ = ws.index.Rebuild(ctx, ws.store)
	return true, nil
}

// PushCloudVaultSnapshot exports, compresses, and AES-256-GCM encrypts this user's SQLite vault
// and uploads it in-place to their primary Google Drive appDataFolder.
func (ws *userWorkspace) PushCloudVaultSnapshot(ctx context.Context) error {
	ws.cloudMu.Lock()
	defer ws.cloudMu.Unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}

	accessToken, err := ws.primaryCloudAccessToken(ctx)
	if err != nil || accessToken == "" {
		return nil
	}

	files, err := ws.srv.drive.ListAppDataFiles(ctx, accessToken)
	if err != nil {
		// Gracefully ignore if a legacy narrow token has not granted drive.appdata yet
		return nil
	}

	keyEntry := findAppDataEntry(files, appDataKeyFileName)
	vaultEntry := findAppDataEntry(files, appDataVaultFileName)

	cloudVault := ws.cachedCloudVault
	if keyEntry != nil {
		if cloudVault == nil {
			keyRaw, kErr := ws.srv.drive.DownloadAppDataFile(ctx, accessToken, keyEntry.ID)
			if kErr != nil {
				return kErr
			}
			cloudVault, kErr = parseCloudVaultKey(keyRaw)
			if kErr != nil {
				return kErr
			}
			ws.cachedCloudVault = cloudVault
		}
	} else {
		rawKey := make([]byte, 32)
		if _, rErr := rand.Read(rawKey); rErr != nil {
			return rErr
		}
		hexKey := hex.EncodeToString(rawKey) + "\n"
		if _, uErr := ws.srv.drive.UpsertAppDataFile(ctx, accessToken, "", appDataKeyFileName, nil, []byte(hexKey)); uErr != nil {
			return uErr
		}
		cloudVault, err = crypto.NewVaultFromRawKey(rawKey)
		if err != nil {
			return err
		}
		ws.cachedCloudVault = cloudVault
	}

	snapDir := filepath.Dir(ws.store.Path())
	tmpOut := filepath.Join(snapDir, fmt.Sprintf(".tessera-cloud-out-%s-%d.sqlite", ws.userID, time.Now().UnixNano()))
	defer os.Remove(tmpOut)

	if err := ws.store.ExportPortableSnapshot(ctx, tmpOut, ws.vault, cloudVault); err != nil {
		return err
	}

	rawSQLite, err := os.ReadFile(tmpOut)
	if err != nil {
		return err
	}

	var gzBuf bytes.Buffer
	gw, _ := gzip.NewWriterLevel(&gzBuf, gzip.BestSpeed)
	if _, err := gw.Write(rawSQLite); err != nil {
		_ = gw.Close()
		return err
	}
	if err := gw.Close(); err != nil {
		return err
	}

	sealedPayload, err := cloudVault.SealBytes(gzBuf.Bytes())
	if err != nil {
		return err
	}

	revNonce, _ := crypto.RandomToken(8)
	newRev := fmt.Sprintf("%d_%s", time.Now().UTC().UnixNano(), revNonce)

	existingVaultID := ws.cachedVaultFID
	if vaultEntry != nil && vaultEntry.ID != "" {
		existingVaultID = vaultEntry.ID
	}

	uploadedID, err := ws.srv.drive.UpsertAppDataFile(
		ctx,
		accessToken,
		existingVaultID,
		appDataVaultFileName,
		map[string]string{"rev": newRev},
		sealedPayload,
	)
	if err != nil {
		return err
	}
	ws.cachedVaultFID = uploadedID
	_ = ws.store.SetCloudSyncRev(ctx, newRev)
	return nil
}

// scheduleCloudVaultPush coalesces rapid local mutations into a single background appDataFolder push.
func (ws *userWorkspace) scheduleCloudVaultPush() {
	debounce := ws.srv.cfg.CloudSyncDebounce
	if debounce <= 0 {
		debounce = 600 * time.Millisecond
	}

	ws.cloudPushMu.Lock()
	defer ws.cloudPushMu.Unlock()
	if ws.cloudClosing || ws.wsCtx.Err() != nil {
		return
	}

	if ws.cloudPushTimer != nil {
		ws.cloudPushTimer.Stop()
	}

	ws.cloudPushTimer = time.AfterFunc(debounce, func() {
		ws.cloudPushMu.Lock()
		if ws.cloudClosing || ws.wsCtx.Err() != nil {
			ws.cloudPushMu.Unlock()
			return
		}
		if ws.hasActiveSync() {
			ws.cloudPushMu.Unlock()
			ws.scheduleCloudVaultPush()
			return
		}
		ws.wsWg.Add(1)
		ws.cloudPushMu.Unlock()

		defer ws.wsWg.Done()
		pushCtx, cancel := context.WithTimeout(ws.wsCtx, 90*time.Second)
		defer cancel()
		_ = ws.PushCloudVaultSnapshot(pushCtx)
	})
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
