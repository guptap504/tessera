package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestAndroidSQLiteTempDirPreventsIOErr6410(t *testing.T) {
	baseDir := t.TempDir()
	customTmp := filepath.Join(baseDir, "android-private-tmp")
	if err := SetTempDirectory(customTmp); err != nil {
		t.Fatalf("SetTempDirectory: %v", err)
	}

	st, err := Open(filepath.Join(baseDir, "users", "u1", "vault.db"))
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer st.Close()

	// 1. Verify temp_store=MEMORY (2) on both writer and reader pool handles
	var writeTempStore, readTempStore int
	if err := st.db.QueryRow(`PRAGMA temp_store`).Scan(&writeTempStore); err != nil {
		t.Fatalf("query writer temp_store: %v", err)
	}
	if err := st.roDB.QueryRow(`PRAGMA temp_store`).Scan(&readTempStore); err != nil {
		t.Fatalf("query reader temp_store: %v", err)
	}
	if writeTempStore != 2 || readTempStore != 2 {
		t.Fatalf("expected temp_store=2 (MEMORY) on writer & reader, got writer=%d reader=%d", writeTempStore, readTempStore)
	}

	// 2. Verify PRAGMA temp_store_directory updated modernc.org/sqlite's global Xsqlite3_temp_directory
	var gotTmpDir string
	if err := st.db.QueryRow(`PRAGMA temp_store_directory`).Scan(&gotTmpDir); err != nil {
		t.Fatalf("query temp_store_directory: %v", err)
	}
	if gotTmpDir != customTmp {
		t.Fatalf("expected temp_store_directory=%q, got %q", customTmp, gotTmpDir)
	}

	// 3. Insert multiple drive_accounts rows (triggers multi-UNIQUE-index statement subjournals that caused 6410 on Android)
	ctx := context.Background()
	for i := 1; i <= 5; i++ {
		acc, uErr := st.UpsertDriveAccount(ctx, DriveAccountInput{
			GoogleAccountID: fmt.Sprintf("gid_%d", i),
			Email:           fmt.Sprintf("acc%d@example.com", i),
			DisplayName:     fmt.Sprintf("Account %d", i),
			AccessTokenEnc:  "enc_access",
			RefreshTokenEnc: "enc_refresh",
			TokenExpiry:     time.Now().UTC().Add(time.Hour),
			ScopeMode:       "drive_metadata",
		})
		if uErr != nil {
			t.Fatalf("UpsertDriveAccount #%d failed (regression 6410): %v", i, uErr)
		}
		// Re-upsert existing GoogleAccountID to verify update branch too
		if _, uErr2 := st.UpsertDriveAccount(ctx, DriveAccountInput{
			GoogleAccountID: fmt.Sprintf("gid_%d", i),
			Email:           fmt.Sprintf("acc%d@example.com", i),
			DisplayName:     fmt.Sprintf("Account %d Updated", i),
			AccessTokenEnc:  "enc_access_2",
			TokenExpiry:     time.Now().UTC().Add(2 * time.Hour),
			ScopeMode:       "drive_metadata",
		}); uErr2 != nil {
			t.Fatalf("UpsertDriveAccount update #%d failed: %v", i, uErr2)
		}

		specs := make([]SyncedFolderSpec, 25)
		for f := 0; f < 25; f++ {
			specs[f] = SyncedFolderSpec{
				DriveFolderID: fmt.Sprintf("df_%d_%d", i, f),
				LocalParentID: "",
				Name:          fmt.Sprintf("Shared Folder %d", f),
				Color:         acc.Color,
			}
		}
		resolved, bErr := st.BatchEnsureSyncedFoldersLevel(ctx, acc.ID, specs, 10)
		if bErr != nil || len(resolved) != 25 {
			t.Fatalf("BatchEnsureSyncedFoldersLevel #%d: len=%d err=%v", i, len(resolved), bErr)
		}
	}

	// Verify shared folder names across all 5 accounts deduplicated cleanly to 25 unified folders
	rawFolders, err := st.ListRawFolders(ctx)
	if err != nil || len(rawFolders) != 25 {
		t.Fatalf("expected 25 unified folders across 5 accounts, got %d (err=%v)", len(rawFolders), err)
	}

	// 4. Verify online VACUUM INTO backup succeeds using reader pool + configured temp directory
	backupPath := filepath.Join(baseDir, "backup.sqlite")
	if err := st.BackupTo(ctx, backupPath); err != nil {
		t.Fatalf("BackupTo failed: %v", err)
	}
}
