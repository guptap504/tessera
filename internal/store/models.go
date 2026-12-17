package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	"tessera/internal/crypto"
)

var (
	ErrNotFound      = errors.New("record not found")
	ErrAlreadyExists = errors.New("record already exists")
	ErrInvalidParent = errors.New("invalid folder hierarchy")
)

// TilePalette defines the default mineral/mosaic colors assigned to connected Google Drive accounts.
var TilePalette = []string{
	"#E06D53", // Terracotta
	"#3CAEA3", // Verdigris
	"#E6AF2E", // Ochre
	"#4A7CFF", // Cobalt
	"#84A98C", // Sage
	"#B56576", // Plum
	"#D48C46", // Amber
	"#5B8E7D", // Pine
}

type Owner struct {
	Username        string    `json:"username"`
	PasswordHash    string    `json:"-"`
	GoogleAccountID string    `json:"googleAccountId,omitempty"`
	IsAdmin         bool      `json:"isAdmin,omitempty"`
	CreatedAt       time.Time `json:"createdAt"`
}

type Session struct {
	ID        string
	TokenHash string
	CSRFToken string
	IPAddress string
	UserAgent string
	ExpiresAt time.Time
	CreatedAt time.Time
}

type OAuthConfig struct {
	ClientIDEnc     string
	ClientSecretEnc string
	RedirectURI     string
	ScopeMode       string // "drive_file" (least privilege) or "drive_full"
	UpdatedAt       time.Time
}

type OAuthState struct {
	StateHash    string
	CodeVerifier string
	RedirectURI  string
	ScopeMode    string
	ExpiresAt    time.Time
}

type DriveAccount struct {
	ID              string     `json:"id"`
	GoogleAccountID string     `json:"googleAccountId"`
	Email           string     `json:"email"`
	DisplayName     string     `json:"displayName"`
	Alias           string     `json:"alias"`
	Color           string     `json:"color"`
	AvatarURL       string     `json:"avatarUrl"`
	AccessTokenEnc  string     `json:"-"`
	RefreshTokenEnc string     `json:"-"`
	TokenExpiry      time.Time  `json:"tokenExpiry"`
	RootFolderID     string     `json:"rootFolderId"`
	ChangesPageToken string     `json:"-"`
	TotalBytes       *int64     `json:"totalBytes"`
	UsedBytes       int64      `json:"usedBytes"`
	TrashBytes      int64      `json:"trashBytes"`
	AvailableBytes  *int64     `json:"availableBytes"`
	ManagedFiles    int        `json:"managedFiles"`
	ManagedBytes    int64      `json:"managedBytes"`
	ScopeMode       string     `json:"scopeMode"`
	Status          string     `json:"status"`
	LastError       string     `json:"lastError"`
	LastSyncedAt    *time.Time `json:"lastSyncedAt"`
	SortPriority    int        `json:"sortPriority"`
	CreatedAt       time.Time  `json:"createdAt"`
	Syncing         bool       `json:"syncing"`
	SyncStage       string     `json:"syncStage,omitempty"`
	SyncItemsFound  int        `json:"syncItemsFound,omitempty"`
	SyncStartedAt   *time.Time `json:"syncStartedAt,omitempty"`
}

type DriveAccountInput struct {
	GoogleAccountID string
	Email           string
	DisplayName     string
	AvatarURL       string
	AccessTokenEnc  string
	RefreshTokenEnc string
	TokenExpiry     time.Time
	ScopeMode       string
}

type RoutingPolicy struct {
	Mode             string `json:"mode"` // "most_available" | "round_robin" | "priority"
	RoundRobinCursor int    `json:"roundRobinCursor"`
}

type FolderAccount struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Alias string `json:"alias"`
	Color string `json:"color"`
}

type Folder struct {
	ID             string          `json:"id"`
	ParentID       *string         `json:"parentId"`
	Name           string          `json:"name"`
	Color          string          `json:"color"`
	FileCount      int             `json:"fileCount"`
	TotalFiles     int             `json:"totalFiles"`
	TotalBytes     int64           `json:"totalBytes"`
	DirectFiles    int             `json:"directFiles"`
	SubfolderCount int             `json:"subfolderCount"`
	DriveFolderID  string          `json:"driveFolderId,omitempty"`
	AccountIDs     []string        `json:"accountIds"`
	AccountColors  []string        `json:"accountColors"`
	Accounts       []FolderAccount `json:"accounts,omitempty"`
	CreatedAt      time.Time       `json:"createdAt"`
	UpdatedAt      time.Time       `json:"updatedAt"`
}

type FolderMapping struct {
	FolderID      string
	AccountID     string
	DriveFolderID string
}

type IndexFileRow struct {
	RowID       int64
	ID          string
	AccountID   string
	FolderID    string
	Name        string
	MimeType    string
	SizeBytes   int64
	Trashed     bool
	CreatedUnix int64
}

type FileInput struct {
	AccountID   string
	FolderID    *string
	DriveFileID string
	Name        string
	MimeType    string
	SizeBytes   int64
	Checksum    string
	WebViewLink string
	Origin      string // "tessera" | "existing"
	CreatedAt   *time.Time
}

type FileView struct {
	ID           string     `json:"id"`
	AccountID    string     `json:"accountId"`
	AccountEmail string     `json:"accountEmail"`
	AccountAlias string     `json:"accountAlias"`
	AccountColor string     `json:"accountColor"`
	FolderID     *string    `json:"folderId"`
	FolderName   string     `json:"folderName,omitempty"`
	DriveFileID  string     `json:"driveFileId"`
	Name         string     `json:"name"`
	MimeType     string     `json:"mimeType"`
	SizeBytes    int64      `json:"sizeBytes"`
	Checksum     string     `json:"checksum,omitempty"`
	WebViewLink  string     `json:"webViewLink,omitempty"`
	Origin       string     `json:"origin"`
	Trashed      bool       `json:"trashed"`
	TrashedAt    *time.Time `json:"trashedAt,omitempty"`
	CreatedAt    time.Time  `json:"createdAt"`
	UpdatedAt    time.Time  `json:"updatedAt"`
}

type FileFilter struct {
	Query     string
	AccountID string
	FolderID  string
	AllLevels bool
	Kind      string
	Trashed   bool
	Limit     int
	Offset    int
}

type ActivityLog struct {
	ID           int64     `json:"id"`
	Action       string    `json:"action"`
	Detail       string    `json:"detail"`
	AccountEmail string    `json:"accountEmail"`
	CreatedAt    time.Time `json:"createdAt"`
}

type SystemSettings struct {
	AutoSyncEnabled     bool       `json:"autoSyncEnabled"`
	AutoSyncIntervalMin int        `json:"autoSyncIntervalMinutes"`
	AutoUpdateEnabled   bool       `json:"autoUpdateEnabled"`
	LastAutoSyncAt      *time.Time `json:"lastAutoSyncAt,omitempty"`
	LastUpdateCheckAt   *time.Time `json:"lastUpdateCheckAt,omitempty"`
	LatestSeenVersion   string     `json:"latestSeenVersion,omitempty"`
	CloudSyncRev        string     `json:"cloudSyncRev,omitempty"`
	UpdatedAt           *time.Time `json:"updatedAt,omitempty"`
}

func newID() string {
	tok, err := crypto.RandomToken(12)
	if err != nil {
		return fmt.Sprintf("id_%d", time.Now().UnixNano())
	}
	return tok
}

func fmtTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(raw string) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t
	}
	t, _ := time.Parse(time.RFC3339, raw)
	return t
}

// --- Owner & Sessions ---

func (s *Store) HasOwner(ctx context.Context) (bool, error) {
	var count int
	if err := s.readHandle().QueryRowContext(ctx, `SELECT COUNT(*) FROM owners`).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *Store) GetOwner(ctx context.Context) (*Owner, error) {
	var o Owner
	var created string
	var adminInt int
	err := s.readHandle().QueryRowContext(ctx, `SELECT username, password_hash, google_account_id, is_admin, created_at FROM owners WHERE id = 1`).
		Scan(&o.Username, &o.PasswordHash, &o.GoogleAccountID, &adminInt, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	o.IsAdmin = adminInt != 0
	o.CreatedAt = parseTime(created)
	return &o, nil
}

func (s *Store) CreateOwner(ctx context.Context, username, passwordHash string) (*Owner, error) {
	return s.createOwnerRow(ctx, username, passwordHash, "", false)
}

func (s *Store) CreateOwnerWithRole(ctx context.Context, username, passwordHash string, isAdmin bool) (*Owner, error) {
	return s.createOwnerRow(ctx, username, passwordHash, "", isAdmin)
}

func (s *Store) CreateGoogleOwner(ctx context.Context, username, googleAccountID string, isAdmin bool) (*Owner, error) {
	return s.createOwnerRow(ctx, username, "!google-oauth-only!", strings.TrimSpace(googleAccountID), isAdmin)
}

func (s *Store) createOwnerRow(ctx context.Context, username, passwordHash, googleAccountID string, isAdmin bool) (*Owner, error) {
	now := time.Now().UTC()
	adminInt := 0
	if isAdmin {
		adminInt = 1
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO owners (id, username, password_hash, google_account_id, is_admin, created_at) VALUES (1, ?, ?, ?, ?, ?)`,
		username, passwordHash, googleAccountID, adminInt, fmtTime(now),
	)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "constraint") {
			return nil, ErrAlreadyExists
		}
		return nil, err
	}
	return &Owner{
		Username:        username,
		PasswordHash:    passwordHash,
		GoogleAccountID: googleAccountID,
		IsAdmin:         isAdmin,
		CreatedAt:       now,
	}, nil
}

func (s *Store) SetOwnerGoogleAccountID(ctx context.Context, googleAccountID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE owners SET google_account_id = ? WHERE id = 1`, strings.TrimSpace(googleAccountID))
	return err
}

func (s *Store) CreateSession(ctx context.Context, sess Session) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (id, token_hash, csrf_token, ip_address, user_agent, expires_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		sess.ID, sess.TokenHash, sess.CSRFToken, sess.IPAddress, sess.UserAgent, fmtTime(sess.ExpiresAt), fmtTime(sess.CreatedAt),
	)
	return err
}

func (s *Store) GetValidSessionByTokenHash(ctx context.Context, tokenHash string, now time.Time) (*Session, error) {
	var sess Session
	var expStr, createdStr string
	err := s.readHandle().QueryRowContext(ctx,
		`SELECT id, token_hash, csrf_token, ip_address, user_agent, expires_at, created_at
		 FROM sessions WHERE token_hash = ?`,
		tokenHash,
	).Scan(&sess.ID, &sess.TokenHash, &sess.CSRFToken, &sess.IPAddress, &sess.UserAgent, &expStr, &createdStr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	sess.ExpiresAt = parseTime(expStr)
	sess.CreatedAt = parseTime(createdStr)
	if !sess.ExpiresAt.After(now) {
		_ = s.DeleteSessionByTokenHash(ctx, tokenHash)
		return nil, ErrNotFound
	}
	return &sess, nil
}

func (s *Store) DeleteSessionByTokenHash(ctx context.Context, tokenHash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}

func (s *Store) PruneExpiredSessions(ctx context.Context, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, fmtTime(now))
	return err
}

// --- OAuth Config & States ---

func (s *Store) GetOAuthConfig(ctx context.Context) (*OAuthConfig, error) {
	var cfg OAuthConfig
	var updated string
	err := s.readHandle().QueryRowContext(ctx,
		`SELECT client_id_enc, client_secret_enc, redirect_uri, scope_mode, updated_at FROM oauth_config WHERE id = 1`,
	).Scan(&cfg.ClientIDEnc, &cfg.ClientSecretEnc, &cfg.RedirectURI, &cfg.ScopeMode, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	cfg.UpdatedAt = parseTime(updated)
	return &cfg, nil
}

func (s *Store) SaveOAuthConfig(ctx context.Context, cfg OAuthConfig) error {
	now := fmtTime(time.Now().UTC())
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO oauth_config (id, client_id_enc, client_secret_enc, redirect_uri, scope_mode, updated_at)
		 VALUES (1, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   client_id_enc = excluded.client_id_enc,
		   client_secret_enc = excluded.client_secret_enc,
		   redirect_uri = excluded.redirect_uri,
		   scope_mode = excluded.scope_mode,
		   updated_at = excluded.updated_at`,
		cfg.ClientIDEnc, cfg.ClientSecretEnc, cfg.RedirectURI, cfg.ScopeMode, now,
	)
	return err
}

func (s *Store) DeleteOAuthConfig(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM oauth_config WHERE id = 1`)
	return err
}

func (s *Store) CreateOAuthState(ctx context.Context, st OAuthState) error {
	now := fmtTime(time.Now().UTC())
	_, _ = s.db.ExecContext(ctx, `DELETE FROM oauth_states WHERE expires_at <= ? OR used = 1`, now)
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO oauth_states (state_hash, code_verifier, redirect_uri, scope_mode, expires_at, used, created_at)
		 VALUES (?, ?, ?, ?, ?, 0, ?)`,
		st.StateHash, st.CodeVerifier, st.RedirectURI, st.ScopeMode, fmtTime(st.ExpiresAt), now,
	)
	return err
}

func (s *Store) ConsumeOAuthState(ctx context.Context, stateHash string, now time.Time) (*OAuthState, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var st OAuthState
	var expStr string
	var used int
	err = tx.QueryRowContext(ctx,
		`SELECT state_hash, code_verifier, redirect_uri, scope_mode, expires_at, used
		 FROM oauth_states WHERE state_hash = ?`,
		stateHash,
	).Scan(&st.StateHash, &st.CodeVerifier, &st.RedirectURI, &st.ScopeMode, &expStr, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	st.ExpiresAt = parseTime(expStr)
	if used != 0 || !st.ExpiresAt.After(now) {
		return nil, ErrNotFound
	}
	res, err := tx.ExecContext(ctx, `UPDATE oauth_states SET used = 1 WHERE state_hash = ? AND used = 0`, stateHash)
	if err != nil {
		return nil, err
	}
	affected, _ := res.RowsAffected()
	if affected != 1 {
		return nil, ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &st, nil
}

// --- Drive Accounts & Routing Policy ---

func (s *Store) UpsertDriveAccount(ctx context.Context, in DriveAccountInput) (*DriveAccount, error) {
	now := fmtTime(time.Now().UTC())

	var existingID, existingRefresh string
	err := s.db.QueryRowContext(ctx,
		`SELECT id, refresh_token_enc FROM drive_accounts WHERE google_account_id = ?`,
		in.GoogleAccountID,
	).Scan(&existingID, &existingRefresh)

	if err == nil {
		refreshEnc := in.RefreshTokenEnc
		if refreshEnc == "" {
			refreshEnc = existingRefresh
		}
		_, err = s.db.ExecContext(ctx,
			`UPDATE drive_accounts
			 SET email = ?, display_name = ?, avatar_url = ?, access_token_enc = ?, refresh_token_enc = ?,
			     token_expiry = ?, scope_mode = ?, status = 'active', last_error = '', updated_at = ?
			 WHERE id = ?`,
			in.Email, in.DisplayName, in.AvatarURL, in.AccessTokenEnc, refreshEnc,
			fmtTime(in.TokenExpiry), in.ScopeMode, now, existingID,
		)
		if err != nil {
			return nil, err
		}
		return s.GetDriveAccount(ctx, existingID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	var count int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_accounts`).Scan(&count)
	color := TilePalette[count%len(TilePalette)]
	alias := in.Email
	if alias == "" {
		alias = fmt.Sprintf("Drive %d", count+1)
	}

	id := newID()
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO drive_accounts (
			id, google_account_id, email, display_name, alias, color, avatar_url,
			access_token_enc, refresh_token_enc, token_expiry, scope_mode,
			status, sort_priority, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'active', ?, ?, ?)`,
		id, in.GoogleAccountID, in.Email, in.DisplayName, alias, color, in.AvatarURL,
		in.AccessTokenEnc, in.RefreshTokenEnc, fmtTime(in.TokenExpiry), in.ScopeMode,
		count, now, now,
	)
	if err != nil {
		return nil, err
	}
	return s.GetDriveAccount(ctx, id)
}

const selectAccountSQL = `
SELECT
	a.id, a.google_account_id, a.email, a.display_name, a.alias, a.color, a.avatar_url,
	a.access_token_enc, a.refresh_token_enc, a.token_expiry, a.root_folder_id,
	COALESCE(a.changes_page_token, ''),
	a.total_bytes, a.used_bytes, a.trash_bytes, a.scope_mode, a.status, a.last_error,
	a.last_synced_at, a.sort_priority, a.created_at,
	0 AS managed_files,
	0 AS managed_bytes
FROM drive_accounts a
`

func scanDriveAccount(scanner interface{ Scan(dest ...any) error }) (DriveAccount, error) {
	var a DriveAccount
	var expiryStr, createdStr string
	var totalBytes sql.NullInt64
	var syncedStr sql.NullString
	err := scanner.Scan(
		&a.ID, &a.GoogleAccountID, &a.Email, &a.DisplayName, &a.Alias, &a.Color, &a.AvatarURL,
		&a.AccessTokenEnc, &a.RefreshTokenEnc, &expiryStr, &a.RootFolderID,
		&a.ChangesPageToken,
		&totalBytes, &a.UsedBytes, &a.TrashBytes, &a.ScopeMode, &a.Status, &a.LastError,
		&syncedStr, &a.SortPriority, &createdStr,
		&a.ManagedFiles, &a.ManagedBytes,
	)
	if err != nil {
		return a, err
	}
	a.TokenExpiry = parseTime(expiryStr)
	a.CreatedAt = parseTime(createdStr)
	if totalBytes.Valid {
		t := totalBytes.Int64
		a.TotalBytes = &t
		avail := t - a.UsedBytes
		if avail < 0 {
			avail = 0
		}
		a.AvailableBytes = &avail
	}
	if syncedStr.Valid && syncedStr.String != "" {
		ts := parseTime(syncedStr.String)
		a.LastSyncedAt = &ts
	}
	return a, nil
}

func (s *Store) GetDriveAccount(ctx context.Context, id string) (*DriveAccount, error) {
	row := s.readHandle().QueryRowContext(ctx, selectAccountSQL+` WHERE a.id = ?`, id)
	acc, err := scanDriveAccount(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &acc, nil
}

func (s *Store) GetDriveAccountByGoogleID(ctx context.Context, googleAccountID string) (*DriveAccount, error) {
	row := s.readHandle().QueryRowContext(ctx, selectAccountSQL+` WHERE a.google_account_id = ?`, strings.TrimSpace(googleAccountID))
	acc, err := scanDriveAccount(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &acc, nil
}

func (s *Store) ListDriveAccounts(ctx context.Context) ([]DriveAccount, error) {
	rows, err := s.readHandle().QueryContext(ctx, selectAccountSQL+` ORDER BY a.sort_priority ASC, a.created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []DriveAccount{}
	for rows.Next() {
		acc, err := scanDriveAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, acc)
	}
	return out, rows.Err()
}

func (s *Store) UpdateDriveAccountTokens(ctx context.Context, id, accessEnc string, expiry time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE drive_accounts SET access_token_enc = ?, token_expiry = ?, last_error = '', updated_at = ? WHERE id = ?`,
		accessEnc, fmtTime(expiry), fmtTime(time.Now().UTC()), id,
	)
	return err
}

func (s *Store) UpdateDriveAccountRootFolder(ctx context.Context, id, rootFolderID string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE drive_accounts SET root_folder_id = ?, updated_at = ? WHERE id = ?`,
		rootFolderID, fmtTime(time.Now().UTC()), id,
	)
	return err
}

func (s *Store) UpdateDriveAccountQuota(ctx context.Context, id string, totalBytes *int64, usedBytes, trashBytes int64, syncedAt time.Time) error {
	var total sql.NullInt64
	if totalBytes != nil {
		total = sql.NullInt64{Int64: *totalBytes, Valid: true}
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE drive_accounts
		 SET total_bytes = ?, used_bytes = ?, trash_bytes = ?, last_synced_at = ?, last_error = '', updated_at = ?
		 WHERE id = ?`,
		total, usedBytes, trashBytes, fmtTime(syncedAt), fmtTime(time.Now().UTC()), id,
	)
	return err
}

func (s *Store) UpdateDriveAccountError(ctx context.Context, id, errMsg string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE drive_accounts SET last_error = ?, updated_at = ? WHERE id = ?`,
		errMsg, fmtTime(time.Now().UTC()), id,
	)
	return err
}

func (s *Store) UpdateDriveAccountMeta(ctx context.Context, id, alias, color string) (*DriveAccount, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE drive_accounts SET alias = ?, color = ?, updated_at = ? WHERE id = ?`,
		alias, color, fmtTime(time.Now().UTC()), id,
	)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	return s.GetDriveAccount(ctx, id)
}

func (s *Store) DeleteDriveAccount(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM drive_accounts WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) GetRoutingPolicy(ctx context.Context) (RoutingPolicy, error) {
	var p RoutingPolicy
	err := s.readHandle().QueryRowContext(ctx, `SELECT mode, rr_cursor FROM routing_policy WHERE id = 1`).
		Scan(&p.Mode, &p.RoundRobinCursor)
	if errors.Is(err, sql.ErrNoRows) {
		return RoutingPolicy{Mode: "most_available", RoundRobinCursor: 0}, nil
	}
	return p, err
}

func (s *Store) SaveRoutingPolicy(ctx context.Context, mode string, orderedAccountIDs []string) (RoutingPolicy, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RoutingPolicy{}, err
	}
	defer func() { _ = tx.Rollback() }()

	now := fmtTime(time.Now().UTC())
	_, err = tx.ExecContext(ctx,
		`INSERT INTO routing_policy (id, mode, rr_cursor, updated_at) VALUES (1, ?, 0, ?)
		 ON CONFLICT(id) DO UPDATE SET mode = excluded.mode, updated_at = excluded.updated_at`,
		mode, now,
	)
	if err != nil {
		return RoutingPolicy{}, err
	}

	for idx, id := range orderedAccountIDs {
		if _, err := tx.ExecContext(ctx, `UPDATE drive_accounts SET sort_priority = ?, updated_at = ? WHERE id = ?`, idx, now, id); err != nil {
			return RoutingPolicy{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return RoutingPolicy{}, err
	}
	return s.GetRoutingPolicy(ctx)
}

func (s *Store) NextRoundRobinCursor(ctx context.Context) (int, error) {
	now := fmtTime(time.Now().UTC())
	_, _ = s.db.ExecContext(ctx,
		`INSERT INTO routing_policy (id, mode, rr_cursor, updated_at) VALUES (1, 'round_robin', 0, ?)
		 ON CONFLICT(id) DO NOTHING`, now,
	)
	var cursor int
	if err := s.db.QueryRowContext(ctx, `SELECT rr_cursor FROM routing_policy WHERE id = 1`).Scan(&cursor); err != nil {
		return 0, err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE routing_policy SET rr_cursor = rr_cursor + 1, updated_at = ? WHERE id = 1`, now)
	return cursor, err
}

// --- Folders & Drive Folder Mappings ---

func (s *Store) CreateFolder(ctx context.Context, parentID *string, name, color string) (*Folder, error) {
	if parentID != nil && *parentID != "" {
		if _, err := s.GetFolder(ctx, *parentID); err != nil {
			return nil, err
		}
	} else {
		parentID = nil
	}
	if color == "" {
		color = "#E6AF2E"
	}
	id := newID()
	now := time.Now().UTC()
	var p sql.NullString
	if parentID != nil {
		p = sql.NullString{String: *parentID, Valid: true}
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO folders (id, parent_id, name, color, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		id, p, name, color, fmtTime(now), fmtTime(now),
	)
	if err != nil {
		return nil, err
	}
	return s.GetFolder(ctx, id)
}

func (s *Store) GetFolder(ctx context.Context, id string) (*Folder, error) {
	var f Folder
	var parent, driveFID, accIDsCSV, colorsCSV sql.NullString
	var created, updated string
	err := s.readHandle().QueryRowContext(ctx,
		`SELECT fo.id, fo.parent_id, fo.name, fo.color, fo.created_at, fo.updated_at,
		        (SELECT COUNT(*) FROM files fi WHERE fi.folder_id = fo.id AND fi.trashed = 0) AS file_count,
		        (SELECT m0.drive_folder_id FROM folder_drive_mappings m0 WHERE m0.folder_id = fo.id LIMIT 1) AS drive_fid,
		        (SELECT GROUP_CONCAT(DISTINCT aid) FROM (
		           SELECT m.account_id AS aid FROM folder_drive_mappings m WHERE m.folder_id = fo.id
		           UNION
		           SELECT fi2.account_id AS aid FROM files fi2 WHERE fi2.folder_id = fo.id AND fi2.trashed = 0
		        )) AS acc_ids,
		        (SELECT GROUP_CONCAT(DISTINCT col) FROM (
		           SELECT a1.color AS col FROM folder_drive_mappings m JOIN drive_accounts a1 ON a1.id = m.account_id WHERE m.folder_id = fo.id
		           UNION
		           SELECT a2.color AS col FROM files fi2 JOIN drive_accounts a2 ON a2.id = fi2.account_id WHERE fi2.folder_id = fo.id AND fi2.trashed = 0
		        )) AS acc_colors
		 FROM folders fo WHERE fo.id = ?`, id,
	).Scan(&f.ID, &parent, &f.Name, &f.Color, &created, &updated, &f.FileCount, &driveFID, &accIDsCSV, &colorsCSV)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if parent.Valid {
		v := parent.String
		f.ParentID = &v
	}
	if driveFID.Valid {
		f.DriveFolderID = driveFID.String
	}
	f.AccountIDs = splitCSV(accIDsCSV)
	f.AccountColors = splitCSV(colorsCSV)
	f.CreatedAt = parseTime(created)
	f.UpdatedAt = parseTime(updated)
	return &f, nil
}

func splitCSV(ns sql.NullString) []string {
	if !ns.Valid || strings.TrimSpace(ns.String) == "" {
		return []string{}
	}
	parts := strings.Split(ns.String, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func (s *Store) FindOrCreateFolderByName(ctx context.Context, parentID *string, name, color string) (*Folder, error) {
	var existingID string
	var err error
	if parentID == nil || *parentID == "" {
		err = s.readHandle().QueryRowContext(ctx,
			`SELECT id FROM folders WHERE parent_id IS NULL AND name = ? COLLATE NOCASE LIMIT 1`,
			name,
		).Scan(&existingID)
	} else {
		err = s.readHandle().QueryRowContext(ctx,
			`SELECT id FROM folders WHERE parent_id = ? AND name = ? COLLATE NOCASE LIMIT 1`,
			*parentID, name,
		).Scan(&existingID)
	}
	if err == nil && existingID != "" {
		return s.GetFolder(ctx, existingID)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return s.CreateFolder(ctx, parentID, name, color)
}

func (s *Store) ListFolders(ctx context.Context, parentID *string, all bool) ([]Folder, error) {
	return s.ListFoldersFiltered(ctx, parentID, all, "")
}

func (s *Store) ListFoldersFiltered(ctx context.Context, parentID *string, all bool, accountID string) ([]Folder, error) {
	var args []any
	countSubquery := `(SELECT COUNT(*) FROM files fi WHERE fi.folder_id = fo.id AND fi.trashed = 0)`
	if accountID != "" {
		countSubquery = `(SELECT COUNT(*) FROM files fi WHERE fi.folder_id = fo.id AND fi.trashed = 0 AND fi.account_id = ?)`
		args = append(args, accountID)
	}

	dfidSubquery := `(SELECT m0.drive_folder_id FROM folder_drive_mappings m0 WHERE m0.folder_id = fo.id LIMIT 1)`
	if accountID != "" {
		dfidSubquery = `(SELECT m0.drive_folder_id FROM folder_drive_mappings m0 WHERE m0.folder_id = fo.id AND m0.account_id = ? LIMIT 1)`
		args = append(args, accountID)
	}

	query := fmt.Sprintf(`
		SELECT fo.id, fo.parent_id, fo.name, fo.color, fo.created_at, fo.updated_at,
		       %s AS file_count,
		       %s AS drive_fid,
		       (SELECT GROUP_CONCAT(DISTINCT aid) FROM (
		          SELECT m.account_id AS aid FROM folder_drive_mappings m WHERE m.folder_id = fo.id
		          UNION
		          SELECT fi2.account_id AS aid FROM files fi2 WHERE fi2.folder_id = fo.id AND fi2.trashed = 0
		       )) AS acc_ids,
		       (SELECT GROUP_CONCAT(DISTINCT col) FROM (
		          SELECT a1.color AS col FROM folder_drive_mappings m JOIN drive_accounts a1 ON a1.id = m.account_id WHERE m.folder_id = fo.id
		          UNION
		          SELECT a2.color AS col FROM files fi2 JOIN drive_accounts a2 ON a2.id = fi2.account_id WHERE fi2.folder_id = fo.id AND fi2.trashed = 0
		       )) AS acc_colors
		FROM folders fo`, countSubquery, dfidSubquery)

	var where []string
	if !all {
		if parentID == nil || *parentID == "" {
			where = append(where, `fo.parent_id IS NULL`)
		} else {
			where = append(where, `fo.parent_id = ?`)
			args = append(args, *parentID)
		}
	}
	if accountID != "" && !all {
		where = append(where, `(
			EXISTS (SELECT 1 FROM folder_drive_mappings m WHERE m.folder_id = fo.id AND m.account_id = ?)
			OR EXISTS (SELECT 1 FROM files fi3 WHERE fi3.folder_id = fo.id AND fi3.trashed = 0 AND fi3.account_id = ?)
		)`)
		args = append(args, accountID, accountID)
	}
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, " AND ")
	}
	query += ` ORDER BY fo.name COLLATE NOCASE ASC`

	rows, err := s.readHandle().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Folder{}
	for rows.Next() {
		var f Folder
		var parent, driveFID, accIDsCSV, colorsCSV sql.NullString
		var created, updated string
		if err := rows.Scan(&f.ID, &parent, &f.Name, &f.Color, &created, &updated, &f.FileCount, &driveFID, &accIDsCSV, &colorsCSV); err != nil {
			return nil, err
		}
		if parent.Valid {
			v := parent.String
			f.ParentID = &v
		}
		if driveFID.Valid {
			f.DriveFolderID = driveFID.String
		}
		f.AccountIDs = splitCSV(accIDsCSV)
		f.AccountColors = splitCSV(colorsCSV)
		f.CreatedAt = parseTime(created)
		f.UpdatedAt = parseTime(updated)
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) GetFolderBreadcrumbs(ctx context.Context, id string) ([]Folder, error) {
	chain := []Folder{}
	curr := id
	seen := map[string]bool{}
	for curr != "" && !seen[curr] {
		seen[curr] = true
		f, err := s.GetFolder(ctx, curr)
		if err != nil {
			return nil, err
		}
		chain = append([]Folder{*f}, chain...)
		if f.ParentID != nil {
			curr = *f.ParentID
		} else {
			curr = ""
		}
	}
	return chain, nil
}

func (s *Store) UpdateFolder(ctx context.Context, id string, name, color *string, setParent bool, parentID *string) (*Folder, error) {
	existing, err := s.GetFolder(ctx, id)
	if err != nil {
		return nil, err
	}

	newName := existing.Name
	if name != nil && strings.TrimSpace(*name) != "" {
		newName = strings.TrimSpace(*name)
	}
	newColor := existing.Color
	if color != nil && strings.TrimSpace(*color) != "" {
		newColor = strings.TrimSpace(*color)
	}
	newParent := existing.ParentID
	if setParent {
		if parentID != nil && *parentID != "" {
			if *parentID == id {
				return nil, ErrInvalidParent
			}
			// Prevent cycles by walking ancestors of target parent
			ancestors, err := s.GetFolderBreadcrumbs(ctx, *parentID)
			if err != nil {
				return nil, err
			}
			for _, anc := range ancestors {
				if anc.ID == id {
					return nil, ErrInvalidParent
				}
			}
			newParent = parentID
		} else {
			newParent = nil
		}
	}

	var p sql.NullString
	if newParent != nil {
		p = sql.NullString{String: *newParent, Valid: true}
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE folders SET name = ?, color = ?, parent_id = ?, updated_at = ? WHERE id = ?`,
		newName, newColor, p, fmtTime(time.Now().UTC()), id,
	)
	if err != nil {
		return nil, err
	}
	return s.GetFolder(ctx, id)
}

func (s *Store) DeleteFolder(ctx context.Context, id string) error {
	// Collect folder and all descendants so contained files are moved to Trash safely
	allFolders, err := s.ListFolders(ctx, nil, true)
	if err != nil {
		return err
	}
	exists := false
	for _, f := range allFolders {
		if f.ID == id {
			exists = true
			break
		}
	}
	if !exists {
		return ErrNotFound
	}

	desc := map[string]bool{id: true}
	changed := true
	for changed {
		changed = false
		for _, f := range allFolders {
			if f.ParentID != nil && desc[*f.ParentID] && !desc[f.ID] {
				desc[f.ID] = true
				changed = true
			}
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	now := fmtTime(time.Now().UTC())
	for fid := range desc {
		if _, err := tx.ExecContext(ctx,
			`UPDATE files SET trashed = 1, trashed_at = ?, folder_id = NULL, updated_at = ? WHERE folder_id = ? AND trashed = 0`,
			now, now, fid,
		); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM folders WHERE id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetFolderDriveMapping(ctx context.Context, folderID, accountID string) (string, error) {
	var driveFolderID string
	err := s.readHandle().QueryRowContext(ctx,
		`SELECT drive_folder_id FROM folder_drive_mappings WHERE folder_id = ? AND account_id = ? LIMIT 1`,
		folderID, accountID,
	).Scan(&driveFolderID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return driveFolderID, err
}

func (s *Store) GetLocalFolderByDriveID(ctx context.Context, accountID, driveFolderID string) (string, error) {
	var folderID string
	err := s.readHandle().QueryRowContext(ctx,
		`SELECT folder_id FROM folder_drive_mappings WHERE account_id = ? AND drive_folder_id = ?`,
		accountID, driveFolderID,
	).Scan(&folderID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return folderID, err
}

func (s *Store) SetFolderDriveMapping(ctx context.Context, folderID, accountID, driveFolderID string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO folder_drive_mappings (folder_id, account_id, drive_folder_id) VALUES (?, ?, ?)
		 ON CONFLICT(account_id, drive_folder_id) DO UPDATE SET folder_id = excluded.folder_id`,
		folderID, accountID, driveFolderID,
	)
	return err
}

type SyncedFolderSpec struct {
	DriveFolderID string
	LocalParentID string
	Name          string
	Color         string
}

// BatchEnsureSyncedFoldersLevel atomically resolves or creates local unified folders and Drive folder mappings
// for one BFS depth level in short cooperative chunks, allowing concurrent multi-account Drive syncs and
// live OAuth callbacks to interleave smoothly without write-lock starvation.
func (s *Store) BatchEnsureSyncedFoldersLevel(
	ctx context.Context,
	accountID string,
	specs []SyncedFolderSpec,
	chunkSize int,
) (map[string]string, error) {
	out := make(map[string]string, len(specs))
	if len(specs) == 0 {
		return out, nil
	}
	if chunkSize <= 0 || chunkSize > 500 {
		chunkSize = 200
	}
	now := fmtTime(time.Now().UTC())

	for start := 0; start < len(specs); start += chunkSize {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		end := start + chunkSize
		if end > len(specs) {
			end = len(specs)
		}

		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return out, err
		}

		findMappedStmt, err1 := tx.PrepareContext(ctx,
			`SELECT m.folder_id FROM folder_drive_mappings m
			 JOIN folders fo ON fo.id = m.folder_id
			 WHERE m.account_id = ? AND m.drive_folder_id = ? LIMIT 1`)
		findByNameRootStmt, err2 := tx.PrepareContext(ctx,
			`SELECT id FROM folders WHERE parent_id IS NULL AND name = ? COLLATE NOCASE LIMIT 1`)
		findByNameChildStmt, err3 := tx.PrepareContext(ctx,
			`SELECT id FROM folders WHERE parent_id = ? AND name = ? COLLATE NOCASE LIMIT 1`)
		insertFolderStmt, err4 := tx.PrepareContext(ctx,
			`INSERT INTO folders (id, parent_id, name, color, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`)
		upsertMapStmt, err5 := tx.PrepareContext(ctx,
			`INSERT INTO folder_drive_mappings (folder_id, account_id, drive_folder_id) VALUES (?, ?, ?)
			 ON CONFLICT(account_id, drive_folder_id) DO UPDATE SET folder_id = excluded.folder_id`)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil {
			if findMappedStmt != nil {
				_ = findMappedStmt.Close()
			}
			if findByNameRootStmt != nil {
				_ = findByNameRootStmt.Close()
			}
			if findByNameChildStmt != nil {
				_ = findByNameChildStmt.Close()
			}
			if insertFolderStmt != nil {
				_ = insertFolderStmt.Close()
			}
			if upsertMapStmt != nil {
				_ = upsertMapStmt.Close()
			}
			_ = tx.Rollback()
			return out, errors.Join(err1, err2, err3, err4, err5)
		}

		var stepErr error
		for i := start; i < end; i++ {
			sp := specs[i]
			var localID string
			if qErr := findMappedStmt.QueryRowContext(ctx, accountID, sp.DriveFolderID).Scan(&localID); qErr == nil && localID != "" {
				out[sp.DriveFolderID] = localID
				continue
			}

			if sp.LocalParentID == "" {
				_ = findByNameRootStmt.QueryRowContext(ctx, sp.Name).Scan(&localID)
			} else {
				_ = findByNameChildStmt.QueryRowContext(ctx, sp.LocalParentID, sp.Name).Scan(&localID)
			}

			if localID == "" {
				localID = newID()
				color := sp.Color
				if color == "" {
					color = "#E6AF2E"
				}
				var p sql.NullString
				if sp.LocalParentID != "" {
					p = sql.NullString{String: sp.LocalParentID, Valid: true}
				}
				if _, iErr := insertFolderStmt.ExecContext(ctx, localID, p, sp.Name, color, now, now); iErr != nil {
					stepErr = iErr
					break
				}
			}

			if _, mErr := upsertMapStmt.ExecContext(ctx, localID, accountID, sp.DriveFolderID); mErr != nil {
				stepErr = mErr
				break
			}
			out[sp.DriveFolderID] = localID
		}

		_ = findMappedStmt.Close()
		_ = findByNameRootStmt.Close()
		_ = findByNameChildStmt.Close()
		_ = insertFolderStmt.Close()
		_ = upsertMapStmt.Close()

		if stepErr != nil {
			_ = tx.Rollback()
			return out, stepErr
		}
		if cErr := tx.Commit(); cErr != nil {
			return out, cErr
		}
		runtime.Gosched()
	}

	return out, nil
}

func (s *Store) ReconcileAccountFolderMappings(ctx context.Context, accountID string, activeDriveFolderIDs map[string]bool) error {
	rows, err := s.readHandle().QueryContext(ctx, `SELECT drive_folder_id FROM folder_drive_mappings WHERE account_id = ?`, accountID)
	if err != nil {
		return err
	}
	var stale []string
	for rows.Next() {
		var dfid string
		if err := rows.Scan(&dfid); err == nil && !activeDriveFolderIDs[dfid] {
			stale = append(stale, dfid)
		}
	}
	rows.Close()

	const batchSize = 400
	for start := 0; start < len(stale); start += batchSize {
		end := start + batchSize
		if end > len(stale) {
			end = len(stale)
		}
		tx, txErr := s.db.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		stmt, prepErr := tx.PrepareContext(ctx, `DELETE FROM folder_drive_mappings WHERE account_id = ? AND drive_folder_id = ?`)
		if prepErr != nil {
			_ = tx.Rollback()
			return prepErr
		}
		for _, dfid := range stale[start:end] {
			_, _ = stmt.ExecContext(ctx, accountID, dfid)
		}
		_ = stmt.Close()
		if err := tx.Commit(); err != nil {
			return err
		}
		runtime.Gosched()
	}
	return nil
}

// --- Files ---

const selectFileViewSQL = `
SELECT
	f.id, f.account_id, a.email, a.alias, a.color,
	f.folder_id, COALESCE(fo.name, ''),
	f.drive_file_id, f.name, f.mime_type, f.size_bytes, f.checksum, f.web_view_link,
	COALESCE(f.origin, 'tessera'),
	f.trashed, f.trashed_at, f.created_at, f.updated_at
FROM files f
JOIN drive_accounts a ON a.id = f.account_id
LEFT JOIN folders fo ON fo.id = f.folder_id
`

func scanFileView(scanner interface{ Scan(dest ...any) error }) (FileView, error) {
	var fv FileView
	var folderID, trashedAt sql.NullString
	var trashedInt int
	var createdStr, updatedStr string
	err := scanner.Scan(
		&fv.ID, &fv.AccountID, &fv.AccountEmail, &fv.AccountAlias, &fv.AccountColor,
		&folderID, &fv.FolderName,
		&fv.DriveFileID, &fv.Name, &fv.MimeType, &fv.SizeBytes, &fv.Checksum, &fv.WebViewLink,
		&fv.Origin,
		&trashedInt, &trashedAt, &createdStr, &updatedStr,
	)
	if err != nil {
		return fv, err
	}
	if folderID.Valid && folderID.String != "" {
		v := folderID.String
		fv.FolderID = &v
	}
	fv.Trashed = trashedInt != 0
	if trashedAt.Valid && trashedAt.String != "" {
		ts := parseTime(trashedAt.String)
		fv.TrashedAt = &ts
	}
	fv.CreatedAt = parseTime(createdStr)
	fv.UpdatedAt = parseTime(updatedStr)
	return fv, nil
}

func (s *Store) UpsertFile(ctx context.Context, in FileInput) (*FileView, error) {
	nowTime := time.Now().UTC()
	now := fmtTime(nowTime)
	createdStr := now
	if in.CreatedAt != nil && !in.CreatedAt.IsZero() {
		createdStr = fmtTime(*in.CreatedAt)
	}
	origin := in.Origin
	if origin != "existing" {
		origin = "tessera"
	}

	var folder sql.NullString
	if in.FolderID != nil && *in.FolderID != "" {
		folder = sql.NullString{String: *in.FolderID, Valid: true}
	}

	var existingID, existingOrigin string
	err := s.db.QueryRowContext(ctx,
		`SELECT id, COALESCE(origin, 'tessera') FROM files WHERE account_id = ? AND drive_file_id = ?`,
		in.AccountID, in.DriveFileID,
	).Scan(&existingID, &existingOrigin)
	if err == nil {
		// Never downgrade a Tessera-uploaded file to metadata-only origin during background sync
		if existingOrigin == "tessera" {
			origin = "tessera"
		}
		_, err = s.db.ExecContext(ctx,
			`UPDATE files
			 SET folder_id = ?, name = ?, mime_type = ?, size_bytes = ?, checksum = ?, web_view_link = ?,
			     origin = ?, trashed = 0, trashed_at = NULL, updated_at = ?
			 WHERE id = ?`,
			folder, in.Name, in.MimeType, in.SizeBytes, in.Checksum, in.WebViewLink, origin, now, existingID,
		)
		if err != nil {
			return nil, err
		}
		return s.GetFile(ctx, existingID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	id := newID()
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO files (
			id, account_id, folder_id, drive_file_id, name, mime_type, size_bytes,
			checksum, web_view_link, origin, trashed, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`,
		id, in.AccountID, folder, in.DriveFileID, in.Name, in.MimeType, in.SizeBytes,
		in.Checksum, in.WebViewLink, origin, createdStr, now,
	)
	if err != nil {
		return nil, err
	}
	return s.GetFile(ctx, id)
}

func (s *Store) GetFile(ctx context.Context, id string) (*FileView, error) {
	row := s.readHandle().QueryRowContext(ctx, selectFileViewSQL+` WHERE f.id = ?`, id)
	fv, err := scanFileView(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &fv, nil
}

func (s *Store) ListFiles(ctx context.Context, filter FileFilter) ([]FileView, error) {
	var clauses []string
	var args []any

	if filter.Trashed {
		clauses = append(clauses, `f.trashed = 1`)
	} else {
		clauses = append(clauses, `f.trashed = 0`)
	}

	if filter.AccountID != "" {
		clauses = append(clauses, `f.account_id = ?`)
		args = append(args, filter.AccountID)
	}

	if !filter.Trashed && !filter.AllLevels && filter.Query == "" && filter.Kind == "" {
		if filter.FolderID == "" {
			clauses = append(clauses, `f.folder_id IS NULL`)
		} else {
			clauses = append(clauses, `f.folder_id = ?`)
			args = append(args, filter.FolderID)
		}
	} else if filter.FolderID != "" {
		clauses = append(clauses, `f.folder_id = ?`)
		args = append(args, filter.FolderID)
	}

	if q := strings.TrimSpace(filter.Query); q != "" {
		clauses = append(clauses, `f.name LIKE ?`)
		args = append(args, "%"+q+"%")
	}

	switch filter.Kind {
	case "image":
		clauses = append(clauses, `f.mime_type LIKE 'image/%'`)
	case "video":
		clauses = append(clauses, `f.mime_type LIKE 'video/%'`)
	case "audio":
		clauses = append(clauses, `f.mime_type LIKE 'audio/%'`)
	case "pdf":
		clauses = append(clauses, `f.mime_type = 'application/pdf'`)
	case "doc":
		clauses = append(clauses, `(f.mime_type LIKE 'text/%' OR f.mime_type LIKE 'application/vnd.google-apps.%' OR f.mime_type LIKE '%word%' OR f.mime_type LIKE '%sheet%' OR f.mime_type LIKE '%presentation%')`)
	case "archive":
		clauses = append(clauses, `(f.mime_type LIKE '%zip%' OR f.mime_type LIKE '%tar%' OR f.mime_type LIKE '%gzip%' OR f.mime_type LIKE '%7z%' OR f.mime_type LIKE '%rar%')`)
	}

	sqlQuery := selectFileViewSQL + ` WHERE ` + strings.Join(clauses, " AND ") + ` ORDER BY f.created_at DESC`
	if filter.Limit > 0 {
		sqlQuery += fmt.Sprintf(" LIMIT %d", filter.Limit)
		if filter.Offset > 0 {
			sqlQuery += fmt.Sprintf(" OFFSET %d", filter.Offset)
		}
	}
	rows, err := s.readHandle().QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []FileView{}
	for rows.Next() {
		fv, err := scanFileView(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, fv)
	}
	return out, rows.Err()
}

func (s *Store) UpdateFile(ctx context.Context, id string, name *string, setFolder bool, folderID *string) (*FileView, error) {
	existing, err := s.GetFile(ctx, id)
	if err != nil {
		return nil, err
	}
	newName := existing.Name
	if name != nil && strings.TrimSpace(*name) != "" {
		newName = strings.TrimSpace(*name)
	}
	newFolder := existing.FolderID
	if setFolder {
		if folderID != nil && *folderID != "" {
			if _, err := s.GetFolder(ctx, *folderID); err != nil {
				return nil, err
			}
			newFolder = folderID
		} else {
			newFolder = nil
		}
	}
	var f sql.NullString
	if newFolder != nil {
		f = sql.NullString{String: *newFolder, Valid: true}
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE files SET name = ?, folder_id = ?, updated_at = ? WHERE id = ?`,
		newName, f, fmtTime(time.Now().UTC()), id,
	)
	if err != nil {
		return nil, err
	}
	return s.GetFile(ctx, id)
}

func (s *Store) SetFileTrashed(ctx context.Context, id string, trashed bool) error {
	now := fmtTime(time.Now().UTC())
	var trashedInt int
	var trashedAt sql.NullString
	if trashed {
		trashedInt = 1
		trashedAt = sql.NullString{String: now, Valid: true}
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE files SET trashed = ?, trashed_at = ?, updated_at = ? WHERE id = ?`,
		trashedInt, trashedAt, now, id,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteFileRecord(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM files WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ReconcileAccountSyncedFiles marks previously-active files on accountID as trashed if they disappeared remotely.
func (s *Store) ReconcileAccountSyncedFiles(ctx context.Context, accountID string, activeDriveIDs map[string]bool) (int, error) {
	rows, err := s.readHandle().QueryContext(ctx, `SELECT id, drive_file_id FROM files WHERE account_id = ? AND trashed = 0`, accountID)
	if err != nil {
		return 0, err
	}
	var missing []string
	for rows.Next() {
		var id, dfid string
		if err := rows.Scan(&id, &dfid); err != nil {
			rows.Close()
			return 0, err
		}
		if !activeDriveIDs[dfid] {
			missing = append(missing, id)
		}
	}
	rows.Close()

	now := fmtTime(time.Now().UTC())
	const batchSize = 500
	for start := 0; start < len(missing); start += batchSize {
		end := start + batchSize
		if end > len(missing) {
			end = len(missing)
		}
		tx, txErr := s.db.BeginTx(ctx, nil)
		if txErr != nil {
			return 0, txErr
		}
		stmt, prepErr := tx.PrepareContext(ctx, `UPDATE files SET trashed = 1, trashed_at = ?, updated_at = ? WHERE id = ?`)
		if prepErr != nil {
			_ = tx.Rollback()
			return 0, prepErr
		}
		for _, id := range missing[start:end] {
			_, _ = stmt.ExecContext(ctx, now, now, id)
		}
		_ = stmt.Close()
		if err := tx.Commit(); err != nil {
			return 0, err
		}
		runtime.Gosched()
	}
	return len(missing), nil
}

// ListRawFolders loads all folders without expensive per-folder file subqueries (used by the in-memory tree/fzf index).
func (s *Store) ListRawFolders(ctx context.Context) ([]Folder, error) {
	rows, err := s.readHandle().QueryContext(ctx,
		`SELECT id, parent_id, name, color, created_at, updated_at FROM folders ORDER BY name COLLATE NOCASE ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Folder{}
	for rows.Next() {
		var f Folder
		var parent sql.NullString
		var created, updated string
		if err := rows.Scan(&f.ID, &parent, &f.Name, &f.Color, &created, &updated); err != nil {
			return nil, err
		}
		if parent.Valid && parent.String != "" {
			v := parent.String
			f.ParentID = &v
		}
		f.AccountIDs = []string{}
		f.AccountColors = []string{}
		f.CreatedAt = parseTime(created)
		f.UpdatedAt = parseTime(updated)
		out = append(out, f)
	}
	return out, rows.Err()
}

// ListAllFolderMappings loads all Drive folder mappings in a single sequential scan.
func (s *Store) ListAllFolderMappings(ctx context.Context) ([]FolderMapping, error) {
	rows, err := s.readHandle().QueryContext(ctx,
		`SELECT folder_id, account_id, drive_folder_id FROM folder_drive_mappings`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []FolderMapping
	for rows.Next() {
		var m FolderMapping
		if err := rows.Scan(&m.FolderID, &m.AccountID, &m.DriveFolderID); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// fastParseUnix parses RFC3339 UTC strings ("2026-12-15T11:20:00...") without allocation.
func fastParseUnix(s string) int64 {
	if len(s) >= 19 && s[4] == '-' && s[7] == '-' && s[10] == 'T' && s[13] == ':' && s[16] == ':' {
		y := int(s[0]-'0')*1000 + int(s[1]-'0')*100 + int(s[2]-'0')*10 + int(s[3]-'0')
		mo := int(s[5]-'0')*10 + int(s[6]-'0')
		d := int(s[8]-'0')*10 + int(s[9]-'0')
		hh := int(s[11]-'0')*10 + int(s[12]-'0')
		mm := int(s[14]-'0')*10 + int(s[15]-'0')
		ss := int(s[17]-'0')*10 + int(s[18]-'0')
		if y >= 1970 && mo >= 1 && mo <= 12 && d >= 1 && d <= 31 {
			return time.Date(y, time.Month(mo), d, hh, mm, ss, 0, time.UTC).Unix()
		}
	}
	return parseTime(s).Unix()
}

// StreamIndexFiles sequentially scans compact file metadata for the in-memory fzf & tree index.
func (s *Store) StreamIndexFiles(ctx context.Context, fn func(IndexFileRow) error) error {
	rows, err := s.readHandle().QueryContext(ctx,
		`SELECT rowid, account_id, COALESCE(folder_id, ''), name, mime_type, size_bytes, trashed, created_at FROM files`,
	)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var r IndexFileRow
		var trashedInt int
		var createdStr string
		if err := rows.Scan(&r.RowID, &r.AccountID, &r.FolderID, &r.Name, &r.MimeType, &r.SizeBytes, &trashedInt, &createdStr); err != nil {
			return err
		}
		r.Trashed = trashedInt != 0
		r.CreatedUnix = fastParseUnix(createdStr)
		if err := fn(r); err != nil {
			return err
		}
	}
	return rows.Err()
}

// GetIndexFileByID returns the compact index row (including SQLite rowid) for a single file ID.
func (s *Store) GetIndexFileByID(ctx context.Context, id string) (IndexFileRow, error) {
	var r IndexFileRow
	var trashedInt int
	var createdStr string
	err := s.readHandle().QueryRowContext(ctx,
		`SELECT rowid, id, account_id, COALESCE(folder_id, ''), name, mime_type, size_bytes, trashed, created_at FROM files WHERE id = ?`,
		id,
	).Scan(&r.RowID, &r.ID, &r.AccountID, &r.FolderID, &r.Name, &r.MimeType, &r.SizeBytes, &trashedInt, &createdStr)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	r.Trashed = trashedInt != 0
	r.CreatedUnix = fastParseUnix(createdStr)
	return r, nil
}

// GetFilesByRowIDs fetches full FileView records for a bounded slice of SQLite rowids, preserving the exact input order.
func (s *Store) GetFilesByRowIDs(ctx context.Context, rowIDs []int64) ([]FileView, error) {
	if len(rowIDs) == 0 {
		return []FileView{}, nil
	}
	placeholders := make([]string, len(rowIDs))
	args := make([]any, len(rowIDs))
	for i, rid := range rowIDs {
		placeholders[i] = "?"
		args[i] = rid
	}

	q := `
SELECT
	f.rowid,
	f.id, f.account_id, a.email, a.alias, a.color,
	f.folder_id, COALESCE(fo.name, ''),
	f.drive_file_id, f.name, f.mime_type, f.size_bytes, f.checksum, f.web_view_link,
	COALESCE(f.origin, 'tessera'),
	f.trashed, f.trashed_at, f.created_at, f.updated_at
FROM files f
JOIN drive_accounts a ON a.id = f.account_id
LEFT JOIN folders fo ON fo.id = f.folder_id
WHERE f.rowid IN (` + strings.Join(placeholders, ",") + `)`

	rows, err := s.readHandle().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byRowID := make(map[int64]FileView, len(rowIDs))
	for rows.Next() {
		var rid int64
		var fv FileView
		var folderID, trashedAt sql.NullString
		var trashedInt int
		var createdStr, updatedStr string
		if err := rows.Scan(
			&rid,
			&fv.ID, &fv.AccountID, &fv.AccountEmail, &fv.AccountAlias, &fv.AccountColor,
			&folderID, &fv.FolderName,
			&fv.DriveFileID, &fv.Name, &fv.MimeType, &fv.SizeBytes, &fv.Checksum, &fv.WebViewLink,
			&fv.Origin,
			&trashedInt, &trashedAt, &createdStr, &updatedStr,
		); err != nil {
			return nil, err
		}
		if folderID.Valid && folderID.String != "" {
			v := folderID.String
			fv.FolderID = &v
		}
		fv.Trashed = trashedInt != 0
		if trashedAt.Valid && trashedAt.String != "" {
			ts := parseTime(trashedAt.String)
			fv.TrashedAt = &ts
		}
		fv.CreatedAt = parseTime(createdStr)
		fv.UpdatedAt = parseTime(updatedStr)
		byRowID[rid] = fv
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]FileView, 0, len(rowIDs))
	for _, rid := range rowIDs {
		if fv, ok := byRowID[rid]; ok {
			out = append(out, fv)
		}
	}
	return out, nil
}

// BatchUpsertFiles upserts files in chunked prepared SQLite transactions so syncing 100k-1M+ files completes in seconds
// without starving concurrent readers.
func (s *Store) BatchUpsertFiles(ctx context.Context, inputs []FileInput, chunkSize int, onProgress func(done, total int)) error {
	if len(inputs) == 0 {
		return nil
	}
	if chunkSize <= 0 || chunkSize > 1000 {
		chunkSize = 500
	}
	prefixTok, err := crypto.RandomToken(8)
	if err != nil {
		prefixTok = fmt.Sprintf("b%d", time.Now().UnixNano())
	}
	now := fmtTime(time.Now().UTC())
	total := len(inputs)

	const upsertSQL = `
INSERT INTO files (
	id, account_id, folder_id, drive_file_id, name, mime_type, size_bytes,
	checksum, web_view_link, origin, trashed, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)
ON CONFLICT(account_id, drive_file_id) DO UPDATE SET
	folder_id = excluded.folder_id,
	name = excluded.name,
	mime_type = excluded.mime_type,
	size_bytes = excluded.size_bytes,
	checksum = excluded.checksum,
	web_view_link = excluded.web_view_link,
	origin = CASE WHEN files.origin = 'tessera' THEN 'tessera' ELSE excluded.origin END,
	trashed = 0,
	trashed_at = NULL,
	updated_at = excluded.updated_at`

	for start := 0; start < total; start += chunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + chunkSize
		if end > total {
			end = total
		}

		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, upsertSQL)
		if err != nil {
			_ = tx.Rollback()
			return err
		}

		for i := start; i < end; i++ {
			in := inputs[i]
			id := fmt.Sprintf("%s_%x", prefixTok, i)
			createdStr := now
			if in.CreatedAt != nil && !in.CreatedAt.IsZero() {
				createdStr = fmtTime(*in.CreatedAt)
			}
			origin := in.Origin
			if origin != "existing" {
				origin = "tessera"
			}
			var folder sql.NullString
			if in.FolderID != nil && *in.FolderID != "" {
				folder = sql.NullString{String: *in.FolderID, Valid: true}
			}
			if _, err := stmt.ExecContext(
				ctx,
				id, in.AccountID, folder, in.DriveFileID, in.Name, in.MimeType, in.SizeBytes,
				in.Checksum, in.WebViewLink, origin, createdStr, now,
			); err != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return err
			}
		}
		_ = stmt.Close()
		if err := tx.Commit(); err != nil {
			return err
		}
		if onProgress != nil {
			onProgress(end, total)
		}
		runtime.Gosched()
	}
	return nil
}

// --- Activity Logs ---

func (s *Store) LogActivity(ctx context.Context, action, detail, accountEmail string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO activity_logs (action, detail, account_email, created_at) VALUES (?, ?, ?, ?)`,
		action, detail, accountEmail, fmtTime(time.Now().UTC()),
	)
	return err
}

func (s *Store) ListActivityLogs(ctx context.Context, limit int) ([]ActivityLog, error) {
	if limit <= 0 || limit > 200 {
		limit = 60
	}
	rows, err := s.readHandle().QueryContext(ctx,
		`SELECT id, action, detail, account_email, created_at FROM activity_logs ORDER BY id DESC LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []ActivityLog{}
	for rows.Next() {
		var l ActivityLog
		var created string
		if err := rows.Scan(&l.ID, &l.Action, &l.Detail, &l.AccountEmail, &created); err != nil {
			return nil, err
		}
		l.CreatedAt = parseTime(created)
		out = append(out, l)
	}
	return out, rows.Err()
}

// --- System Settings (Auto-Sync & Background Auto-Update) ---

func DefaultSystemSettings() SystemSettings {
	return SystemSettings{
		AutoSyncEnabled:     true,
		AutoSyncIntervalMin: 60, // Every 1 hour by default
		AutoUpdateEnabled:   true,
	}
}

func (s *Store) GetSystemSettings(ctx context.Context) (SystemSettings, error) {
	cfg := DefaultSystemSettings()
	var syncEn, intervalMin, updateEn int
	var lastSync, lastCheck, latestVer, cloudRev, updatedStr sql.NullString

	err := s.readHandle().QueryRowContext(ctx,
		`SELECT auto_sync_enabled, auto_sync_interval_min, auto_update_enabled,
		        last_auto_sync_at, last_update_check_at, latest_seen_version,
		        COALESCE(cloud_sync_rev, ''), updated_at
		 FROM system_settings WHERE id = 1`,
	).Scan(&syncEn, &intervalMin, &updateEn, &lastSync, &lastCheck, &latestVer, &cloudRev, &updatedStr)
	if errors.Is(err, sql.ErrNoRows) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}

	cfg.AutoSyncEnabled = syncEn != 0
	if intervalMin >= 5 {
		cfg.AutoSyncIntervalMin = intervalMin
	}
	cfg.AutoUpdateEnabled = updateEn != 0
	if lastSync.Valid && lastSync.String != "" {
		t := parseTime(lastSync.String)
		cfg.LastAutoSyncAt = &t
	}
	if lastCheck.Valid && lastCheck.String != "" {
		t := parseTime(lastCheck.String)
		cfg.LastUpdateCheckAt = &t
	}
	if latestVer.Valid {
		cfg.LatestSeenVersion = latestVer.String
	}
	if cloudRev.Valid {
		cfg.CloudSyncRev = cloudRev.String
	}
	if updatedStr.Valid && updatedStr.String != "" {
		t := parseTime(updatedStr.String)
		cfg.UpdatedAt = &t
	}
	return cfg, nil
}

func (s *Store) SaveSystemSettings(ctx context.Context, autoSyncEnabled bool, intervalMin int, autoUpdateEnabled bool) (SystemSettings, error) {
	if intervalMin < 5 {
		intervalMin = 60
	}
	if intervalMin > 10080 {
		intervalMin = 10080 // 7 days max
	}
	now := fmtTime(time.Now().UTC())
	syncInt := 0
	if autoSyncEnabled {
		syncInt = 1
	}
	updInt := 0
	if autoUpdateEnabled {
		updInt = 1
	}

	_, err := s.db.ExecContext(ctx,
		`INSERT INTO system_settings (
			id, auto_sync_enabled, auto_sync_interval_min, auto_update_enabled, updated_at
		) VALUES (1, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			auto_sync_enabled = excluded.auto_sync_enabled,
			auto_sync_interval_min = excluded.auto_sync_interval_min,
			auto_update_enabled = excluded.auto_update_enabled,
			updated_at = excluded.updated_at`,
		syncInt, intervalMin, updInt, now,
	)
	if err != nil {
		return SystemSettings{}, err
	}
	return s.GetSystemSettings(ctx)
}

func (s *Store) RecordAutoSyncRun(ctx context.Context, ranAt time.Time) error {
	ts := fmtTime(ranAt)
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO system_settings (
			id, auto_sync_enabled, auto_sync_interval_min, auto_update_enabled, last_auto_sync_at, updated_at
		) VALUES (1, 1, 60, 1, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			last_auto_sync_at = excluded.last_auto_sync_at`,
		ts, ts,
	)
	return err
}

func (s *Store) RecordUpdateCheck(ctx context.Context, checkedAt time.Time, latestVersion string) error {
	ts := fmtTime(checkedAt)
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO system_settings (
			id, auto_sync_enabled, auto_sync_interval_min, auto_update_enabled, last_update_check_at, latest_seen_version, updated_at
		) VALUES (1, 1, 60, 1, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			last_update_check_at = excluded.last_update_check_at,
			latest_seen_version = CASE WHEN excluded.latest_seen_version != '' THEN excluded.latest_seen_version ELSE system_settings.latest_seen_version END`,
		ts, latestVersion, ts,
	)
	return err
}
