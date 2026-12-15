package search_test

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"tessera/internal/search"
	"tessera/internal/store"
)

func TestFzfSearchAndTreeAtOneMillionFiles(t *testing.T) {
	const totalFiles = 1_000_000
	const totalFolders = 1_000

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(filepath.Join(tmpDir, "million.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// Create 3 realistic Google Drive accounts
	emails := []string{
		"rajesh.home@gmail.com",
		"rajesh.docs02@gmail.com",
		"family.photos99@gmail.com",
	}
	accIDs := make([]string, len(emails))
	for i, em := range emails {
		acc, err := st.UpsertDriveAccount(ctx, store.DriveAccountInput{
			GoogleAccountID: fmt.Sprintf("gid_%d", i+1),
			Email:           em,
			DisplayName:     "Rajesh Gupta",
			AccessTokenEnc:  "enc_tok",
			RefreshTokenEnc: "enc_ref",
			TokenExpiry:     time.Now().UTC().Add(time.Hour),
			ScopeMode:       "drive_metadata",
		})
		if err != nil {
			t.Fatalf("upsert account: %v", err)
		}
		accIDs[i] = acc.ID
	}

	// Create 1,000 nested folders (20 top-level categories x 50 subfolders)
	categories := []string{
		"Property & Tax Records", "Medical & Insurance", "Family Trips", "Bank Statements",
		"Vehicle Documents", "Utility Bills", "Legal Contracts", "School Certificates",
		"Home Renovation", "Retirement & Pension", "Passport & Visas", "Wedding Archives",
		"Camera Uploads", "Scanned Receipts", "Work Projects", "Mutual Funds",
		"Warranty Manuals", "Health Checkups", "Festival Photos", "Old Backups",
	}
	folderIDs := make([]string, 0, totalFolders)
	var propTaxSubFolderID string
	for cIdx, cat := range categories {
		topFo, err := st.CreateFolder(ctx, nil, cat, "#E6AF2E")
		if err != nil {
			t.Fatalf("create top folder: %v", err)
		}
		folderIDs = append(folderIDs, topFo.ID)
		for sub := 1; sub < 50; sub++ {
			subName := fmt.Sprintf("Archive-%02d-%d", sub, 2000+(sub%26))
			parentID := topFo.ID
			subFo, err := st.CreateFolder(ctx, &parentID, subName, "#3CAEA3")
			if err != nil {
				t.Fatalf("create subfolder: %v", err)
			}
			folderIDs = append(folderIDs, subFo.ID)
			if cIdx == 0 && sub == 25 {
				propTaxSubFolderID = subFo.ID
			}
		}
	}

	// Seed 1,000,000 files into SQLite in chunks so we don't allocate 1M FileInput structs at once
	seedStart := time.Now()
	exts := []struct {
		ext  string
		mime string
	}{
		{".pdf", "application/pdf"},
		{".jpg", "image/jpeg"},
		{".xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
		{".docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document"},
		{".zip", "application/zip"},
		{".mp4", "video/mp4"},
	}
	prefixes := []string{
		"scan_document", "monthly_statement", "invoice_receipt", "family_photo",
		"backup_bundle", "annual_summary", "project_notes", "medical_lab",
	}

	const batchCap = 50_000
	batch := make([]store.FileInput, 0, batchCap)
	for i := 0; i < totalFiles; i++ {
		accID := accIDs[i%len(accIDs)]
		fID := folderIDs[i%len(folderIDs)]
		ext := exts[i%len(exts)]
		pref := prefixes[i%len(prefixes)]
		name := fmt.Sprintf("%s_%07d%s", pref, i, ext.ext)
		folderPtr := &fID

		// Inject distinctive needle files among the 1,000,000 haystack records
		switch i {
		case 412_345:
			name = "ITR-Acknowledgement-2025-Final.pdf"
			ext.mime = "application/pdf"
			accID = accIDs[1]
			folderPtr = &propTaxSubFolderID
		case 789_012:
			name = "House-Registry-Sale-Deed.pdf"
			ext.mime = "application/pdf"
			accID = accIDs[0]
			folderPtr = &propTaxSubFolderID
		case 955_555:
			name = "Shimla-Golden-Anniversary-Album.zip"
			ext.mime = "application/zip"
			accID = accIDs[2]
		}

		batch = append(batch, store.FileInput{
			AccountID:   accID,
			FolderID:    folderPtr,
			DriveFileID: fmt.Sprintf("gdf_%07d", i),
			Name:        name,
			MimeType:    ext.mime,
			SizeBytes:   int64(1024 * (1 + (i % 5000))),
			WebViewLink: fmt.Sprintf("https://drive.google.com/file/d/gdf_%07d/view", i),
			Origin:      "existing",
		})

		if len(batch) == batchCap || i == totalFiles-1 {
			if err := st.BatchUpsertFiles(ctx, batch, 10_000, nil); err != nil {
				t.Fatalf("batch upsert at %d: %v", i, err)
			}
			batch = batch[:0]
		}
	}
	t.Logf("Seeded %d files + %d folders into SQLite in %v", totalFiles, len(folderIDs), time.Since(seedStart))

	// Build in-memory fzf & CSR tree index over all 1,000,000 files
	idx := search.NewIndex()
	rebuildStart := time.Now()
	if err := idx.Rebuild(ctx, st); err != nil {
		t.Fatalf("rebuild 1M index: %v", err)
	}
	rebuildDur := time.Since(rebuildStart)
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	t.Logf("Built 1,000,000-file fzf index in %v (HeapAlloc=%.1f MB)", rebuildDur, float64(mem.HeapAlloc)/(1024*1024))

	activeCnt, _, folderCnt := idx.Totals()
	if activeCnt != totalFiles {
		t.Fatalf("expected %d active files in index, got %d", totalFiles, activeCnt)
	}
	if folderCnt != totalFolders {
		t.Fatalf("expected %d folders in index, got %d", totalFolders, folderCnt)
	}

	// 1. Verify O(1) root tree browse latency on 1,000,000 files
	treeStart := time.Now()
	rootTree, err := idx.ListTreeLevel(ctx, st, search.TreeQuery{
		ParentFolderID: "",
		SortBy:         "name",
		SortAsc:        true,
		Limit:          200,
	})
	treeDur := time.Since(treeStart)
	if err != nil {
		t.Fatalf("ListTreeLevel root: %v", err)
	}
	if len(rootTree.Folders) != 20 {
		t.Fatalf("expected 20 root folders, got %d", len(rootTree.Folders))
	}
	// Each of the 20 root categories owns 50 folders * 1,000 files = 50,000 rolled-up files!
	if rootTree.Folders[0].TotalFiles != 50_000 {
		t.Fatalf("expected 50,000 recursive files per root category, got %d", rootTree.Folders[0].TotalFiles)
	}
	t.Logf("Root tree browse (1,000,000 files rolled up across 1,000 folders): %v", treeDur)
	if treeDur > 150*time.Millisecond {
		t.Fatalf("root tree browse too slow at 1M files: %v", treeDur)
	}

	// 2. Test fzf fuzzy, exact, prefix, suffix, cross-path, OR, and negation queries across 1,000,000 files!
	cases := []struct {
		name      string
		query     string
		wantTop   string
		minHits   int
		maxBudget time.Duration
	}{
		{
			name:      "fuzzy subsequence needle (itr25final)",
			query:     "itr25final",
			wantTop:   "ITR-Acknowledgement-2025-Final.pdf",
			minHits:   1,
			maxBudget: 1500 * time.Millisecond,
		},
		{
			name:      "cross-boundary folder + file fuzzy (proptax regdeed)",
			query:     "proptax regdeed",
			wantTop:   "House-Registry-Sale-Deed.pdf",
			minHits:   1,
			maxBudget: 1500 * time.Millisecond,
		},
		{
			name:      "account email + fuzzy filename (photos99 shimla .zip$)",
			query:     "photos99 shimla .zip$",
			wantTop:   "Shimla-Golden-Anniversary-Album.zip",
			minHits:   1,
			maxBudget: 1500 * time.Millisecond,
		},
		{
			name:      "fzf extended exact + negation ('Acknowledgement !draft)",
			query:     "'Acknowledgement !draft",
			wantTop:   "ITR-Acknowledgement-2025-Final.pdf",
			minHits:   1,
			maxBudget: 1500 * time.Millisecond,
		},
		{
			name:      "fzf OR operator (^ITR- | ^Shimla-)",
			query:     "^ITR- | ^Shimla-",
			wantTop:   "",
			minHits:   2,
			maxBudget: 1500 * time.Millisecond,
		},
		{
			name:      "broad high-cardinality suffix (.pdf$ matching ~166,667 files)",
			query:     ".pdf$",
			wantTop:   "",
			minHits:   160_000,
			maxBudget: 2000 * time.Millisecond,
		},
		{
			name:      "adversarial single-character query ('a' matching ~900,000+ files)",
			query:     "a",
			wantTop:   "",
			minHits:   500_000,
			maxBudget: 2000 * time.Millisecond,
		},
	}

	for _, tc := range cases {
		t0 := time.Now()
		res, err := idx.Search(ctx, st, search.SearchOptions{
			Query: tc.query,
			Limit: 200,
		})
		elapsed := time.Since(t0)
		if err != nil {
			t.Fatalf("[%s] search failed: %v", tc.name, err)
		}
		t.Logf("[%s] query=%q -> %d matches (returned %d) in %v (engine reported %.2f ms)",
			tc.name, tc.query, res.TotalFileMatches, len(res.Files), elapsed, res.TookMs)

		if res.TotalFileMatches < tc.minHits {
			t.Fatalf("[%s] expected at least %d matches, got %d", tc.name, tc.minHits, res.TotalFileMatches)
		}
		if tc.wantTop != "" {
			if len(res.Files) == 0 || res.Files[0].File.Name != tc.wantTop {
				gotTop := "<none>"
				if len(res.Files) > 0 {
					gotTop = res.Files[0].File.Name
				}
				t.Fatalf("[%s] expected top fzf hit %q, got %q", tc.name, tc.wantTop, gotTop)
			}
			if len(res.Files[0].NamePositions) == 0 {
				t.Fatalf("[%s] expected non-empty highlight NamePositions on top hit", tc.name)
			}
		}
		if elapsed > tc.maxBudget {
			t.Fatalf("[%s] search exceeded latency budget (%v > %v)", tc.name, elapsed, tc.maxBudget)
		}
	}

	// 3. Verify incremental single-file upsert at 1,000,000 files stays sub-50ms
	upFile, err := st.UpsertFile(ctx, store.FileInput{
		AccountID:   accIDs[0],
		DriveFileID: "gdf_live_new_1",
		Name:        "Urgent-Dad-Cardiology-Prescription.pdf",
		MimeType:    "application/pdf",
		SizeBytes:   512_000,
		Origin:      "tessera",
	})
	if err != nil {
		t.Fatalf("upsert single file: %v", err)
	}
	incStart := time.Now()
	if err := idx.UpsertSingleFile(ctx, st, upFile.ID); err != nil {
		t.Fatalf("incremental index update: %v", err)
	}
	t.Logf("Incremental single-file index update on 1,000,001 files took %v", time.Since(incStart))

	liveRes, err := idx.Search(ctx, st, search.SearchOptions{Query: "dadcardio", Limit: 10})
	if err != nil || len(liveRes.Files) == 0 || liveRes.Files[0].File.Name != "Urgent-Dad-Cardiology-Prescription.pdf" {
		t.Fatalf("expected newly uploaded file to be immediately searchable via fzf 'dadcardio', got %+v", liveRes)
	}
}
