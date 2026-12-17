package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

// Store wraps an embedded SQLite database configured with WAL journaling and strict foreign keys.
type Store struct {
	db     *sql.DB
	dbPath string
}

// Open opens or initializes the SQLite database at dbPath with 0600 file permissions.
func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}

	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)", filepath.ToSlash(dbPath))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single writer friendliness + low memory overhead
	db.SetMaxOpenConns(1)

	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	_ = os.Chmod(dbPath, 0o600)

	s := &Store{db: db, dbPath: dbPath}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate sqlite: %w", err)
	}
	return s, nil
}

// Close closes the underlying SQLite handle.
func (s *Store) Close() error {
	return s.db.Close()
}

// Path returns the filesystem path of this SQLite database.
func (s *Store) Path() string {
	return s.dbPath
}

// BackupTo creates a consistent online snapshot of the live SQLite database using VACUUM INTO.
func (s *Store) BackupTo(ctx context.Context, destPath string) error {
	_ = os.Remove(destPath)
	escaped := strings.ReplaceAll(destPath, "'", "''")
	_, err := s.db.ExecContext(ctx, fmt.Sprintf("VACUUM INTO '%s'", escaped))
	if err != nil {
		return fmt.Errorf("vacuum into backup: %w", err)
	}
	_ = os.Chmod(destPath, 0o600)
	return nil
}

func (s *Store) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS owners (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	username TEXT NOT NULL,
	password_hash TEXT NOT NULL,
	google_account_id TEXT NOT NULL DEFAULT '',
	is_admin INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS sessions (
	id TEXT PRIMARY KEY,
	token_hash TEXT NOT NULL UNIQUE,
	csrf_token TEXT NOT NULL,
	ip_address TEXT NOT NULL DEFAULT '',
	user_agent TEXT NOT NULL DEFAULT '',
	expires_at TEXT NOT NULL,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS oauth_config (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	client_id_enc TEXT NOT NULL,
	client_secret_enc TEXT NOT NULL,
	redirect_uri TEXT NOT NULL,
	scope_mode TEXT NOT NULL DEFAULT 'drive_file',
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS oauth_states (
	state_hash TEXT PRIMARY KEY,
	code_verifier TEXT NOT NULL,
	redirect_uri TEXT NOT NULL,
	scope_mode TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	used INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS drive_accounts (
	id TEXT PRIMARY KEY,
	google_account_id TEXT NOT NULL UNIQUE,
	email TEXT NOT NULL,
	display_name TEXT NOT NULL,
	alias TEXT NOT NULL,
	color TEXT NOT NULL,
	avatar_url TEXT NOT NULL DEFAULT '',
	access_token_enc TEXT NOT NULL,
	refresh_token_enc TEXT NOT NULL,
	token_expiry TEXT NOT NULL,
	root_folder_id TEXT NOT NULL DEFAULT '',
	changes_page_token TEXT NOT NULL DEFAULT '',
	total_bytes INTEGER,
	used_bytes INTEGER NOT NULL DEFAULT 0,
	trash_bytes INTEGER NOT NULL DEFAULT 0,
	scope_mode TEXT NOT NULL DEFAULT 'drive_file',
	status TEXT NOT NULL DEFAULT 'active',
	last_error TEXT NOT NULL DEFAULT '',
	last_synced_at TEXT,
	sort_priority INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS routing_policy (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	mode TEXT NOT NULL DEFAULT 'most_available',
	rr_cursor INTEGER NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS folders (
	id TEXT PRIMARY KEY,
	parent_id TEXT REFERENCES folders(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	color TEXT NOT NULL DEFAULT '#E6AF2E',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS folder_drive_mappings (
	folder_id TEXT NOT NULL REFERENCES folders(id) ON DELETE CASCADE,
	account_id TEXT NOT NULL REFERENCES drive_accounts(id) ON DELETE CASCADE,
	drive_folder_id TEXT NOT NULL,
	PRIMARY KEY (account_id, drive_folder_id)
);
CREATE INDEX IF NOT EXISTS idx_folder_mappings_folder ON folder_drive_mappings(folder_id, account_id);

CREATE TABLE IF NOT EXISTS files (
	id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL REFERENCES drive_accounts(id) ON DELETE CASCADE,
	folder_id TEXT REFERENCES folders(id) ON DELETE SET NULL,
	drive_file_id TEXT NOT NULL,
	name TEXT NOT NULL,
	mime_type TEXT NOT NULL,
	size_bytes INTEGER NOT NULL DEFAULT 0,
	checksum TEXT NOT NULL DEFAULT '',
	web_view_link TEXT NOT NULL DEFAULT '',
	origin TEXT NOT NULL DEFAULT 'tessera',
	trashed INTEGER NOT NULL DEFAULT 0,
	trashed_at TEXT,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	UNIQUE (account_id, drive_file_id)
);

CREATE INDEX IF NOT EXISTS idx_files_trashed_folder_created ON files(trashed, folder_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_files_account ON files(account_id);
CREATE INDEX IF NOT EXISTS idx_folders_parent ON folders(parent_id);

CREATE TABLE IF NOT EXISTS activity_logs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	action TEXT NOT NULL,
	detail TEXT NOT NULL,
	account_email TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS system_settings (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	auto_sync_enabled INTEGER NOT NULL DEFAULT 1,
	auto_sync_interval_min INTEGER NOT NULL DEFAULT 60,
	auto_update_enabled INTEGER NOT NULL DEFAULT 1,
	last_auto_sync_at TEXT,
	last_update_check_at TEXT,
	latest_seen_version TEXT NOT NULL DEFAULT '',
	cloud_sync_rev TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL
);
`
	_, err := s.db.Exec(schema)
	if err != nil {
		return err
	}

	// Online schema upgrades for existing tessera.db vaults
	_, _ = s.db.Exec(`ALTER TABLE files ADD COLUMN origin TEXT NOT NULL DEFAULT 'tessera'`)
	_, _ = s.db.Exec(`ALTER TABLE owners ADD COLUMN google_account_id TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE owners ADD COLUMN is_admin INTEGER NOT NULL DEFAULT 0`)
	_, _ = s.db.Exec(`ALTER TABLE drive_accounts ADD COLUMN changes_page_token TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE system_settings ADD COLUMN cloud_sync_rev TEXT NOT NULL DEFAULT ''`)

	// Upgrade legacy folder_drive_mappings PK (folder_id, account_id) -> (account_id, drive_folder_id) if needed
	var pkCols string
	rows, qErr := s.db.Query(`PRAGMA table_info(folder_drive_mappings)`)
	if qErr == nil {
		for rows.Next() {
			var cid, notnull, pk int
			var name, ctype string
			var dflt sql.NullString
			if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err == nil && pk > 0 {
				pkCols += name + ","
			}
		}
		rows.Close()
		if pkCols == "folder_id,account_id," {
			_, _ = s.db.Exec(`
				CREATE TABLE IF NOT EXISTS folder_drive_mappings_v2 (
					folder_id TEXT NOT NULL REFERENCES folders(id) ON DELETE CASCADE,
					account_id TEXT NOT NULL REFERENCES drive_accounts(id) ON DELETE CASCADE,
					drive_folder_id TEXT NOT NULL,
					PRIMARY KEY (account_id, drive_folder_id)
				);
				INSERT OR IGNORE INTO folder_drive_mappings_v2 (folder_id, account_id, drive_folder_id)
					SELECT folder_id, account_id, drive_folder_id FROM folder_drive_mappings;
				DROP TABLE folder_drive_mappings;
				ALTER TABLE folder_drive_mappings_v2 RENAME TO folder_drive_mappings;
				CREATE INDEX IF NOT EXISTS idx_folder_mappings_folder ON folder_drive_mappings(folder_id, account_id);
			`)
		}
	}

	return nil
}
