package search

import (
	"cmp"
	"context"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tessera/internal/store"
)

const (
	kindOther uint8 = iota
	kindImage
	kindVideo
	kindAudio
	kindPDF
	kindDoc
	kindArchive
)

func classifyMime(mime string) uint8 {
	m := strings.ToLower(mime)
	switch {
	case strings.HasPrefix(m, "image/"):
		return kindImage
	case strings.HasPrefix(m, "video/"):
		return kindVideo
	case strings.HasPrefix(m, "audio/"):
		return kindAudio
	case m == "application/pdf":
		return kindPDF
	case strings.HasPrefix(m, "text/") ||
		strings.HasPrefix(m, "application/vnd.google-apps.") ||
		strings.Contains(m, "word") ||
		strings.Contains(m, "sheet") ||
		strings.Contains(m, "presentation"):
		return kindDoc
	case strings.Contains(m, "zip") ||
		strings.Contains(m, "tar") ||
		strings.Contains(m, "gzip") ||
		strings.Contains(m, "7z") ||
		strings.Contains(m, "rar"):
		return kindArchive
	default:
		return kindOther
	}
}

func parseKindFilter(kind string) uint8 {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "image":
		return kindImage
	case "video":
		return kindVideo
	case "audio":
		return kindAudio
	case "pdf":
		return kindPDF
	case "doc":
		return kindDoc
	case "archive":
		return kindArchive
	default:
		return 0
	}
}

// fileEntry is an exact 48-byte, pointer-free struct so Go's GC never scans the 1M-entry array.
type fileEntry struct {
	charMask    uint64
	rowID       int64
	sizeBytes   int64
	createdUnix int64
	nameOff     uint32
	folderIdx   uint32
	nameLen     uint16
	accountIdx  uint16
	trashed     uint8
	kind        uint8
	_pad        uint16
}

type accountNode struct {
	id           string
	email        string
	alias        string
	color        string
	searchBytes  []byte
	charMask     uint64
	activeFiles  int
	activeBytes  int64
	trashedFiles int
}

type folderNode struct {
	raw            store.Folder
	parentIdx      uint32
	childIdxs      []uint32
	fullPath       string
	fullPathBytes  []byte
	nameBytes      []byte
	charMask       uint64
	driveByAcc     map[uint16]string
	mappedAccMask  []bool
	directFiles    int
	totalFiles     int
	totalBytes     int64
	perAccDirect   []int
	perAccFiles    []int
	perAccBytes    []int64
	presentAccIdxs []uint16
}

// Snapshot is an immutable, lock-free read view of all accounts, folders, and files.
type Snapshot struct {
	accounts          []accountNode
	accIdxByID        map[string]uint16
	folders           []folderNode // index 0 is Unified Root ("")
	folderIdxByID     map[string]uint32
	files             []fileEntry
	nameArena         []byte
	folderFileOffsets []uint32 // CSR offsets into folderFileIndices for active files per folderIdx
	folderFileIndices []uint32
	trashedIndices    []uint32
	totalActiveFiles  int
	totalTrashedFiles int
}

func (s *Snapshot) fileNameBytes(fe fileEntry) []byte {
	return s.nameArena[fe.nameOff : fe.nameOff+uint32(fe.nameLen)]
}

func (s *Snapshot) fileNameString(fe fileEntry) string {
	return string(s.fileNameBytes(fe))
}

// Index manages atomic copy-on-write Snapshots for O(1) tree rollups and multi-core fzf search.
type Index struct {
	writeMu   sync.Mutex
	dirtyMeta atomic.Bool
	snap      atomic.Pointer[Snapshot]
}

func NewIndex() *Index {
	idx := &Index{}
	empty := &Snapshot{
		accIdxByID:        map[string]uint16{},
		folders:           []folderNode{{}},
		folderIdxByID:     map[string]uint32{"": 0},
		folderFileOffsets: []uint32{0, 0},
	}
	idx.snap.Store(empty)
	return idx
}

func (idx *Index) Snapshot() *Snapshot {
	return idx.snap.Load()
}

// AccountStats returns O(1) pre-aggregated active file count and total bytes for an account.
func (idx *Index) AccountStats(accountID string) (managedFiles int, managedBytes int64, trashedFiles int) {
	s := idx.Snapshot()
	ai, ok := s.accIdxByID[accountID]
	if !ok || int(ai) >= len(s.accounts) {
		return 0, 0, 0
	}
	a := &s.accounts[ai]
	return a.activeFiles, a.activeBytes, a.trashedFiles
}

// Totals returns overall active, trashed, and folder counts in O(1).
func (idx *Index) Totals() (activeFiles int, trashedFiles int, folderCount int) {
	s := idx.Snapshot()
	fc := len(s.folders) - 1
	if fc < 0 {
		fc = 0
	}
	return s.totalActiveFiles, s.totalTrashedFiles, fc
}

// Rebuild performs a full streaming load of accounts, folders, mappings, and files from SQLite.
func (idx *Index) Rebuild(ctx context.Context, st *store.Store) error {
	idx.writeMu.Lock()
	defer idx.writeMu.Unlock()

	accounts, rawFolders, mappings, err := loadMetadata(ctx, st)
	if err != nil {
		return err
	}

	prev := idx.snap.Load()
	estFiles := 1024
	estArena := 32 * 1024
	if prev != nil && len(prev.files) > estFiles {
		estFiles = len(prev.files) + 256
		estArena = len(prev.nameArena) + 8192
	}

	accNodes, accMap := buildAccountNodes(accounts)
	folderNodes, folderMap := buildFolderTopology(rawFolders, mappings, accNodes, accMap)

	files := make([]fileEntry, 0, estFiles)
	arena := make([]byte, 0, estArena)

	err = st.StreamIndexFiles(ctx, func(r store.IndexFileRow) error {
		ai, ok := accMap[r.AccountID]
		if !ok {
			return nil
		}
		fi := folderMap[r.FolderID] // defaults to 0 (root) if missing/empty

		nameOff := uint32(len(arena))
		nameStr := r.Name
		if len(nameStr) > 65535 {
			nameStr = nameStr[:65535]
		}
		arena = append(arena, nameStr...)
		nameLen := uint16(len(nameStr))

		mask := CharMask(nameStr) | accNodes[ai].charMask | folderNodes[fi].charMask
		var tr uint8
		if r.Trashed {
			tr = 1
		}

		files = append(files, fileEntry{
			charMask:    mask,
			rowID:       r.RowID,
			sizeBytes:   r.SizeBytes,
			createdUnix: r.CreatedUnix,
			nameOff:     nameOff,
			folderIdx:   fi,
			nameLen:     nameLen,
			accountIdx:  ai,
			trashed:     tr,
			kind:        classifyMime(r.MimeType),
		})
		return nil
	})
	if err != nil {
		return err
	}

	snap := finalizeSnapshot(accNodes, accMap, folderNodes, folderMap, files, arena)
	idx.snap.Store(snap)
	if idx.dirtyMeta.Swap(false) {
		_ = idx.refreshMetadataLocked(ctx, st)
	}
	return nil
}

// RefreshMetadata reloads only accounts and folders/mappings while reusing the in-memory file array (takes ~2ms even at 1M files).
func (idx *Index) RefreshMetadata(ctx context.Context, st *store.Store) error {
	idx.writeMu.Lock()
	defer idx.writeMu.Unlock()
	idx.dirtyMeta.Store(false)
	return idx.refreshMetadataLocked(ctx, st)
}

// RefreshMetadataNonBlocking updates account/folder metadata immediately if no index rebuild is running,
// or marks dirtyMeta so an active Rebuild refreshes metadata before releasing writeMu—preventing OAuth
// callbacks from waiting behind a large concurrent Drive sync index rebuild.
func (idx *Index) RefreshMetadataNonBlocking(ctx context.Context, st *store.Store) {
	if idx.writeMu.TryLock() {
		defer idx.writeMu.Unlock()
		idx.dirtyMeta.Store(false)
		_ = idx.refreshMetadataLocked(ctx, st)
		return
	}
	idx.dirtyMeta.Store(true)
}

func (idx *Index) refreshMetadataLocked(ctx context.Context, st *store.Store) error {
	old := idx.snap.Load()
	accounts, rawFolders, mappings, err := loadMetadata(ctx, st)
	if err != nil {
		return err
	}

	accNodes, accMap := buildAccountNodes(accounts)
	folderNodes, folderMap := buildFolderTopology(rawFolders, mappings, accNodes, accMap)

	// Map old accountIdx -> new accountIdx, old folderIdx -> new folderIdx
	oldAccToNew := make([]int, len(old.accounts))
	for i, oa := range old.accounts {
		if na, ok := accMap[oa.id]; ok {
			oldAccToNew[i] = int(na)
		} else {
			oldAccToNew[i] = -1
		}
	}
	oldFolderToNew := make([]uint32, len(old.folders))
	for i, of := range old.folders {
		if i == 0 {
			oldFolderToNew[0] = 0
			continue
		}
		if nf, ok := folderMap[of.raw.ID]; ok {
			oldFolderToNew[i] = nf
		} else {
			oldFolderToNew[i] = 0 // deleted folder moves files to root/trash
		}
	}

	newFiles := make([]fileEntry, 0, len(old.files))
	for i := range old.files {
		fe := old.files[i]
		if int(fe.accountIdx) >= len(oldAccToNew) || oldAccToNew[fe.accountIdx] < 0 {
			continue // disconnected account
		}
		fe.accountIdx = uint16(oldAccToNew[fe.accountIdx])
		if int(fe.folderIdx) < len(oldFolderToNew) {
			fe.folderIdx = oldFolderToNew[fe.folderIdx]
		} else {
			fe.folderIdx = 0
		}
		nameBytes := old.nameArena[fe.nameOff : fe.nameOff+uint32(fe.nameLen)]
		fe.charMask = CharMaskBytes(nameBytes) | accNodes[fe.accountIdx].charMask | folderNodes[fe.folderIdx].charMask
		newFiles = append(newFiles, fe)
	}

	snap := finalizeSnapshot(accNodes, accMap, folderNodes, folderMap, newFiles, old.nameArena)
	idx.snap.Store(snap)
	if idx.dirtyMeta.Swap(false) {
		_ = idx.refreshMetadataLocked(ctx, st)
	}
	return nil
}

// UpsertSingleFile incrementally updates or appends one file by ID without rescanning SQLite's files table.
func (idx *Index) UpsertSingleFile(ctx context.Context, st *store.Store, fileID string) error {
	row, err := st.GetIndexFileByID(ctx, fileID)
	if err != nil {
		return err
	}

	idx.writeMu.Lock()
	defer idx.writeMu.Unlock()

	old := idx.snap.Load()
	ai, okAcc := old.accIdxByID[row.AccountID]
	fi, okFol := old.folderIdxByID[row.FolderID]
	if !okAcc || (row.FolderID != "" && !okFol) {
		// New account or newly mirrored folder appeared; refresh metadata first
		idx.writeMu.Unlock()
		_ = idx.RefreshMetadata(ctx, st)
		idx.writeMu.Lock()
		old = idx.snap.Load()
		ai, okAcc = old.accIdxByID[row.AccountID]
		if !okAcc {
			return nil
		}
		fi = old.folderIdxByID[row.FolderID]
	}

	accounts, rawFolders, mappings, err := loadMetadata(ctx, st)
	if err != nil {
		return err
	}
	accNodes, accMap := buildAccountNodes(accounts)
	folderNodes, folderMap := buildFolderTopology(rawFolders, mappings, accNodes, accMap)
	ai = accMap[row.AccountID]
	fi = folderMap[row.FolderID]

	newArena := old.nameArena
	nameStr := row.Name
	if len(nameStr) > 65535 {
		nameStr = nameStr[:65535]
	}
	nameOff := uint32(len(newArena))
	newArena = append(newArena, nameStr...)
	nameLen := uint16(len(nameStr))

	var tr uint8
	if row.Trashed {
		tr = 1
	}
	updatedEntry := fileEntry{
		charMask:    CharMask(nameStr) | accNodes[ai].charMask | folderNodes[fi].charMask,
		rowID:       row.RowID,
		sizeBytes:   row.SizeBytes,
		createdUnix: row.CreatedUnix,
		nameOff:     nameOff,
		folderIdx:   fi,
		nameLen:     nameLen,
		accountIdx:  ai,
		trashed:     tr,
		kind:        classifyMime(row.MimeType),
	}

	newFiles := make([]fileEntry, len(old.files), len(old.files)+1)
	copy(newFiles, old.files)
	replaced := false
	for i := range newFiles {
		if newFiles[i].rowID == row.RowID {
			newFiles[i] = updatedEntry
			replaced = true
			break
		}
	}
	if !replaced {
		newFiles = append(newFiles, updatedEntry)
	}

	snap := finalizeSnapshot(accNodes, accMap, folderNodes, folderMap, newFiles, newArena)
	idx.snap.Store(snap)
	if idx.dirtyMeta.Swap(false) {
		_ = idx.refreshMetadataLocked(ctx, st)
	}
	return nil
}

// DeleteSingleFileByRowID removes a permanently deleted file from the in-memory index in ~1-2ms.
func (idx *Index) DeleteSingleFileByRowID(ctx context.Context, st *store.Store, rowID int64) error {
	idx.writeMu.Lock()
	defer idx.writeMu.Unlock()

	old := idx.snap.Load()
	accounts, rawFolders, mappings, err := loadMetadata(ctx, st)
	if err != nil {
		return err
	}
	accNodes, accMap := buildAccountNodes(accounts)
	folderNodes, folderMap := buildFolderTopology(rawFolders, mappings, accNodes, accMap)

	newFiles := make([]fileEntry, 0, len(old.files))
	for i := range old.files {
		if old.files[i].rowID == rowID {
			continue
		}
		newFiles = append(newFiles, old.files[i])
	}

	snap := finalizeSnapshot(accNodes, accMap, folderNodes, folderMap, newFiles, old.nameArena)
	idx.snap.Store(snap)
	if idx.dirtyMeta.Swap(false) {
		_ = idx.refreshMetadataLocked(ctx, st)
	}
	return nil
}

func loadMetadata(ctx context.Context, st *store.Store) ([]store.DriveAccount, []store.Folder, []store.FolderMapping, error) {
	accounts, err := st.ListDriveAccounts(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	folders, err := st.ListRawFolders(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	mappings, err := st.ListAllFolderMappings(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	return accounts, folders, mappings, nil
}

func buildAccountNodes(accounts []store.DriveAccount) ([]accountNode, map[string]uint16) {
	nodes := make([]accountNode, len(accounts))
	byID := make(map[string]uint16, len(accounts))
	for i, a := range accounts {
		txt := a.Email
		if a.Alias != "" && !strings.EqualFold(a.Alias, a.Email) {
			txt = a.Email + " " + a.Alias
		}
		nodes[i] = accountNode{
			id:          a.ID,
			email:       a.Email,
			alias:       a.Alias,
			color:       a.Color,
			searchBytes: []byte(txt),
			charMask:    CharMask(txt),
		}
		byID[a.ID] = uint16(i)
	}
	return nodes, byID
}

func buildFolderTopology(
	rawFolders []store.Folder,
	mappings []store.FolderMapping,
	accNodes []accountNode,
	accMap map[string]uint16,
) ([]folderNode, map[string]uint32) {
	numAcc := len(accNodes)
	nodes := make([]folderNode, len(rawFolders)+1)
	byID := make(map[string]uint32, len(rawFolders)+1)
	byID[""] = 0
	nodes[0] = folderNode{
		perAccDirect: make([]int, numAcc),
		perAccFiles:  make([]int, numAcc),
		perAccBytes:  make([]int64, numAcc),
	}

	for i, f := range rawFolders {
		fIdx := uint32(i + 1)
		byID[f.ID] = fIdx
		nodes[fIdx] = folderNode{
			raw:           f,
			nameBytes:     []byte(f.Name),
			driveByAcc:    make(map[uint16]string),
			mappedAccMask: make([]bool, numAcc),
			perAccDirect:  make([]int, numAcc),
			perAccFiles:   make([]int, numAcc),
			perAccBytes:   make([]int64, numAcc),
		}
	}

	// Link parent/child pointers
	for i := 1; i < len(nodes); i++ {
		pid := ""
		if nodes[i].raw.ParentID != nil {
			pid = *nodes[i].raw.ParentID
		}
		pIdx := byID[pid] // falls back to 0 if orphan
		if pIdx == uint32(i) {
			pIdx = 0
		}
		nodes[i].parentIdx = pIdx
		nodes[pIdx].childIdxs = append(nodes[pIdx].childIdxs, uint32(i))
	}

	// Attach Drive folder mappings
	for _, m := range mappings {
		fIdx, okF := byID[m.FolderID]
		aIdx, okA := accMap[m.AccountID]
		if !okF || fIdx == 0 || !okA {
			continue
		}
		nodes[fIdx].driveByAcc[aIdx] = m.DriveFolderID
		nodes[fIdx].mappedAccMask[aIdx] = true
	}

	// Compute fullPath top-down via BFS from root (0)
	visited := make([]bool, len(nodes))
	visited[0] = true
	queue := make([]uint32, 0, len(nodes))
	for _, c := range nodes[0].childIdxs {
		queue = append(queue, c)
	}
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		if visited[curr] {
			continue
		}
		visited[curr] = true
		pIdx := nodes[curr].parentIdx
		if pIdx == 0 || nodes[pIdx].fullPath == "" {
			nodes[curr].fullPath = nodes[curr].raw.Name
		} else {
			nodes[curr].fullPath = nodes[pIdx].fullPath + "/" + nodes[curr].raw.Name
		}
		nodes[curr].fullPathBytes = []byte(nodes[curr].fullPath)
		nodes[curr].charMask = CharMask(nodes[curr].fullPath)
		for _, c := range nodes[curr].childIdxs {
			if !visited[c] {
				queue = append(queue, c)
			}
		}
	}
	// Handle any disconnected cycle remnants defensively
	for i := 1; i < len(nodes); i++ {
		if !visited[i] {
			nodes[i].parentIdx = 0
			nodes[0].childIdxs = append(nodes[0].childIdxs, uint32(i))
			nodes[i].fullPath = nodes[i].raw.Name
			nodes[i].fullPathBytes = []byte(nodes[i].fullPath)
			nodes[i].charMask = CharMask(nodes[i].fullPath)
		}
	}

	return nodes, byID
}

func finalizeSnapshot(
	accNodes []accountNode,
	accMap map[string]uint16,
	folderNodes []folderNode,
	folderMap map[string]uint32,
	files []fileEntry,
	arena []byte,
) *Snapshot {
	numFolders := len(folderNodes)
	numAcc := len(accNodes)

	// 1. Direct file counts + CSR bucket counting
	activeCount := 0
	trashedCount := 0
	for i := range files {
		fe := &files[i]
		if fe.trashed != 0 {
			trashedCount++
			accNodes[fe.accountIdx].trashedFiles++
			continue
		}
		activeCount++
		accNodes[fe.accountIdx].activeFiles++
		accNodes[fe.accountIdx].activeBytes += fe.sizeBytes

		fn := &folderNodes[fe.folderIdx]
		fn.directFiles++
		fn.perAccDirect[fe.accountIdx]++
		fn.perAccFiles[fe.accountIdx]++
		fn.perAccBytes[fe.accountIdx] += fe.sizeBytes
	}

	// Build CSR arrays for O(1) active files lookup by folderIdx
	offsets := make([]uint32, numFolders+1)
	for fIdx := 0; fIdx < numFolders; fIdx++ {
		offsets[fIdx+1] = offsets[fIdx] + uint32(folderNodes[fIdx].directFiles)
	}
	csrIndices := make([]uint32, activeCount)
	writeCursor := make([]uint32, numFolders)
	copy(writeCursor, offsets[:numFolders])

	trashedIndices := make([]uint32, 0, trashedCount)
	for i := range files {
		if files[i].trashed != 0 {
			trashedIndices = append(trashedIndices, uint32(i))
			continue
		}
		fIdx := files[i].folderIdx
		pos := writeCursor[fIdx]
		csrIndices[pos] = uint32(i)
		writeCursor[fIdx] = pos + 1
	}

	// 2. Post-order bottom-up recursive rollup for every folder
	order := make([]uint32, 0, numFolders)
	visited := make([]bool, numFolders)
	var dfs func(u uint32)
	dfs = func(u uint32) {
		if visited[u] {
			return
		}
		visited[u] = true
		for _, c := range folderNodes[u].childIdxs {
			dfs(c)
		}
		order = append(order, u)
	}
	dfs(0)

	for _, u := range order {
		if u == 0 {
			continue
		}
		fn := &folderNodes[u]
		accPresent := make([]bool, numAcc)
		for a := 0; a < numAcc; a++ {
			if fn.mappedAccMask[a] || fn.perAccFiles[a] > 0 {
				accPresent[a] = true
			}
		}
		for _, c := range fn.childIdxs {
			child := &folderNodes[c]
			for a := 0; a < numAcc; a++ {
				fn.perAccFiles[a] += child.perAccFiles[a]
				fn.perAccBytes[a] += child.perAccBytes[a]
			}
			for _, ca := range child.presentAccIdxs {
				accPresent[ca] = true
			}
		}

		totFiles := 0
		var totBytes int64
		for a := 0; a < numAcc; a++ {
			totFiles += fn.perAccFiles[a]
			totBytes += fn.perAccBytes[a]
			if accPresent[a] {
				fn.presentAccIdxs = append(fn.presentAccIdxs, uint16(a))
			}
		}
		fn.totalFiles = totFiles
		fn.totalBytes = totBytes
		fn.raw.FileCount = fn.directFiles
		fn.raw.DirectFiles = fn.directFiles
		fn.raw.TotalFiles = totFiles
		fn.raw.TotalBytes = totBytes
		fn.raw.SubfolderCount = len(fn.childIdxs)
	}

	return &Snapshot{
		accounts:          accNodes,
		accIdxByID:        accMap,
		folders:           folderNodes,
		folderIdxByID:     folderMap,
		files:             files,
		nameArena:         arena,
		folderFileOffsets: offsets,
		folderFileIndices: csrIndices,
		trashedIndices:    trashedIndices,
		totalActiveFiles:  activeCount,
		totalTrashedFiles: trashedCount,
	}
}

func (s *Snapshot) materializeFolder(fIdx uint32, filterAccIdx int) (store.Folder, bool) {
	fn := &s.folders[fIdx]
	fo := fn.raw
	fo.SubfolderCount = len(fn.childIdxs)

	if filterAccIdx >= 0 {
		hasAcc := fn.mappedAccMask[filterAccIdx] || fn.perAccFiles[filterAccIdx] > 0
		if !hasAcc {
			for _, pa := range fn.presentAccIdxs {
				if int(pa) == filterAccIdx {
					hasAcc = true
					break
				}
			}
		}
		if !hasAcc {
			return store.Folder{}, false
		}
		fo.DirectFiles = fn.perAccDirect[filterAccIdx]
		fo.FileCount = fo.DirectFiles
		fo.TotalFiles = fn.perAccFiles[filterAccIdx]
		fo.TotalBytes = fn.perAccBytes[filterAccIdx]
		fo.DriveFolderID = fn.driveByAcc[uint16(filterAccIdx)]
		an := &s.accounts[filterAccIdx]
		fo.AccountIDs = []string{an.id}
		fo.AccountColors = []string{an.color}
		fo.Accounts = []store.FolderAccount{{
			ID:    an.id,
			Email: an.email,
			Alias: an.alias,
			Color: an.color,
		}}
		return fo, true
	}

	fo.AccountIDs = make([]string, 0, len(fn.presentAccIdxs))
	fo.AccountColors = make([]string, 0, len(fn.presentAccIdxs))
	fo.Accounts = make([]store.FolderAccount, 0, len(fn.presentAccIdxs))
	for _, ai := range fn.presentAccIdxs {
		an := &s.accounts[ai]
		fo.AccountIDs = append(fo.AccountIDs, an.id)
		fo.AccountColors = append(fo.AccountColors, an.color)
		fo.Accounts = append(fo.Accounts, store.FolderAccount{
			ID:    an.id,
			Email: an.email,
			Alias: an.alias,
			Color: an.color,
		})
		if fo.DriveFolderID == "" {
			if dfid := fn.driveByAcc[ai]; dfid != "" {
				fo.DriveFolderID = dfid
			}
		}
	}
	return fo, true
}

// --- Tree Level Listing (O(1) Folder Lookup + Paginated Files) ---

type TreeQuery struct {
	ParentFolderID string
	AccountID      string
	Trashed        bool
	SortBy         string // "name" | "account" | "size" | "date"
	SortAsc        bool
	Offset         int
	Limit          int
}

type TreeResponse struct {
	ParentFolderID    string           `json:"parentFolderId"`
	Folders           []store.Folder   `json:"folders"`
	Files             []store.FileView `json:"files"`
	Breadcrumbs       []store.Folder   `json:"breadcrumbs"`
	TotalDirectFiles  int              `json:"totalDirectFiles"`
	HasMoreFiles      bool             `json:"hasMoreFiles"`
	NextOffset        int              `json:"nextOffset"`
	TotalActiveFiles  int              `json:"totalActiveFiles"`
	TotalTrashedFiles int              `json:"totalTrashedFiles"`
	TotalFolderCount  int              `json:"totalFolderCount"`
}

func (idx *Index) ListTreeLevel(ctx context.Context, st *store.Store, q TreeQuery) (*TreeResponse, error) {
	s := idx.Snapshot()
	if q.Limit <= 0 {
		q.Limit = 200
	} else if q.Limit > 500 {
		q.Limit = 500
	}
	if q.Offset < 0 {
		q.Offset = 0
	}

	filterAccIdx := -1
	if q.AccountID != "" {
		if ai, ok := s.accIdxByID[q.AccountID]; ok {
			filterAccIdx = int(ai)
		} else {
			return &TreeResponse{
				ParentFolderID:   q.ParentFolderID,
				Folders:          []store.Folder{},
				Files:            []store.FileView{},
				Breadcrumbs:      []store.Folder{},
				TotalActiveFiles: 0,
				TotalFolderCount: len(s.folders) - 1,
			}, nil
		}
	}

	totActive := s.totalActiveFiles
	totTrashed := s.totalTrashedFiles
	if filterAccIdx >= 0 {
		totActive = s.accounts[filterAccIdx].activeFiles
		totTrashed = s.accounts[filterAccIdx].trashedFiles
	}

	if q.Trashed {
		cand := make([]uint32, 0, len(s.trashedIndices))
		for _, fi := range s.trashedIndices {
			if filterAccIdx >= 0 && int(s.files[fi].accountIdx) != filterAccIdx {
				continue
			}
			cand = append(cand, fi)
		}
		s.sortFileIndices(cand, q.SortBy, q.SortAsc)
		totalDirect := len(cand)
		pageRowIDs := s.sliceRowIDs(cand, q.Offset, q.Limit)
		files, err := st.GetFilesByRowIDs(ctx, pageRowIDs)
		if err != nil {
			return nil, err
		}
		nextOff := q.Offset + len(files)
		return &TreeResponse{
			Folders:           []store.Folder{},
			Files:             files,
			Breadcrumbs:       []store.Folder{},
			TotalDirectFiles:  totalDirect,
			HasMoreFiles:      nextOff < totalDirect,
			NextOffset:        nextOff,
			TotalActiveFiles:  totActive,
			TotalTrashedFiles: totTrashed,
			TotalFolderCount:  len(s.folders) - 1,
		}, nil
	}

	parentIdx, okP := s.folderIdxByID[q.ParentFolderID]
	if !okP {
		parentIdx = 0
	}

	// Breadcrumbs from root -> parentIdx
	breadcrumbs := []store.Folder{}
	if parentIdx != 0 {
		var chain []uint32
		curr := parentIdx
		for curr != 0 {
			chain = append(chain, curr)
			curr = s.folders[curr].parentIdx
		}
		slices.Reverse(chain)
		breadcrumbs = make([]store.Folder, 0, len(chain))
		for _, ci := range chain {
			if fo, ok := s.materializeFolder(ci, -1); ok {
				breadcrumbs = append(breadcrumbs, fo)
			}
		}
	}

	// Child folders
	childIdxs := s.folders[parentIdx].childIdxs
	folders := make([]store.Folder, 0, len(childIdxs))
	for _, ci := range childIdxs {
		if fo, ok := s.materializeFolder(ci, filterAccIdx); ok {
			folders = append(folders, fo)
		}
	}
	sortFolders(folders, q.SortBy, q.SortAsc)

	// Direct files in parentIdx via O(1) CSR slice
	csrStart := s.folderFileOffsets[parentIdx]
	csrEnd := s.folderFileOffsets[parentIdx+1]
	rawSlice := s.folderFileIndices[csrStart:csrEnd]

	var cand []uint32
	if filterAccIdx < 0 {
		cand = make([]uint32, len(rawSlice))
		copy(cand, rawSlice)
	} else {
		cand = make([]uint32, 0, s.folders[parentIdx].perAccDirect[filterAccIdx])
		for _, fi := range rawSlice {
			if int(s.files[fi].accountIdx) == filterAccIdx {
				cand = append(cand, fi)
			}
		}
	}

	s.sortFileIndices(cand, q.SortBy, q.SortAsc)
	totalDirect := len(cand)
	pageRowIDs := s.sliceRowIDs(cand, q.Offset, q.Limit)
	files, err := st.GetFilesByRowIDs(ctx, pageRowIDs)
	if err != nil {
		return nil, err
	}
	nextOff := q.Offset + len(files)

	return &TreeResponse{
		ParentFolderID:    q.ParentFolderID,
		Folders:           folders,
		Files:             files,
		Breadcrumbs:       breadcrumbs,
		TotalDirectFiles:  totalDirect,
		HasMoreFiles:      nextOff < totalDirect,
		NextOffset:        nextOff,
		TotalActiveFiles:  totActive,
		TotalTrashedFiles: totTrashed,
		TotalFolderCount:  len(s.folders) - 1,
	}, nil
}

func sortFolders(folders []store.Folder, sortBy string, asc bool) {
	slices.SortFunc(folders, func(a, b store.Folder) int {
		var c int
		switch sortBy {
		case "account":
			ea, eb := "", ""
			if len(a.Accounts) > 0 {
				ea = a.Accounts[0].Email
			}
			if len(b.Accounts) > 0 {
				eb = b.Accounts[0].Email
			}
			c = compareFoldASCII(ea, eb)
			if c == 0 {
				c = compareFoldASCII(a.Name, b.Name)
			}
		case "size":
			c = cmp.Compare(a.TotalBytes, b.TotalBytes)
			if c == 0 {
				c = compareFoldASCII(a.Name, b.Name)
			}
		case "date":
			c = a.UpdatedAt.Compare(b.UpdatedAt)
		default:
			c = compareFoldASCII(a.Name, b.Name)
		}
		if !asc {
			return -c
		}
		return c
	})
}

func (s *Snapshot) sortFileIndices(indices []uint32, sortBy string, asc bool) {
	if len(indices) <= 1 {
		return
	}
	slices.SortFunc(indices, func(ia, ib uint32) int {
		fa := &s.files[ia]
		fb := &s.files[ib]
		var c int
		switch sortBy {
		case "account":
			c = compareFoldASCII(s.accounts[fa.accountIdx].email, s.accounts[fb.accountIdx].email)
			if c == 0 {
				c = compareFoldBytes(s.fileNameBytes(*fa), s.fileNameBytes(*fb))
			}
		case "size":
			c = cmp.Compare(fa.sizeBytes, fb.sizeBytes)
			if c == 0 {
				c = compareFoldBytes(s.fileNameBytes(*fa), s.fileNameBytes(*fb))
			}
		case "date":
			c = cmp.Compare(fa.createdUnix, fb.createdUnix)
			if c == 0 {
				c = cmp.Compare(fa.rowID, fb.rowID)
			}
		default: // "name"
			c = compareFoldBytes(s.fileNameBytes(*fa), s.fileNameBytes(*fb))
			if c == 0 {
				c = cmp.Compare(fa.rowID, fb.rowID)
			}
		}
		if !asc {
			return -c
		}
		return c
	})
}

func compareFoldBytes(a, b []byte) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		ca := asciiLowerTable[a[i]]
		cb := asciiLowerTable[b[i]]
		if ca != cb {
			if ca < cb {
				return -1
			}
			return 1
		}
	}
	return cmp.Compare(len(a), len(b))
}

func compareFoldASCII(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		ca := asciiLowerTable[a[i]]
		cb := asciiLowerTable[b[i]]
		if ca != cb {
			if ca < cb {
				return -1
			}
			return 1
		}
	}
	return cmp.Compare(len(a), len(b))
}

func (s *Snapshot) sliceRowIDs(indices []uint32, offset, limit int) []int64 {
	if offset >= len(indices) {
		return nil
	}
	end := offset + limit
	if end > len(indices) {
		end = len(indices)
	}
	out := make([]int64, end-offset)
	for i, fi := range indices[offset:end] {
		out[i] = s.files[fi].rowID
	}
	return out
}

// --- Multi-Core Parallel fzf Search (1,000,000+ Files) ---

type SearchOptions struct {
	Query        string
	AccountID    string
	RootFolderID string
	Kind         string
	Trashed      bool
	Offset       int
	Limit        int
}

type FolderSearchHit struct {
	Folder        store.Folder `json:"folder"`
	FullPath      string       `json:"fullPath"`
	Score         int          `json:"score"`
	NamePositions []int        `json:"namePositions,omitempty"`
}

type FileSearchHit struct {
	File          store.FileView `json:"file"`
	FolderPath    string         `json:"folderPath"`
	Score         int            `json:"score"`
	NamePositions []int          `json:"namePositions,omitempty"`
	PathPositions []int          `json:"pathPositions,omitempty"`
}

type SearchResponse struct {
	Query            string            `json:"query"`
	TookMs           float64           `json:"tookMs"`
	TotalFileMatches int               `json:"totalFileMatches"`
	TotalFolderHits  int               `json:"totalFolderHits"`
	HasMoreFiles     bool              `json:"hasMoreFiles"`
	NextOffset       int               `json:"nextOffset"`
	Folders          []FolderSearchHit `json:"folders"`
	Files            []FileSearchHit   `json:"files"`
}

type scoredHit struct {
	idx         uint32
	score       int
	createdUnix int64
}

func hitBetter(a, b scoredHit) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	if a.createdUnix != b.createdUnix {
		return a.createdUnix > b.createdUnix
	}
	return a.idx < b.idx
}

// topKMinHeap maintains the K highest-scoring hits with 0 allocations after initialization.
type topKMinHeap struct {
	data []scoredHit
	cap  int
}

func newTopKMinHeap(k int) topKMinHeap {
	return topKMinHeap{
		data: make([]scoredHit, 0, k),
		cap:  k,
	}
}

func (h *topKMinHeap) consider(cand scoredHit) {
	if len(h.data) < h.cap {
		h.data = append(h.data, cand)
		h.siftUp(len(h.data) - 1)
		return
	}
	// Root h.data[0] is the WORST among current top-K
	if hitBetter(cand, h.data[0]) {
		h.data[0] = cand
		h.siftDown(0)
	}
}

func (h *topKMinHeap) siftUp(i int) {
	for i > 0 {
		p := (i - 1) / 2
		// Min-heap: parent should be WORSE than child; if child is WORSE than parent (i.e. hitBetter(parent, child)), swap!
		if hitBetter(h.data[p], h.data[i]) {
			h.data[p], h.data[i] = h.data[i], h.data[p]
			i = p
		} else {
			break
		}
	}
}

func (h *topKMinHeap) siftDown(i int) {
	n := len(h.data)
	for {
		smallest := i
		l := 2*i + 1
		r := 2*i + 2
		if l < n && hitBetter(h.data[smallest], h.data[l]) {
			smallest = l
		}
		if r < n && hitBetter(h.data[smallest], h.data[r]) {
			smallest = r
		}
		if smallest == i {
			break
		}
		h.data[i], h.data[smallest] = h.data[smallest], h.data[i]
		i = smallest
	}
}

// Search executes multi-core fzf extended fuzzy search over all folders and files in the Snapshot.
func (idx *Index) Search(ctx context.Context, st *store.Store, opts SearchOptions) (*SearchResponse, error) {
	start := time.Now()
	s := idx.Snapshot()

	if opts.Limit <= 0 {
		opts.Limit = 200
	} else if opts.Limit > 500 {
		opts.Limit = 500
	}
	if opts.Offset < 0 {
		opts.Offset = 0
	}

	pq := ParseQuery(opts.Query)
	if len(pq.Groups) == 0 {
		return &SearchResponse{
			Query:   opts.Query,
			TookMs:  0,
			Folders: []FolderSearchHit{},
			Files:   []FileSearchHit{},
		}, nil
	}

	filterAccIdx := -1
	if opts.AccountID != "" {
		ai, ok := s.accIdxByID[opts.AccountID]
		if !ok {
			return &SearchResponse{
				Query:   pq.Raw,
				TookMs:  float64(time.Since(start).Microseconds()) / 1000.0,
				Folders: []FolderSearchHit{},
				Files:   []FileSearchHit{},
			}, nil
		}
		filterAccIdx = int(ai)
	}

	var allowedFolders []bool
	if opts.RootFolderID != "" {
		if rootIdx, ok := s.folderIdxByID[opts.RootFolderID]; ok && rootIdx != 0 {
			allowedFolders = make([]bool, len(s.folders))
			var mark func(u uint32)
			mark = func(u uint32) {
				allowedFolders[u] = true
				for _, c := range s.folders[u].childIdxs {
					mark(c)
				}
			}
			mark(rootIdx)
		}
	}

	kindFilter := parseKindFilter(opts.Kind)
	var wantTrashed uint8
	if opts.Trashed {
		wantTrashed = 1
	}

	// Flatten all unique terms so we can pre-score accounts & folders ONCE instead of 1,000,000 times!
	var allTerms []flatTerm
	groupTermIDs := make([][]int, len(pq.Groups))
	for gi, grp := range pq.Groups {
		ids := make([]int, len(grp))
		for ti, t := range grp {
			pc := t
			pc.Negate = false
			id := len(allTerms)
			allTerms = append(allTerms, flatTerm{term: t, posCopy: pc})
			ids[ti] = id
		}
		groupTermIDs[gi] = ids
	}

	numTerms := len(allTerms)
	numAcc := len(s.accounts)
	numFolders := len(s.folders)

	// accScores[tID*numAcc + accIdx] = match score (>=0) or -1 if no match
	accScores := make([]int, numTerms*max(1, numAcc))
	for tID, ft := range allTerms {
		base := tID * max(1, numAcc)
		for a := 0; a < numAcc; a++ {
			if (s.accounts[a].charMask & ft.posCopy.Mask) != ft.posCopy.Mask {
				accScores[base+a] = -1
				continue
			}
			sc, ok, _ := MatchTermBytes(s.accounts[a].searchBytes, ft.posCopy, false, false)
			if ok {
				accScores[base+a] = sc
			} else {
				accScores[base+a] = -1
			}
		}
	}

	// folderScores[tID*numFolders + fIdx] = match score (>=0) or -1 if no match
	folderScores := make([]int, numTerms*numFolders)
	for tID := range allTerms {
		folderScores[tID*numFolders] = -1 // root folder (0) has empty path
	}
	for tID, ft := range allTerms {
		base := tID * numFolders
		for f := 1; f < numFolders; f++ {
			fn := &s.folders[f]
			if (fn.charMask & ft.posCopy.Mask) != ft.posCopy.Mask {
				folderScores[base+f] = -1
				continue
			}
			// Prefer direct folder basename match score if it matches; otherwise score full path
			if scName, okName, _ := MatchTermBytes(fn.nameBytes, ft.posCopy, true, false); okName {
				folderScores[base+f] = scName
			} else if scPath, okPath, _ := MatchTermBytes(fn.fullPathBytes, ft.posCopy, false, false); okPath {
				folderScores[base+f] = scPath
			} else {
				folderScores[base+f] = -1
			}
		}
	}

	// 1. Search Folders (active view only)
	folderHits := []FolderSearchHit{}
	totalFolderHits := 0
	if !opts.Trashed && kindFilter == 0 && opts.Offset == 0 {
		const maxFolderResults = 40
		fHeap := newTopKMinHeap(maxFolderResults)
		for f := 1; f < numFolders; f++ {
			if allowedFolders != nil && (!allowedFolders[f] || s.folders[f].raw.ID == opts.RootFolderID) {
				continue
			}
			fn := &s.folders[f]
			if filterAccIdx >= 0 {
				has := fn.mappedAccMask[filterAccIdx] || fn.perAccFiles[filterAccIdx] > 0
				if !has {
					for _, pa := range fn.presentAccIdxs {
						if int(pa) == filterAccIdx {
							has = true
							break
						}
					}
				}
				if !has {
					continue
				}
			}

			totalSc := 0
			matchedAll := true
			for gi, tIDs := range groupTermIDs {
				_ = gi
				bestGroupSc := -1
				groupOK := false
				for _, tID := range tIDs {
					ft := &allTerms[tID]
					fSc := folderScores[tID*numFolders+f]
					aSc := -1
					if filterAccIdx >= 0 {
						aSc = accScores[tID*max(1, numAcc)+filterAccIdx]
					} else {
						for _, pa := range fn.presentAccIdxs {
							if sAcc := accScores[tID*max(1, numAcc)+int(pa)]; sAcc > aSc {
								aSc = sAcc
							}
						}
					}
					hit := fSc >= 0 || aSc >= 0
					if ft.term.Negate {
						if !hit {
							groupOK = true
							if 0 > bestGroupSc {
								bestGroupSc = 0
							}
						}
					} else if hit {
						groupOK = true
						sc := max(fSc, aSc)
						if sc > bestGroupSc {
							bestGroupSc = sc
						}
					}
				}
				if !groupOK {
					matchedAll = false
					break
				}
				totalSc += bestGroupSc
			}

			if matchedAll {
				totalFolderHits++
				fHeap.consider(scoredHit{
					idx:         uint32(f),
					score:       totalSc,
					createdUnix: fn.raw.UpdatedAt.Unix(),
				})
			}
		}

		if len(fHeap.data) > 0 {
			winners := fHeap.data
			slices.SortFunc(winners, func(a, b scoredHit) int {
				if hitBetter(a, b) {
					return -1
				}
				if hitBetter(b, a) {
					return 1
				}
				return 0
			})
			folderHits = make([]FolderSearchHit, 0, len(winners))
			for _, w := range winners {
				fo, ok := s.materializeFolder(w.idx, filterAccIdx)
				if !ok {
					continue
				}
				fn := &s.folders[w.idx]
				namePos := collectHighlightPositions(fn.nameBytes, allTerms)
				folderHits = append(folderHits, FolderSearchHit{
					Folder:        fo,
					FullPath:      fn.fullPath,
					Score:         w.score,
					NamePositions: namePos,
				})
			}
		}
	}

	// 2. Multi-Core Parallel File Scan
	totalFiles := len(s.files)
	if totalFiles == 0 {
		return &SearchResponse{
			Query:            pq.Raw,
			TookMs:           float64(time.Since(start).Microseconds()) / 1000.0,
			TotalFileMatches: 0,
			TotalFolderHits:  totalFolderHits,
			Folders:          folderHits,
			Files:            []FileSearchHit{},
		}, nil
	}

	topCap := opts.Offset + opts.Limit
	if topCap > 2000 {
		topCap = 2000
	}

	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	if totalFiles < 16384 {
		workers = 1
	} else if chunk := totalFiles / 8192; chunk < workers {
		workers = max(1, chunk)
	}

	type workerOut struct {
		heap    topKMinHeap
		matches int
	}
	results := make([]workerOut, workers)
	var wg sync.WaitGroup
	chunkSize := (totalFiles + workers - 1) / workers
	reqMask := pq.RequiredMask
	accStride := max(1, numAcc)

	for w := 0; w < workers; w++ {
		wStart := w * chunkSize
		if wStart >= totalFiles {
			break
		}
		wEnd := wStart + chunkSize
		if wEnd > totalFiles {
			wEnd = totalFiles
		}
		wg.Add(1)
		go func(workerID, lo, hi int) {
			defer wg.Done()
			heap := newTopKMinHeap(topCap)
			matchedCount := 0
			var pathScratch [512]byte

			for i := lo; i < hi; i++ {
				if (i-lo)&4095 == 0 && ctx.Err() != nil {
					break
				}
				fe := s.files[i]
				if fe.trashed != wantTrashed {
					continue
				}
				if filterAccIdx >= 0 && int(fe.accountIdx) != filterAccIdx {
					continue
				}
				if kindFilter != 0 && fe.kind != kindFilter {
					continue
				}
				if allowedFolders != nil && !allowedFolders[fe.folderIdx] {
					continue
				}
				// Single-instruction 64-bit bloom/char bitmask filter!
				if (fe.charMask & reqMask) != reqMask {
					continue
				}

				nameBytes := s.nameArena[fe.nameOff : fe.nameOff+uint32(fe.nameLen)]
				totalSc := 0
				okAll := true

				for _, tIDs := range groupTermIDs {
					bestGrp := -1
					grpOK := false
					for _, tID := range tIDs {
						ft := &allTerms[tID]
						fSc := folderScores[tID*numFolders+int(fe.folderIdx)]
						aSc := accScores[tID*accStride+int(fe.accountIdx)]

						if ft.term.Negate {
							if fSc >= 0 || aSc >= 0 {
								continue
							}
							if _, hitName, _ := MatchTermBytes(nameBytes, ft.posCopy, true, false); hitName {
								continue
							}
							grpOK = true
							if 0 > bestGrp {
								bestGrp = 0
							}
							continue
						}

						bestTermSc := -1
						if scName, hitName, _ := MatchTermBytes(nameBytes, ft.term, true, false); hitName {
							bestTermSc = scName
						}
						// Discount folder/account-only match slightly vs direct filename match so filename matches rank above folder-wide matches
						if fSc >= 0 {
							adj := fSc - 6
							if adj < 1 {
								adj = 1
							}
							if adj > bestTermSc {
								bestTermSc = adj
							}
						}
						if aSc >= 0 {
							adj := aSc - 10
							if adj < 1 {
								adj = 1
							}
							if adj > bestTermSc {
								bestTermSc = adj
							}
						}
						// Cross-boundary path/filename fuzzy match (e.g. "tax/deed" or "propdeed" across "Property/Deed.pdf") with 0 heap allocs
						if bestTermSc < 0 && fe.folderIdx != 0 && ft.term.Mode == TermFuzzy {
							fp := s.folders[fe.folderIdx].fullPathBytes
							need := len(fp) + 1 + len(nameBytes)
							if need <= len(pathScratch) {
								n := copy(pathScratch[:], fp)
								pathScratch[n] = '/'
								n += 1 + copy(pathScratch[n+1:], nameBytes)
								if scCross, hitCross, _ := MatchTermBytes(pathScratch[:n], ft.term, false, false); hitCross {
									bestTermSc = scCross
								}
							}
						}

						if bestTermSc >= 0 {
							grpOK = true
							if bestTermSc > bestGrp {
								bestGrp = bestTermSc
							}
						}
					}

					if !grpOK {
						okAll = false
						break
					}
					totalSc += bestGrp
				}

				if okAll {
					matchedCount++
					heap.consider(scoredHit{
						idx:         uint32(i),
						score:       totalSc,
						createdUnix: fe.createdUnix,
					})
				}
			}
			results[workerID] = workerOut{heap: heap, matches: matchedCount}
		}(w, wStart, wEnd)
	}
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Merge worker heaps
	totalFileMatches := 0
	merged := newTopKMinHeap(topCap)
	for _, r := range results {
		totalFileMatches += r.matches
		for _, h := range r.heap.data {
			merged.consider(h)
		}
	}

	winners := merged.data
	slices.SortFunc(winners, func(a, b scoredHit) int {
		if hitBetter(a, b) {
			return -1
		}
		if hitBetter(b, a) {
			return 1
		}
		return 0
	})

	if opts.Offset >= len(winners) {
		return &SearchResponse{
			Query:            pq.Raw,
			TookMs:           float64(time.Since(start).Microseconds()) / 1000.0,
			TotalFileMatches: totalFileMatches,
			TotalFolderHits:  totalFolderHits,
			HasMoreFiles:     false,
			NextOffset:       opts.Offset,
			Folders:          folderHits,
			Files:            []FileSearchHit{},
		}, nil
	}

	pageEnd := opts.Offset + opts.Limit
	if pageEnd > len(winners) {
		pageEnd = len(winners)
	}
	pageWinners := winners[opts.Offset:pageEnd]

	rowIDs := make([]int64, len(pageWinners))
	for i, w := range pageWinners {
		rowIDs[i] = s.files[w.idx].rowID
	}

	hydrated, err := st.GetFilesByRowIDs(ctx, rowIDs)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]store.FileView, len(hydrated))
	for _, fv := range hydrated {
		byID[fv.ID] = fv
	}

	// Hydrate final FileSearchHit slice in exact fzf score rank order and compute exact highlight positions ONLY for these winners!
	fileHits := make([]FileSearchHit, 0, len(hydrated))
	for i, fv := range hydrated {
		if i >= len(pageWinners) {
			break
		}
		w := pageWinners[i]
		fe := s.files[w.idx]
		fPath := ""
		var fpBytes []byte
		if fe.folderIdx != 0 && int(fe.folderIdx) < len(s.folders) {
			fPath = s.folders[fe.folderIdx].fullPath
			fpBytes = s.folders[fe.folderIdx].fullPathBytes
		}
		namePos, pathPos := collectFileHighlights(fpBytes, []byte(fv.Name), allTerms)
		fileHits = append(fileHits, FileSearchHit{
			File:          fv,
			FolderPath:    fPath,
			Score:         w.score,
			NamePositions: namePos,
			PathPositions: pathPos,
		})
	}

	nextOff := opts.Offset + len(fileHits)
	return &SearchResponse{
		Query:            pq.Raw,
		TookMs:           float64(time.Since(start).Microseconds()) / 1000.0,
		TotalFileMatches: totalFileMatches,
		TotalFolderHits:  totalFolderHits,
		HasMoreFiles:     nextOff < totalFileMatches && nextOff < 2000,
		NextOffset:       nextOff,
		Folders:          folderHits,
		Files:            fileHits,
	}, nil
}

type flatTerm struct {
	term    Term
	posCopy Term
}

func collectHighlightPositions(text []byte, terms []flatTerm) []int {
	if len(text) == 0 {
		return nil
	}
	var out []int
	seen := make(map[int]struct{})
	for _, ft := range terms {
		if ft.term.Negate {
			continue
		}
		if _, ok, pos := MatchTermBytes(text, ft.term, true, true); ok {
			for _, p := range pos {
				if _, exists := seen[p]; !exists {
					seen[p] = struct{}{}
					out = append(out, p)
				}
			}
		}
	}
	if len(out) > 1 {
		slices.Sort(out)
	}
	return out
}

func collectFileHighlights(folderPath, fileName []byte, terms []flatTerm) (namePos []int, pathPos []int) {
	nameSeen := make(map[int]struct{})
	pathSeen := make(map[int]struct{})

	for _, ft := range terms {
		if ft.term.Negate {
			continue
		}
		matchedDirect := false
		if _, ok, pos := MatchTermBytes(fileName, ft.term, true, true); ok {
			matchedDirect = true
			for _, p := range pos {
				if _, ex := nameSeen[p]; !ex {
					nameSeen[p] = struct{}{}
					namePos = append(namePos, p)
				}
			}
		}
		if len(folderPath) > 0 {
			if _, ok, pos := MatchTermBytes(folderPath, ft.term, false, true); ok {
				matchedDirect = true
				for _, p := range pos {
					if _, ex := pathSeen[p]; !ex {
						pathSeen[p] = struct{}{}
						pathPos = append(pathPos, p)
					}
				}
			}
		}
		if !matchedDirect && len(folderPath) > 0 && ft.term.Mode == TermFuzzy {
			combined := make([]byte, 0, len(folderPath)+1+len(fileName))
			combined = append(combined, folderPath...)
			combined = append(combined, '/')
			splitAt := len(combined)
			combined = append(combined, fileName...)
			if _, ok, pos := MatchTermBytes(combined, ft.term, false, true); ok {
				for _, p := range pos {
					if p < len(folderPath) {
						if _, ex := pathSeen[p]; !ex {
							pathSeen[p] = struct{}{}
							pathPos = append(pathPos, p)
						}
					} else if p >= splitAt {
						np := p - splitAt
						if _, ex := nameSeen[np]; !ex {
							nameSeen[np] = struct{}{}
							namePos = append(namePos, np)
						}
					}
				}
			}
		}
	}

	if len(namePos) > 1 {
		slices.Sort(namePos)
	}
	if len(pathPos) > 1 {
		slices.Sort(pathPos)
	}
	return namePos, pathPos
}
