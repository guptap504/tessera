package store

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"tessera/internal/crypto"
)

func (s *Store) UpdateDriveAccountChangesToken(ctx context.Context, accountID, pageToken string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE drive_accounts SET changes_page_token = ?, updated_at = ? WHERE id = ?`,
		strings.TrimSpace(pageToken), fmtTime(time.Now().UTC()), accountID,
	)
	return err
}

func (s *Store) SetFileTrashedByDriveID(ctx context.Context, accountID, driveFileID string, trashed bool) error {
	now := fmtTime(time.Now().UTC())
	if trashed {
		_, err := s.db.ExecContext(ctx,
			`UPDATE files SET trashed = 1, trashed_at = COALESCE(trashed_at, ?), updated_at = ? WHERE account_id = ? AND drive_file_id = ?`,
			now, now, accountID, driveFileID,
		)
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE files SET trashed = 0, trashed_at = NULL, updated_at = ? WHERE account_id = ? AND drive_file_id = ?`,
		now, accountID, driveFileID,
	)
	return err
}

func (s *Store) DeleteFileByDriveID(ctx context.Context, accountID, driveFileID string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM files WHERE account_id = ? AND drive_file_id = ?`,
		accountID, driveFileID,
	)
	return err
}

func (s *Store) DeleteDriveFolderMapping(ctx context.Context, accountID, driveFolderID string) error {
	// Lookup mapped local folder first; if no other Drive account maps to it and it holds no active files, prune empty folder too
	localID, err := s.GetLocalFolderByDriveID(ctx, accountID, driveFolderID)
	_, delErr := s.db.ExecContext(ctx,
		`DELETE FROM folder_drive_mappings WHERE account_id = ? AND drive_folder_id = ?`,
		accountID, driveFolderID,
	)
	if delErr != nil {
		return delErr
	}
	if err == nil && localID != "" {
		var remainingMappings, remainingFiles, childFolders int
		_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM folder_drive_mappings WHERE folder_id = ?`, localID).Scan(&remainingMappings)
		_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM files WHERE folder_id = ? AND trashed = 0`, localID).Scan(&remainingFiles)
		_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM folders WHERE parent_id = ?`, localID).Scan(&childFolders)
		if remainingMappings == 0 && remainingFiles == 0 && childFolders == 0 {
			_, _ = s.db.ExecContext(ctx, `DELETE FROM folders WHERE id = ?`, localID)
		}
	}
	return nil
}

func (s *Store) SetCloudSyncRev(ctx context.Context, rev string) error {
	now := fmtTime(time.Now().UTC())
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO system_settings (
			id, auto_sync_enabled, auto_sync_interval_min, auto_update_enabled, cloud_sync_rev, updated_at
		) VALUES (1, 1, 60, 1, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			cloud_sync_rev = excluded.cloud_sync_rev,
			updated_at = excluded.updated_at`,
		strings.TrimSpace(rev), now,
	)
	return err
}

// reencryptStoreSecrets re-seals all OAuth tokens and custom client credentials inside targetStore
// from srcVault into dstVault.
func reencryptStoreSecrets(ctx context.Context, targetStore *Store, srcVault, dstVault *crypto.Vault) error {
	accounts, err := targetStore.ListDriveAccounts(ctx)
	if err != nil {
		return fmt.Errorf("list accounts for re-encryption: %w", err)
	}
	for _, acc := range accounts {
		accessPlain, err := srcVault.Open(acc.AccessTokenEnc)
		if err != nil {
			return fmt.Errorf("decrypt access token for %s: %w", acc.Email, err)
		}
		accessReenc, err := dstVault.Seal(accessPlain)
		if err != nil {
			return err
		}

		refreshReenc := ""
		if acc.RefreshTokenEnc != "" {
			refreshPlain, err := srcVault.Open(acc.RefreshTokenEnc)
			if err != nil {
				return fmt.Errorf("decrypt refresh token for %s: %w", acc.Email, err)
			}
			refreshReenc, err = dstVault.Seal(refreshPlain)
			if err != nil {
				return err
			}
		}

		if _, err := targetStore.db.ExecContext(ctx,
			`UPDATE drive_accounts SET access_token_enc = ?, refresh_token_enc = ? WHERE id = ?`,
			accessReenc, refreshReenc, acc.ID,
		); err != nil {
			return err
		}
	}

	if oauthCfg, err := targetStore.GetOAuthConfig(ctx); err == nil && oauthCfg != nil {
		cidPlain, err1 := srcVault.Open(oauthCfg.ClientIDEnc)
		csecPlain, err2 := srcVault.Open(oauthCfg.ClientSecretEnc)
		if err1 == nil && err2 == nil {
			cidReenc, e1 := dstVault.Seal(cidPlain)
			csecReenc, e2 := dstVault.Seal(csecPlain)
			if e1 == nil && e2 == nil {
				_, _ = targetStore.db.ExecContext(ctx,
					`UPDATE oauth_config SET client_id_enc = ?, client_secret_enc = ? WHERE id = 1`,
					cidReenc, csecReenc,
				)
			}
		}
	}
	return nil
}

// ExportPortableSnapshot creates an atomic VACUUM INTO copy of this user's SQLite database,
// strips device-local session/PKCE rows, and re-encrypts OAuth tokens under cloudVault.
func (s *Store) ExportPortableSnapshot(ctx context.Context, destSQLitePath string, localVault, cloudVault *crypto.Vault) error {
	if err := s.BackupTo(ctx, destSQLitePath); err != nil {
		return err
	}

	snapStore, err := Open(destSQLitePath)
	if err != nil {
		_ = os.Remove(destSQLitePath)
		return err
	}

	// Scrub device-local browser sessions and transient PKCE challenges
	if _, err := snapStore.db.ExecContext(ctx, `DELETE FROM sessions; DELETE FROM oauth_states;`); err != nil {
		_ = snapStore.Close()
		_ = os.Remove(destSQLitePath)
		return err
	}

	if err := reencryptStoreSecrets(ctx, snapStore, localVault, cloudVault); err != nil {
		_ = snapStore.Close()
		_ = os.Remove(destSQLitePath)
		return err
	}

	// Consolidate WAL into a single self-contained SQLite file before compression
	snapStore.CloseReaders()
	_, _ = snapStore.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE); PRAGMA journal_mode=DELETE;`)
	if err := snapStore.Close(); err != nil {
		return err
	}
	_ = os.Remove(destSQLitePath + "-wal")
	_ = os.Remove(destSQLitePath + "-shm")
	return nil
}

// HydrateFromPortableSnapshot re-encrypts a downloaded portable snapshot under this device's localVault
// and atomically imports accounts, folders, mappings, files, routing policy, and delta page tokens into s
// while preserving local browser sessions, local owner record, and any fresher local access tokens.
func (s *Store) HydrateFromPortableSnapshot(
	ctx context.Context,
	snapSQLitePath string,
	cloudVault, localVault *crypto.Vault,
	cloudRev string,
) error {
	snapStore, err := Open(snapSQLitePath)
	if err != nil {
		return fmt.Errorf("open portable snapshot: %w", err)
	}
	if err := reencryptStoreSecrets(ctx, snapStore, cloudVault, localVault); err != nil {
		_ = snapStore.Close()
		return err
	}
	snapStore.CloseReaders()
	_, _ = snapStore.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE); PRAGMA journal_mode=DELETE;`)
	if err := snapStore.Close(); err != nil {
		return err
	}
	_ = os.Remove(snapSQLitePath + "-wal")
	_ = os.Remove(snapSQLitePath + "-shm")

	// Remember any fresher local OAuth tokens on this device by GoogleAccountID
	type localTok struct {
		accessEnc  string
		refreshEnc string
		expiry     time.Time
	}
	fresherLocal := make(map[string]localTok)
	if existingAccounts, lErr := s.ListDriveAccounts(ctx); lErr == nil {
		for _, a := range existingAccounts {
			fresherLocal[a.GoogleAccountID] = localTok{
				accessEnc:  a.AccessTokenEnc,
				refreshEnc: a.RefreshTokenEnc,
				expiry:     a.TokenExpiry,
			}
		}
	}

	escaped := strings.ReplaceAll(snapSQLitePath, "'", "''")
	if _, err := s.db.ExecContext(ctx, fmt.Sprintf("ATTACH DATABASE '%s' AS cloud_snap", escaped)); err != nil {
		return fmt.Errorf("attach cloud snapshot: %w", err)
	}
	defer func() {
		_, _ = s.db.ExecContext(context.Background(), `DETACH DATABASE cloud_snap`)
	}()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmts := []string{
		`PRAGMA defer_foreign_keys = ON`,
		`DELETE FROM files`,
		`DELETE FROM folder_drive_mappings`,
		`DELETE FROM folders`,
		`DELETE FROM drive_accounts`,
		`DELETE FROM routing_policy`,
		`DELETE FROM activity_logs`,
		`INSERT INTO drive_accounts (
			id, google_account_id, email, display_name, alias, color, avatar_url,
			access_token_enc, refresh_token_enc, token_expiry, root_folder_id,
			changes_page_token, total_bytes, used_bytes, trash_bytes, scope_mode,
			status, last_error, last_synced_at, sort_priority, created_at, updated_at
		) SELECT
			id, google_account_id, email, display_name, alias, color, avatar_url,
			access_token_enc, refresh_token_enc, token_expiry, root_folder_id,
			COALESCE(changes_page_token, ''), total_bytes, used_bytes, trash_bytes, scope_mode,
			status, last_error, last_synced_at, sort_priority, created_at, updated_at
		FROM cloud_snap.drive_accounts`,
		`INSERT INTO folders (id, parent_id, name, color, created_at, updated_at)
			SELECT id, parent_id, name, color, created_at, updated_at FROM cloud_snap.folders`,
		`INSERT INTO folder_drive_mappings (folder_id, account_id, drive_folder_id)
			SELECT folder_id, account_id, drive_folder_id FROM cloud_snap.folder_drive_mappings`,
		`INSERT INTO files (
			id, account_id, folder_id, drive_file_id, name, mime_type, size_bytes,
			checksum, web_view_link, origin, trashed, trashed_at, created_at, updated_at
		) SELECT
			id, account_id, folder_id, drive_file_id, name, mime_type, size_bytes,
			checksum, web_view_link, COALESCE(origin, 'tessera'), trashed, trashed_at, created_at, updated_at
		FROM cloud_snap.files`,
		`INSERT INTO routing_policy (id, mode, rr_cursor, updated_at)
			SELECT id, mode, rr_cursor, updated_at FROM cloud_snap.routing_policy`,
		`INSERT INTO activity_logs (id, action, detail, account_email, created_at)
			SELECT id, action, detail, account_email, created_at FROM cloud_snap.activity_logs`,
	}

	for _, q := range stmts {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("hydrate table failed: %w", err)
		}
	}

	// Preserve fresher local access tokens if this device refreshed more recently than the snapshot
	for gid, lt := range fresherLocal {
		var snapExpiryStr, snapRefresh string
		if qErr := tx.QueryRowContext(ctx,
			`SELECT token_expiry, refresh_token_enc FROM drive_accounts WHERE google_account_id = ?`,
			gid,
		).Scan(&snapExpiryStr, &snapRefresh); qErr == nil {
			snapExp := parseTime(snapExpiryStr)
			if lt.expiry.After(snapExp) {
				refToKeep := lt.refreshEnc
				if refToKeep == "" {
					refToKeep = snapRefresh
				}
				_, _ = tx.ExecContext(ctx,
					`UPDATE drive_accounts SET access_token_enc = ?, refresh_token_enc = ?, token_expiry = ? WHERE google_account_id = ?`,
					lt.accessEnc, refToKeep, fmtTime(lt.expiry), gid,
				)
			}
		}
	}

	now := fmtTime(time.Now().UTC())
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO system_settings (
			id, auto_sync_enabled, auto_sync_interval_min, auto_update_enabled, cloud_sync_rev, updated_at
		) VALUES (1, 1, 60, 1, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			cloud_sync_rev = excluded.cloud_sync_rev,
			updated_at = excluded.updated_at`,
		strings.TrimSpace(cloudRev), now,
	); err != nil {
		return err
	}

	return tx.Commit()
}
