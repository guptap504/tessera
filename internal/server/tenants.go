package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"tessera/internal/crypto"
	"tessera/internal/router"
	"tessera/internal/search"
	"tessera/internal/store"
)

var (
	errSetupLocked    = errors.New("initial vault setup is already locked")
	errSignupDisabled = errors.New("new user registration is disabled")
	errServerClosed   = errors.New("server is shutting down")
)

// dummyPasswordHash is verified when a login targets a non-existent username so
// Argon2id timing remains indistinguishable from an existing user's failed login.
var (
	dummyHashOnce     sync.Once
	dummyPasswordHash string
)

func getDummyPasswordHash() string {
	dummyHashOnce.Do(func() {
		h, err := crypto.HashPassword("tessera-constant-time-dummy-password")
		if err != nil {
			dummyPasswordHash = "$argon2id$v=19$m=65536,t=3,p=4$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
			return
		}
		dummyPasswordHash = h
	})
	return dummyPasswordHash
}

type tenantRecord struct {
	UserID          string    `json:"userId"`
	Username        string    `json:"username"`
	GoogleAccountID string    `json:"googleAccountId,omitempty"`
	IsAdmin         bool      `json:"isAdmin"`
	KeyMode         string    `json:"keyMode"` // "derived" | "root"
	DBPath          string    `json:"dbPath,omitempty"`
	CreatedAt       time.Time `json:"createdAt"`
}

type tenantManifest struct {
	Version int            `json:"version"`
	Users   []tenantRecord `json:"users"`
}

// userWorkspace encapsulates a single user's isolated SQLite database, derived AES-256-GCM
// encryption vault, in-memory fzf file tree index, smart upload router, and sync loops.
type userWorkspace struct {
	srv            *Server
	userID         string
	username       string
	isAdmin        bool
	dbPath         string
	ownsStore      bool
	store          *store.Store
	vault          *crypto.Vault
	selector       *router.Selector
	index          *search.Index
	tokenMu          sync.Mutex
	syncMu           sync.Mutex
	syncStates       map[string]*accountSyncState
	cloudMu          sync.Mutex
	cachedCloudVault *crypto.Vault
	cachedVaultFID   string
	cloudPushMu      sync.Mutex
	cloudPushTimer   *time.Timer
	cloudClosing     bool
	autoSyncWakeCh   chan struct{}
	schedMu        sync.Mutex
	nextAutoSyncAt *time.Time
	wsCtx          context.Context
	wsCancel       context.CancelFunc
	wsWg           sync.WaitGroup
	closeOnce      sync.Once
}

func newUserWorkspace(
	srv *Server,
	rec tenantRecord,
	dbPath string,
	st *store.Store,
	ownsStore bool,
	userVault *crypto.Vault,
) *userWorkspace {
	idx := search.NewIndex()
	_ = idx.Rebuild(context.Background(), st)

	wsCtx, wsCancel := context.WithCancel(srv.bgCtx)
	ws := &userWorkspace{
		srv:            srv,
		userID:         rec.UserID,
		username:       rec.Username,
		isAdmin:        rec.IsAdmin,
		dbPath:         dbPath,
		ownsStore:      ownsStore,
		store:          st,
		vault:          userVault,
		selector:       router.NewSelector(st),
		index:          idx,
		syncStates:     make(map[string]*accountSyncState),
		autoSyncWakeCh: make(chan struct{}, 1),
		wsCtx:          wsCtx,
		wsCancel:       wsCancel,
	}
	if !srv.cfg.DisableBackgroundLoops {
		ws.wsWg.Add(1)
		go ws.runAutoSyncLoop(wsCtx)
	}
	return ws
}

func (ws *userWorkspace) Close() {
	ws.closeOnce.Do(func() {
		ws.cloudPushMu.Lock()
		ws.cloudClosing = true
		if ws.cloudPushTimer != nil {
			ws.cloudPushTimer.Stop()
			ws.cloudPushTimer = nil
		}
		ws.cloudPushMu.Unlock()

		if ws.wsCancel != nil {
			ws.wsCancel()
		}
		// Cancel any in-flight Google Drive syncs for this user
		ws.syncMu.Lock()
		cancels := make([]context.CancelFunc, 0, len(ws.syncStates))
		dones := make([]chan struct{}, 0, len(ws.syncStates))
		for _, st := range ws.syncStates {
			if st != nil {
				cancels = append(cancels, st.cancel)
				dones = append(dones, st.done)
			}
		}
		ws.syncMu.Unlock()

		for _, c := range cancels {
			if c != nil {
				c()
			}
		}
		for _, d := range dones {
			select {
			case <-d:
			case <-time.After(2 * time.Second):
			}
		}

		ws.wsWg.Wait()
		if ws.ownsStore && ws.store != nil {
			_ = ws.store.Close()
		}
	})
}

func (ws *userWorkspace) hasActiveSyncs() bool {
	ws.syncMu.Lock()
	busy := len(ws.syncStates) > 0
	ws.syncMu.Unlock()
	return busy
}

type tenantManager struct {
	srv              *Server
	dataDir          string
	usersDir         string
	manifestPath     string
	rootVault        *crypto.Vault
	regMu            sync.Mutex
	mu               sync.RWMutex
	records          map[string]tenantRecord
	byUsername       map[string]string
	byGoogleID       map[string]string
	workspaces       map[string]*userWorkspace
	loadLocks        map[string]*sync.Mutex
	pendingSeedStore *store.Store
	closed           bool
}

func newTenantManager(srv *Server, dataDir string, seedStore *store.Store, rootVault *crypto.Vault) (*tenantManager, error) {
	if strings.TrimSpace(dataDir) == "" {
		if seedStore != nil && strings.TrimSpace(seedStore.Path()) != "" {
			dataDir = filepath.Dir(seedStore.Path())
		} else {
			dataDir = "./data"
		}
	}
	absDataDir, err := filepath.Abs(dataDir)
	if err == nil {
		dataDir = absDataDir
	}
	usersDir := filepath.Join(dataDir, "users")
	if err := os.MkdirAll(usersDir, 0o700); err != nil {
		return nil, fmt.Errorf("create users directory: %w", err)
	}

	tm := &tenantManager{
		srv:          srv,
		dataDir:      dataDir,
		usersDir:     usersDir,
		manifestPath: filepath.Join(usersDir, "manifest.json"),
		rootVault:    rootVault,
		records:      make(map[string]tenantRecord),
		byUsername:   make(map[string]string),
		byGoogleID:   make(map[string]string),
		workspaces:   make(map[string]*userWorkspace),
		loadLocks:    make(map[string]*sync.Mutex),
	}

	manifestDirty := false

	// 1. Load persisted tenant manifest if present
	if raw, err := os.ReadFile(tm.manifestPath); err == nil {
		var mf tenantManifest
		if json.Unmarshal(raw, &mf) == nil {
			for _, rec := range mf.Users {
				if !isValidUserID(rec.UserID) || strings.TrimSpace(rec.Username) == "" {
					continue
				}
				dbPath := tm.resolveRecordDBPath(rec)
				if _, statErr := os.Stat(dbPath); statErr != nil {
					continue
				}
				norm := normalizeUsername(rec.Username)
				if _, dup := tm.byUsername[norm]; dup {
					continue
				}
				if rec.KeyMode == "" {
					rec.KeyMode = "derived"
				}
				rec.GoogleAccountID = strings.TrimSpace(rec.GoogleAccountID)
				if rec.GoogleAccountID != "" {
					if _, gDup := tm.byGoogleID[rec.GoogleAccountID]; gDup {
						rec.GoogleAccountID = ""
					} else {
						tm.byGoogleID[rec.GoogleAccountID] = rec.UserID
					}
				}
				tm.records[rec.UserID] = rec
				tm.byUsername[norm] = rec.UserID
			}
		}
	}

	// 2. Self-heal any per-user SQLite directories in <dataDir>/users/<userID>/vault.db missing from manifest
	if entries, err := os.ReadDir(usersDir); err == nil {
		for _, ent := range entries {
			if !ent.IsDir() || !isValidUserID(ent.Name()) {
				continue
			}
			uid := ent.Name()
			if _, tracked := tm.records[uid]; tracked {
				continue
			}
			dbPath := filepath.Join(usersDir, uid, "vault.db")
			if _, statErr := os.Stat(dbPath); statErr != nil {
				continue
			}
			st, oErr := store.Open(dbPath)
			if oErr != nil {
				continue
			}
			owner, gErr := st.GetOwner(context.Background())
			_ = st.Close()
			if gErr != nil || owner == nil || strings.TrimSpace(owner.Username) == "" {
				continue
			}
			norm := normalizeUsername(owner.Username)
			if _, dup := tm.byUsername[norm]; dup {
				continue
			}
			gid := strings.TrimSpace(owner.GoogleAccountID)
			if gid != "" {
				if _, gDup := tm.byGoogleID[gid]; gDup {
					gid = ""
				}
			}
			rec := tenantRecord{
				UserID:          uid,
				Username:        owner.Username,
				GoogleAccountID: gid,
				IsAdmin:         owner.IsAdmin,
				KeyMode:         "derived",
				CreatedAt:       owner.CreatedAt,
			}
			tm.records[uid] = rec
			tm.byUsername[norm] = uid
			if gid != "" {
				tm.byGoogleID[gid] = uid
			}
			manifestDirty = true
		}
	}

	// 3. Handle injected seedStore (tests) or migrate legacy single-user <dataDir>/tessera.db seamlessly
	if seedStore != nil {
		owner, oErr := seedStore.GetOwner(context.Background())
		if oErr == nil && owner != nil && strings.TrimSpace(owner.Username) != "" {
			norm := normalizeUsername(owner.Username)
			uid, exists := tm.byUsername[norm]
			if !exists {
				uid = "u_legacy_owner"
				gid := strings.TrimSpace(owner.GoogleAccountID)
				rec := tenantRecord{
					UserID:          uid,
					Username:        owner.Username,
					GoogleAccountID: gid,
					IsAdmin:         true,
					KeyMode:         "root",
					DBPath:          seedStore.Path(),
					CreatedAt:       owner.CreatedAt,
				}
				tm.records[uid] = rec
				tm.byUsername[norm] = uid
				if gid != "" {
					tm.byGoogleID[gid] = uid
				}
				manifestDirty = true
			}
			rec := tm.records[uid]
			v, vErr := tm.vaultForRecord(rec)
			if vErr == nil {
				tm.workspaces[uid] = newUserWorkspace(srv, rec, seedStore.Path(), seedStore, false, v)
			}
		} else {
			tm.pendingSeedStore = seedStore
		}
	} else {
		legacyPath := filepath.Join(dataDir, "tessera.db")
		if _, statErr := os.Stat(legacyPath); statErr == nil && !tm.isDBPathTracked(legacyPath) {
			if legacySt, oErr := store.Open(legacyPath); oErr == nil {
				if owner, gErr := legacySt.GetOwner(context.Background()); gErr == nil && owner != nil && strings.TrimSpace(owner.Username) != "" {
					norm := normalizeUsername(owner.Username)
					if _, dup := tm.byUsername[norm]; !dup {
						uid := "u_legacy_owner"
						if _, idTaken := tm.records[uid]; idTaken {
							uid, _ = generateUserID()
						}
						gid := strings.TrimSpace(owner.GoogleAccountID)
						rec := tenantRecord{
							UserID:          uid,
							Username:        owner.Username,
							GoogleAccountID: gid,
							IsAdmin:         len(tm.records) == 0,
							KeyMode:         "root",
							DBPath:          legacyPath,
							CreatedAt:       owner.CreatedAt,
						}
						tm.records[uid] = rec
						tm.byUsername[norm] = uid
						if gid != "" {
							tm.byGoogleID[gid] = uid
						}
						manifestDirty = true
						tm.workspaces[uid] = newUserWorkspace(srv, rec, legacyPath, legacySt, true, rootVault)
					} else {
						_ = legacySt.Close()
					}
				} else {
					_ = legacySt.Close()
				}
			}
		}
	}

	// Ensure at least one admin exists when users are present
	if len(tm.records) > 0 && !tm.hasAnyAdminLocked() {
		earliestID := tm.earliestUserIDLocked()
		if earliestID != "" {
			rec := tm.records[earliestID]
			rec.IsAdmin = true
			tm.records[earliestID] = rec
			if ws, ok := tm.workspaces[earliestID]; ok {
				ws.isAdmin = true
			}
			manifestDirty = true
		}
	}

	if manifestDirty {
		_ = tm.saveManifestLocked()
	}

	return tm, nil
}

// StartExistingBackgroundLoops boots workspaces for existing users so scheduled auto-sync
// continues running across server restarts without waiting for manual browser login.
func (tm *tenantManager) StartExistingBackgroundLoops() {
	if tm.srv.cfg.DisableBackgroundLoops {
		return
	}
	tm.mu.RLock()
	ids := make([]string, 0, len(tm.records))
	for uid := range tm.records {
		ids = append(ids, uid)
	}
	tm.mu.RUnlock()

	for _, uid := range ids {
		_, _ = tm.GetWorkspace(uid)
	}
}

func (tm *tenantManager) Close() {
	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		return
	}
	tm.closed = true
	openList := make([]*userWorkspace, 0, len(tm.workspaces))
	for _, ws := range tm.workspaces {
		openList = append(openList, ws)
	}
	tm.workspaces = make(map[string]*userWorkspace)
	tm.mu.Unlock()

	for _, ws := range openList {
		ws.Close()
	}
}

func (tm *tenantManager) HasAnyUser() bool {
	tm.mu.RLock()
	n := len(tm.records)
	tm.mu.RUnlock()
	return n > 0
}

func (tm *tenantManager) UserCount() int {
	tm.mu.RLock()
	n := len(tm.records)
	tm.mu.RUnlock()
	return n
}

func (tm *tenantManager) AnyActiveSyncs() bool {
	tm.mu.RLock()
	openList := make([]*userWorkspace, 0, len(tm.workspaces))
	for _, ws := range tm.workspaces {
		openList = append(openList, ws)
	}
	tm.mu.RUnlock()

	for _, ws := range openList {
		if ws.hasActiveSyncs() {
			return true
		}
	}
	return false
}

// AdminStore returns the primary admin user's SQLite store (or pendingSeedStore before initial setup)
// for recording server-level GitHub release check metadata.
func (tm *tenantManager) AdminStore() *store.Store {
	tm.mu.RLock()
	var adminID string
	for uid, rec := range tm.records {
		if rec.IsAdmin {
			adminID = uid
			break
		}
	}
	if adminID != "" {
		if ws, ok := tm.workspaces[adminID]; ok {
			tm.mu.RUnlock()
			return ws.store
		}
	}
	seed := tm.pendingSeedStore
	tm.mu.RUnlock()

	if adminID != "" {
		if ws, err := tm.GetWorkspace(adminID); err == nil {
			return ws.store
		}
	}
	return seed
}

func (tm *tenantManager) LookupWorkspaceByUsername(username string) (*userWorkspace, error) {
	norm := normalizeUsername(username)
	if norm == "" {
		return nil, store.ErrNotFound
	}
	tm.mu.RLock()
	uid, ok := tm.byUsername[norm]
	tm.mu.RUnlock()
	if !ok {
		return nil, store.ErrNotFound
	}
	return tm.GetWorkspace(uid)
}

// FindExistingGoogleWorkspace resolves an existing per-user workspace owned by googleAccountID
// (also seamlessly binding a migrated single-owner legacy vault if that Google Drive was already linked in it).
func (tm *tenantManager) FindExistingGoogleWorkspace(ctx context.Context, googleAccountID string) (*userWorkspace, error) {
	gid := strings.TrimSpace(googleAccountID)
	if gid == "" {
		return nil, store.ErrNotFound
	}

	tm.mu.RLock()
	uid, ok := tm.byGoogleID[gid]
	_, hasLegacy := tm.records["u_legacy_owner"]
	legacyUnbound := hasLegacy && tm.records["u_legacy_owner"].GoogleAccountID == ""
	tm.mu.RUnlock()

	if ok {
		return tm.GetWorkspace(uid)
	}

	if legacyUnbound {
		if legacyWS, err := tm.GetWorkspace("u_legacy_owner"); err == nil {
			if _, dErr := legacyWS.store.GetDriveAccountByGoogleID(ctx, gid); dErr == nil {
				tm.regMu.Lock()
				tm.mu.Lock()
				if _, alreadyBound := tm.byGoogleID[gid]; !alreadyBound {
					rec := tm.records["u_legacy_owner"]
					if rec.GoogleAccountID == "" {
						rec.GoogleAccountID = gid
						tm.records["u_legacy_owner"] = rec
						tm.byGoogleID[gid] = "u_legacy_owner"
						_ = legacyWS.store.SetOwnerGoogleAccountID(ctx, gid)
						_ = tm.saveManifestLocked()
					}
				}
				tm.mu.Unlock()
				tm.regMu.Unlock()
				return legacyWS, nil
			}
		}
	}

	return nil, store.ErrNotFound
}

// FindOrCreateGoogleWorkspace returns the isolated SQLite workspace owned by googleAccountID,
// provisioning a brand-new per-user SQLite DB and derived AES-256-GCM sub-vault on first sign-in.
func (tm *tenantManager) FindOrCreateGoogleWorkspace(
	ctx context.Context,
	googleAccountID, email, displayName string,
	allowNewSignup bool,
) (*userWorkspace, bool, error) {
	gid := strings.TrimSpace(googleAccountID)
	if gid == "" {
		return nil, false, errors.New("missing Google account ID")
	}

	if existing, err := tm.FindExistingGoogleWorkspace(ctx, gid); err == nil && existing != nil {
		return existing, false, nil
	}

	tm.regMu.Lock()
	defer tm.regMu.Unlock()

	// Re-check under regMu in case two tabs signed in simultaneously
	tm.mu.RLock()
	if tm.closed {
		tm.mu.RUnlock()
		return nil, false, errServerClosed
	}
	if uid, ok := tm.byGoogleID[gid]; ok {
		tm.mu.RUnlock()
		ws, err := tm.GetWorkspace(uid)
		return ws, false, err
	}
	if !allowNewSignup && len(tm.records) > 0 {
		tm.mu.RUnlock()
		return nil, false, errSignupDisabled
	}
	tm.mu.RUnlock()

	userID, err := generateUserID()
	if err != nil {
		return nil, false, err
	}
	userVault, err := tm.rootVault.DeriveUserVault(userID)
	if err != nil {
		return nil, false, err
	}

	baseUsername := strings.TrimSpace(email)
	if baseUsername == "" {
		baseUsername = strings.TrimSpace(displayName)
	}
	if baseUsername == "" {
		baseUsername = "google_" + gid
	}
	if len(baseUsername) > 64 {
		baseUsername = baseUsername[:64]
	}

	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		return nil, false, errServerClosed
	}
	if !allowNewSignup && len(tm.records) > 0 {
		tm.mu.Unlock()
		return nil, false, errSignupDisabled
	}
	for {
		if _, taken := tm.records[userID]; !taken {
			break
		}
		userID, err = generateUserID()
		if err != nil {
			tm.mu.Unlock()
			return nil, false, err
		}
		userVault, err = tm.rootVault.DeriveUserVault(userID)
		if err != nil {
			tm.mu.Unlock()
			return nil, false, err
		}
	}

	chosenUsername := baseUsername
	for suffix := 2; ; suffix++ {
		if _, taken := tm.byUsername[normalizeUsername(chosenUsername)]; !taken {
			break
		}
		tag := fmt.Sprintf("_%d", suffix)
		prefix := baseUsername
		if len(prefix)+len(tag) > 64 {
			prefix = prefix[:64-len(tag)]
		}
		chosenUsername = prefix + tag
	}

	isFirstUser := len(tm.records) == 0
	var adoptedSeed *store.Store
	if isFirstUser && tm.pendingSeedStore != nil {
		adoptedSeed = tm.pendingSeedStore
		tm.pendingSeedStore = nil
	}
	tm.mu.Unlock()

	var (
		st        *store.Store
		ownsStore bool
		dbPath    string
		customDB  string
		userDir   string
	)

	if adoptedSeed != nil {
		st = adoptedSeed
		ownsStore = false
		dbPath = adoptedSeed.Path()
		customDB = dbPath
	} else {
		userDir = filepath.Join(tm.usersDir, userID)
		dbPath = filepath.Join(userDir, "vault.db")
		if !isSubpath(tm.usersDir, dbPath) {
			return nil, false, errors.New("invalid generated user path")
		}
		st, err = store.Open(dbPath)
		if err != nil {
			return nil, false, err
		}
		ownsStore = true
	}

	owner, err := st.CreateGoogleOwner(ctx, chosenUsername, gid, isFirstUser)
	if err != nil {
		if ownsStore {
			_ = st.Close()
			if userDir != "" {
				_ = os.RemoveAll(userDir)
			}
		}
		return nil, false, err
	}

	rec := tenantRecord{
		UserID:          userID,
		Username:        owner.Username,
		GoogleAccountID: gid,
		IsAdmin:         isFirstUser,
		KeyMode:         "derived",
		DBPath:          customDB,
		CreatedAt:       owner.CreatedAt,
	}

	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		if ownsStore {
			_ = st.Close()
		}
		return nil, false, errServerClosed
	}
	ws := newUserWorkspace(tm.srv, rec, dbPath, st, ownsStore, userVault)
	tm.records[userID] = rec
	tm.byUsername[normalizeUsername(owner.Username)] = userID
	tm.byGoogleID[gid] = userID
	tm.workspaces[userID] = ws
	_ = tm.saveManifestLocked()
	tm.mu.Unlock()

	return ws, true, nil
}

// GetWorkspace opens or returns the isolated per-user workspace for userID.
// Per-user load locking ensures opening User A's SQLite file never blocks User B.
func (tm *tenantManager) GetWorkspace(userID string) (*userWorkspace, error) {
	if !isValidUserID(userID) {
		return nil, store.ErrNotFound
	}

	tm.mu.RLock()
	if tm.closed {
		tm.mu.RUnlock()
		return nil, errServerClosed
	}
	if ws, ok := tm.workspaces[userID]; ok {
		tm.mu.RUnlock()
		return ws, nil
	}
	_, exists := tm.records[userID]
	tm.mu.RUnlock()
	if !exists {
		return nil, store.ErrNotFound
	}

	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		return nil, errServerClosed
	}
	if ws, ok := tm.workspaces[userID]; ok {
		tm.mu.Unlock()
		return ws, nil
	}
	rec, exists := tm.records[userID]
	if !exists {
		tm.mu.Unlock()
		return nil, store.ErrNotFound
	}
	userLoadMu, ok := tm.loadLocks[userID]
	if !ok {
		userLoadMu = &sync.Mutex{}
		tm.loadLocks[userID] = userLoadMu
	}
	tm.mu.Unlock()

	userLoadMu.Lock()
	defer userLoadMu.Unlock()

	tm.mu.RLock()
	if tm.closed {
		tm.mu.RUnlock()
		return nil, errServerClosed
	}
	if ws, ok := tm.workspaces[userID]; ok {
		tm.mu.RUnlock()
		return ws, nil
	}
	rec, exists = tm.records[userID]
	tm.mu.RUnlock()
	if !exists {
		return nil, store.ErrNotFound
	}

	dbPath := tm.resolveRecordDBPath(rec)
	if rec.DBPath == "" && !isSubpath(tm.usersDir, dbPath) {
		return nil, errors.New("refusing user database path outside users directory")
	}

	userVault, err := tm.vaultForRecord(rec)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(dbPath)
	if err != nil {
		return nil, err
	}

	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		_ = st.Close()
		return nil, errServerClosed
	}
	if existing, ok := tm.workspaces[userID]; ok {
		tm.mu.Unlock()
		_ = st.Close()
		return existing, nil
	}
	ws := newUserWorkspace(tm.srv, rec, dbPath, st, true, userVault)
	tm.workspaces[userID] = ws
	delete(tm.loadLocks, userID)
	tm.mu.Unlock()

	return ws, nil
}

// RegisterUser provisions a dedicated per-user SQLite database (<dataDir>/users/<userID>/vault.db)
// and a cryptographically derived AES-256-GCM sub-vault for a new user.
func (tm *tenantManager) RegisterUser(ctx context.Context, username, password string, setupOnly bool) (*userWorkspace, *store.Owner, error) {
	tm.regMu.Lock()
	defer tm.regMu.Unlock()

	trimmedUser := strings.TrimSpace(username)
	norm := normalizeUsername(trimmedUser)

	tm.mu.RLock()
	if tm.closed {
		tm.mu.RUnlock()
		return nil, nil, errServerClosed
	}
	if setupOnly && len(tm.records) > 0 {
		tm.mu.RUnlock()
		return nil, nil, errSetupLocked
	}
	if _, exists := tm.byUsername[norm]; exists {
		tm.mu.RUnlock()
		return nil, nil, store.ErrAlreadyExists
	}
	tm.mu.RUnlock()

	// Hash password outside tm.mu so concurrent logins/requests are never blocked by Argon2id
	pwHash, err := crypto.HashPassword(password)
	if err != nil {
		return nil, nil, fmt.Errorf("hash password: %w", err)
	}

	userID, err := generateUserID()
	if err != nil {
		return nil, nil, err
	}
	userVault, err := tm.rootVault.DeriveUserVault(userID)
	if err != nil {
		return nil, nil, err
	}

	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		return nil, nil, errServerClosed
	}
	if setupOnly && len(tm.records) > 0 {
		tm.mu.Unlock()
		return nil, nil, errSetupLocked
	}
	if _, exists := tm.byUsername[norm]; exists {
		tm.mu.Unlock()
		return nil, nil, store.ErrAlreadyExists
	}
	for {
		if _, taken := tm.records[userID]; !taken {
			break
		}
		userID, err = generateUserID()
		if err != nil {
			tm.mu.Unlock()
			return nil, nil, err
		}
		userVault, err = tm.rootVault.DeriveUserVault(userID)
		if err != nil {
			tm.mu.Unlock()
			return nil, nil, err
		}
	}
	isFirstUser := len(tm.records) == 0
	var adoptedSeed *store.Store
	if isFirstUser && tm.pendingSeedStore != nil {
		adoptedSeed = tm.pendingSeedStore
		tm.pendingSeedStore = nil
	}
	tm.mu.Unlock()

	var (
		st        *store.Store
		ownsStore bool
		dbPath    string
		customDB  string
		userDir   string
	)

	if adoptedSeed != nil {
		st = adoptedSeed
		ownsStore = false
		dbPath = adoptedSeed.Path()
		customDB = dbPath
	} else {
		userDir = filepath.Join(tm.usersDir, userID)
		dbPath = filepath.Join(userDir, "vault.db")
		if !isSubpath(tm.usersDir, dbPath) {
			return nil, nil, errors.New("invalid generated user path")
		}
		st, err = store.Open(dbPath)
		if err != nil {
			return nil, nil, err
		}
		ownsStore = true
	}

	owner, err := st.CreateOwnerWithRole(ctx, trimmedUser, pwHash, isFirstUser)
	if err != nil {
		if ownsStore {
			_ = st.Close()
			if userDir != "" {
				_ = os.RemoveAll(userDir)
			}
		}
		return nil, nil, err
	}

	rec := tenantRecord{
		UserID:    userID,
		Username:  owner.Username,
		IsAdmin:   isFirstUser,
		KeyMode:   "derived",
		DBPath:    customDB,
		CreatedAt: owner.CreatedAt,
	}

	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		if ownsStore {
			_ = st.Close()
		}
		return nil, nil, errServerClosed
	}
	ws := newUserWorkspace(tm.srv, rec, dbPath, st, ownsStore, userVault)
	tm.records[userID] = rec
	tm.byUsername[norm] = userID
	tm.workspaces[userID] = ws
	_ = tm.saveManifestLocked()
	tm.mu.Unlock()

	return ws, owner, nil
}

func (tm *tenantManager) vaultForRecord(rec tenantRecord) (*crypto.Vault, error) {
	if rec.KeyMode == "root" {
		return tm.rootVault, nil
	}
	return tm.rootVault.DeriveUserVault(rec.UserID)
}

func (tm *tenantManager) resolveRecordDBPath(rec tenantRecord) string {
	if strings.TrimSpace(rec.DBPath) != "" {
		return rec.DBPath
	}
	return filepath.Join(tm.usersDir, rec.UserID, "vault.db")
}

func (tm *tenantManager) isDBPathTracked(target string) bool {
	cleanTarget := filepath.Clean(target)
	for _, rec := range tm.records {
		if filepath.Clean(tm.resolveRecordDBPath(rec)) == cleanTarget {
			return true
		}
	}
	return false
}

func (tm *tenantManager) hasAnyAdminLocked() bool {
	for _, rec := range tm.records {
		if rec.IsAdmin {
			return true
		}
	}
	return false
}

func (tm *tenantManager) earliestUserIDLocked() string {
	var bestID string
	var bestTime time.Time
	for uid, rec := range tm.records {
		if bestID == "" || rec.CreatedAt.Before(bestTime) || (rec.CreatedAt.Equal(bestTime) && uid < bestID) {
			bestID = uid
			bestTime = rec.CreatedAt
		}
	}
	return bestID
}

func (tm *tenantManager) saveManifestLocked() error {
	list := make([]tenantRecord, 0, len(tm.records))
	for _, rec := range tm.records {
		list = append(list, rec)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].CreatedAt.Equal(list[j].CreatedAt) {
			return list[i].UserID < list[j].UserID
		}
		return list[i].CreatedAt.Before(list[j].CreatedAt)
	})

	payload, err := json.MarshalIndent(tenantManifest{
		Version: 1,
		Users:   list,
	}, "", "  ")
	if err != nil {
		return err
	}
	tmpPath := tm.manifestPath + ".tmp"
	if err := os.WriteFile(tmpPath, append(payload, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmpPath, tm.manifestPath)
}

func generateUserID() (string, error) {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate user ID: %w", err)
	}
	return "u_" + hex.EncodeToString(buf), nil
}

func isValidUserID(id string) bool {
	if len(id) < 4 || len(id) > 48 || !strings.HasPrefix(id, "u_") {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

func normalizeUsername(username string) string {
	return strings.ToLower(strings.TrimSpace(username))
}

func isSubpath(parentDir, childPath string) bool {
	rel, err := filepath.Rel(filepath.Clean(parentDir), filepath.Clean(childPath))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && filepath.IsLocal(rel)
}
