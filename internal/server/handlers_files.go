package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"tessera/internal/router"
	"tessera/internal/store"
)

// safeInlineMimes is a strict allowlist of non-executable media types permitted for inline preview.
// HTML, SVG, XML, and script types are intentionally excluded and forced to attachment download.
var safeInlineMimes = map[string]bool{
	"image/jpeg":      true,
	"image/png":       true,
	"image/gif":       true,
	"image/webp":      true,
	"image/avif":      true,
	"image/bmp":       true,
	"application/pdf": true,
	"video/mp4":       true,
	"video/webm":      true,
	"video/ogg":       true,
	"video/quicktime": true,
	"audio/mpeg":      true,
	"audio/mp4":       true,
	"audio/ogg":       true,
	"audio/wav":       true,
	"audio/webm":      true,
	"text/plain":      true,
}

func (s *Server) handleListFolders(w http.ResponseWriter, r *http.Request) {
	all := r.URL.Query().Get("all") == "1"
	var parentPtr *string
	if pid := strings.TrimSpace(r.URL.Query().Get("parentId")); pid != "" {
		parentPtr = &pid
	}
	folders, err := s.store.ListFolders(r.Context(), parentPtr, all)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to list folders.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"folders": folders})
}

func (s *Server) handleCreateFolder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name     string  `json:"name"`
		Color    string  `json:"color"`
		ParentID *string `json:"parentId"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_JSON", "Invalid JSON payload.")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 180 {
		writeErr(w, http.StatusBadRequest, "INVALID_NAME", "Folder name must be 1 to 180 characters.")
		return
	}
	color := strings.TrimSpace(req.Color)
	if color != "" && !hexColorRe.MatchString(color) {
		writeErr(w, http.StatusBadRequest, "INVALID_COLOR", "Invalid folder hex color.")
		return
	}

	folder, err := s.store.CreateFolder(r.Context(), req.ParentID, name, color)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "PARENT_NOT_FOUND", "Parent folder not found.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to create folder.")
		return
	}
	_ = s.store.LogActivity(r.Context(), "FOLDER_CREATED", "Created unified folder "+folder.Name, "")
	writeJSON(w, http.StatusCreated, map[string]any{"folder": folder})
}

func (s *Server) handleUpdateFolder(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Name      *string `json:"name"`
		Color     *string `json:"color"`
		SetParent bool    `json:"setParent"`
		ParentID  *string `json:"parentId"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_JSON", "Invalid JSON payload.")
		return
	}
	if req.Color != nil && *req.Color != "" && !hexColorRe.MatchString(*req.Color) {
		writeErr(w, http.StatusBadRequest, "INVALID_COLOR", "Invalid folder hex color.")
		return
	}

	updated, err := s.store.UpdateFolder(r.Context(), id, req.Name, req.Color, req.SetParent, req.ParentID)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "Folder not found.")
		return
	}
	if errors.Is(err, store.ErrInvalidParent) {
		writeErr(w, http.StatusBadRequest, "INVALID_PARENT", "Cannot move a folder into itself or one of its subfolders.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to update folder.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"folder": updated})
}

func (s *Server) handleDeleteFolder(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	folder, err := s.store.GetFolder(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "Folder not found.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load folder.")
		return
	}
	if err := s.store.DeleteFolder(r.Context(), id); err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to delete folder.")
		return
	}
	_ = s.store.LogActivity(r.Context(), "FOLDER_DELETED", fmt.Sprintf("Deleted folder %s (contained files moved to Trash)", folder.Name), "")
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleListFiles(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	folderID := strings.TrimSpace(q.Get("folderId"))
	trashed := q.Get("trashed") == "1"
	allLevels := q.Get("all") == "1"

	filter := store.FileFilter{
		Query:     q.Get("q"),
		AccountID: strings.TrimSpace(q.Get("accountId")),
		FolderID:  folderID,
		AllLevels: allLevels,
		Kind:      strings.TrimSpace(q.Get("kind")),
		Trashed:   trashed,
	}

	files, err := s.store.ListFiles(ctx, filter)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to list files.")
		return
	}

	var folders []store.Folder
	var breadcrumbs []store.Folder
	if !trashed {
		if allLevels {
			if folderID != "" {
				breadcrumbs, _ = s.store.GetFolderBreadcrumbs(ctx, folderID)
			}
			folders, _ = s.store.ListFoldersFiltered(ctx, nil, true, filter.AccountID)
		} else if filter.Query == "" && filter.Kind == "" {
			var parentPtr *string
			if folderID != "" {
				parentPtr = &folderID
				breadcrumbs, _ = s.store.GetFolderBreadcrumbs(ctx, folderID)
			}
			folders, _ = s.store.ListFoldersFiltered(ctx, parentPtr, false, filter.AccountID)
		}
	}
	if folders == nil {
		folders = []store.Folder{}
	}
	if breadcrumbs == nil {
		breadcrumbs = []store.Folder{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"files":       files,
		"folders":     folders,
		"breadcrumbs": breadcrumbs,
	})
}

func (s *Server) handleGetFile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	fileRec, err := s.store.GetFile(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "File not found.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load file.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"file": fileRec})
}

// ensureMirroredDriveFolder mirrors a virtual folder hierarchy inside an account's Tessera Drive folder
// so files are cleanly organized even when browsing Google Drive directly.
func (s *Server) ensureMirroredDriveFolder(ctx context.Context, accountID, accessToken, folderID string) (string, error) {
	rootID, err := s.ensureAccountRootFolder(ctx, accountID, accessToken)
	if err != nil {
		return "", err
	}
	if folderID == "" {
		return rootID, nil
	}

	chain, err := s.store.GetFolderBreadcrumbs(ctx, folderID)
	if err != nil {
		return "", err
	}

	currParentDriveID := rootID
	for _, fo := range chain {
		if mappedID, err := s.store.GetFolderDriveMapping(ctx, fo.ID, accountID); err == nil && mappedID != "" {
			currParentDriveID = mappedID
			continue
		}
		createdDriveID, err := s.drive.EnsureFolder(ctx, accessToken, fo.Name, currParentDriveID)
		if err != nil {
			return "", err
		}
		_ = s.store.SetFolderDriveMapping(ctx, fo.ID, accountID, createdDriveID)
		currParentDriveID = createdDriveID
	}
	return currParentDriveID, nil
}

type limitCountReader struct {
	r       io.Reader
	max     int64
	readSum int64
}

func (l *limitCountReader) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	l.readSum += int64(n)
	if l.readSum > l.max {
		return n, errors.New("upload exceeds maximum permitted file size")
	}
	return n, err
}

// handleStreamUpload pipes multipart file bytes directly to the selected Google Drive account
// without buffering the file in RAM or writing temporary disk files.
func (s *Server) handleStreamUpload(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	folderID := strings.TrimSpace(q.Get("folderId"))
	targetAccountID := strings.TrimSpace(q.Get("targetAccountId"))
	declaredSize := int64(-1)
	if rawSize := strings.TrimSpace(q.Get("size")); rawSize != "" {
		if parsed, err := strconv.ParseInt(rawSize, 10, 64); err == nil && parsed >= 0 {
			declaredSize = parsed
		}
	}

	if declaredSize > s.cfg.MaxUploadBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", "File exceeds maximum configured upload limit.")
		return
	}

	mr, err := r.MultipartReader()
	if err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_MULTIPART", "Expected multipart/form-data upload stream.")
		return
	}

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			writeErr(w, http.StatusBadRequest, "FILE_REQUIRED", "No file part received in multipart stream.")
			return
		}
		if err != nil {
			writeErr(w, http.StatusBadRequest, "MULTIPART_READ_ERROR", "Malformed multipart upload stream.")
			return
		}

		formName := part.FormName()
		fileName := strings.TrimSpace(part.FileName())
		if fileName == "" && formName != "file" {
			valBytes, _ := io.ReadAll(io.LimitReader(part, 1024))
			_ = part.Close()
			val := strings.TrimSpace(string(valBytes))
			switch formName {
			case "folderId":
				folderID = val
			case "targetAccountId":
				targetAccountID = val
			case "size":
				if parsed, err := strconv.ParseInt(val, 10, 64); err == nil && parsed >= 0 {
					declaredSize = parsed
				}
			}
			continue
		}
		defer part.Close()

		if fileName == "" {
			fileName = "untitled"
		}
		if folderID != "" {
			if _, err := s.store.GetFolder(ctx, folderID); err != nil {
				writeErr(w, http.StatusNotFound, "FOLDER_NOT_FOUND", "Destination folder does not exist.")
				return
			}
		}

		reserveSize := declaredSize
		if reserveSize < 0 {
			reserveSize = 0
		}
		chosenAcc, release, err := s.selector.Select(ctx, reserveSize, targetAccountID)
		if err != nil {
			status := http.StatusConflict
			code := "ROUTING_FAILED"
			if errors.Is(err, router.ErrNoConnectedAccounts) {
				status = http.StatusPreconditionRequired
				code = "NO_ACCOUNTS"
			} else if errors.Is(err, router.ErrInsufficientQuota) {
				status = http.StatusInsufficientStorage
				code = "INSUFFICIENT_QUOTA"
			}
			writeErr(w, status, code, err.Error())
			return
		}
		defer release()

		accessToken, _, err := s.getValidAccessToken(ctx, chosenAcc.ID)
		if err != nil {
			writeErr(w, http.StatusBadGateway, "DRIVE_AUTH_ERROR", fmt.Sprintf("Failed to authenticate %s: %v", chosenAcc.Email, err))
			return
		}

		driveParentID, err := s.ensureMirroredDriveFolder(ctx, chosenAcc.ID, accessToken, folderID)
		if err != nil {
			writeErr(w, http.StatusBadGateway, "DRIVE_FOLDER_ERROR", fmt.Sprintf("Failed to prepare Drive folder on %s: %v", chosenAcc.Email, err))
			return
		}

		partMime := part.Header.Get("Content-Type")
		if partMime == "" {
			partMime = "application/octet-stream"
		}

		countedReader := &limitCountReader{r: part, max: s.cfg.MaxUploadBytes}
		uploaded, err := s.drive.StreamUpload(ctx, accessToken, driveParentID, fileName, partMime, declaredSize, countedReader)
		if err != nil {
			writeErr(w, http.StatusBadGateway, "DRIVE_UPLOAD_FAILED", err.Error())
			return
		}

		var folderPtr *string
		if folderID != "" {
			folderPtr = &folderID
		}
		finalSize := uploaded.SizeBytes
		if finalSize == 0 {
			finalSize = countedReader.readSum
		}

		savedFile, err := s.store.UpsertFile(ctx, store.FileInput{
			AccountID:   chosenAcc.ID,
			FolderID:    folderPtr,
			DriveFileID: uploaded.ID,
			Name:        uploaded.Name,
			MimeType:    uploaded.MimeType,
			SizeBytes:   finalSize,
			Checksum:    uploaded.MD5Checksum,
			WebViewLink: uploaded.WebViewLink,
		})
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Uploaded to Drive, but failed to index locally.")
			return
		}

		// Refresh account quota so subsequent uploads and the mosaic bar stay accurate
		_ = s.syncAccountQuotaAndFiles(ctx, chosenAcc.ID, false)
		_ = s.store.LogActivity(ctx, "FILE_UPLOADED", fmt.Sprintf("Uploaded %s (%s) -> %s", savedFile.Name, humanBytes(savedFile.SizeBytes), chosenAcc.Alias), chosenAcc.Email)

		writeJSON(w, http.StatusCreated, map[string]any{"file": savedFile})
		return
	}
}

func (s *Server) handlePreviewFile(w http.ResponseWriter, r *http.Request) {
	s.streamFileResponse(w, r, true)
}

func (s *Server) handleDownloadFile(w http.ResponseWriter, r *http.Request) {
	s.streamFileResponse(w, r, false)
}

func (s *Server) streamFileResponse(w http.ResponseWriter, r *http.Request, inlineRequested bool) {
	ctx := r.Context()
	id := r.PathValue("id")

	fileRec, err := s.store.GetFile(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "File not found.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load file metadata.")
		return
	}

	if fileRec.Origin == "existing" {
		writeErr(w, http.StatusForbidden, "METADATA_ONLY_VIEW", "This existing Google Drive file is indexed in metadata-only mode (no local file download). Open it directly in Google Drive.")
		return
	}

	accessToken, _, err := s.getValidAccessToken(ctx, fileRec.AccountID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "DRIVE_AUTH_ERROR", err.Error())
		return
	}

	dl, err := s.drive.OpenDownloadStream(ctx, accessToken, fileRec.DriveFileID, fileRec.MimeType, r.Header.Get("Range"))
	if err != nil {
		writeErr(w, http.StatusBadGateway, "DRIVE_STREAM_FAILED", err.Error())
		return
	}
	defer dl.Body.Close()

	baseMime := strings.ToLower(strings.TrimSpace(strings.Split(dl.ContentType, ";")[0]))
	disposition := "attachment"
	if inlineRequested && safeInlineMimes[baseMime] {
		disposition = "inline"
	}

	fileName := fileRec.Name
	if dl.FileNameExt != "" && !strings.HasSuffix(strings.ToLower(fileName), dl.FileNameExt) {
		fileName += dl.FileNameExt
	}

	// Sandboxed CSP prevents any active content execution even on inline previews
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; media-src 'self'; style-src 'unsafe-inline'; sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", dl.ContentType)
	w.Header().Set("Content-Disposition", contentDisposition(disposition, fileName))
	w.Header().Set("Accept-Ranges", "bytes")
	if dl.ContentLength != "" {
		w.Header().Set("Content-Length", dl.ContentLength)
	}
	if dl.ContentRange != "" {
		w.Header().Set("Content-Range", dl.ContentRange)
	}

	w.WriteHeader(dl.StatusCode)
	_, _ = io.Copy(w, dl.Body)
}

func (s *Server) handleUpdateFile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req struct {
		Name      *string `json:"name"`
		SetFolder bool    `json:"setFolder"`
		FolderID  *string `json:"folderId"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_JSON", "Invalid JSON payload.")
		return
	}

	existing, err := s.store.GetFile(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "File not found.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load file.")
		return
	}

	if req.Name != nil {
		trimmed := strings.TrimSpace(*req.Name)
		if trimmed == "" || len(trimmed) > 240 {
			writeErr(w, http.StatusBadRequest, "INVALID_NAME", "File name must be 1 to 240 characters.")
			return
		}
		req.Name = &trimmed
		if trimmed != existing.Name {
			accessToken, _, err := s.getValidAccessToken(ctx, existing.AccountID)
			if err != nil {
				writeErr(w, http.StatusBadGateway, "DRIVE_AUTH_ERROR", err.Error())
				return
			}
			if err := s.drive.RenameOrTrashFile(ctx, accessToken, existing.DriveFileID, &trimmed, nil); err != nil {
				writeErr(w, http.StatusBadGateway, "DRIVE_RENAME_FAILED", err.Error())
				return
			}
		}
	}

	updated, err := s.store.UpdateFile(ctx, id, req.Name, req.SetFolder, req.FolderID)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "FOLDER_NOT_FOUND", "Target folder not found.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to update file.")
		return
	}
	_ = s.store.LogActivity(ctx, "FILE_UPDATED", "Updated "+updated.Name, updated.AccountEmail)
	writeJSON(w, http.StatusOK, map[string]any{"file": updated})
}

func (s *Server) handleTrashFile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	fileRec, err := s.store.GetFile(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "File not found.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load file.")
		return
	}

	if accessToken, _, err := s.getValidAccessToken(ctx, fileRec.AccountID); err == nil {
		tr := true
		_ = s.drive.RenameOrTrashFile(ctx, accessToken, fileRec.DriveFileID, nil, &tr)
	}
	if err := s.store.SetFileTrashed(ctx, id, true); err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to trash file.")
		return
	}
	_ = s.store.LogActivity(ctx, "FILE_TRASHED", "Moved "+fileRec.Name+" to Trash", fileRec.AccountEmail)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleRestoreFile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	fileRec, err := s.store.GetFile(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "File not found.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load file.")
		return
	}

	if accessToken, _, err := s.getValidAccessToken(ctx, fileRec.AccountID); err == nil {
		tr := false
		_ = s.drive.RenameOrTrashFile(ctx, accessToken, fileRec.DriveFileID, nil, &tr)
	}
	if err := s.store.SetFileTrashed(ctx, id, false); err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to restore file.")
		return
	}
	_ = s.store.LogActivity(ctx, "FILE_RESTORED", "Restored "+fileRec.Name+" from Trash", fileRec.AccountEmail)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleDeleteFilePermanent(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	fileRec, err := s.store.GetFile(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "File not found.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load file.")
		return
	}

	if fileRec.Origin == "existing" {
		writeErr(w, http.StatusForbidden, "METADATA_ONLY_VIEW", "This existing Google Drive file is indexed in metadata-only mode (no local file download). Open it directly in Google Drive.")
		return
	}

	accessToken, _, err := s.getValidAccessToken(ctx, fileRec.AccountID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "DRIVE_AUTH_ERROR", err.Error())
		return
	}
	if err := s.drive.DeleteFilePermanently(ctx, accessToken, fileRec.DriveFileID); err != nil {
		writeErr(w, http.StatusBadGateway, "DRIVE_DELETE_FAILED", err.Error())
		return
	}
	if err := s.store.DeleteFileRecord(ctx, id); err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Deleted remotely, failed to remove index entry.")
		return
	}
	_ = s.syncAccountQuotaAndFiles(ctx, fileRec.AccountID, false)
	_ = s.store.LogActivity(ctx, "FILE_DELETED", "Permanently deleted "+fileRec.Name+" from Google Drive", fileRec.AccountEmail)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleListActivity(w http.ResponseWriter, r *http.Request) {
	logs, err := s.store.ListActivityLogs(r.Context(), 80)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load activity log.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": logs})
}

func (s *Server) handleSystemBackup(w http.ResponseWriter, r *http.Request) {
	tmpFile := filepath.Join(os.TempDir(), fmt.Sprintf("tessera-backup-%d.sqlite", time.Now().UnixNano()))
	defer os.Remove(tmpFile)

	if err := s.store.BackupTo(r.Context(), tmpFile); err != nil {
		writeErr(w, http.StatusInternalServerError, "BACKUP_FAILED", "Failed to snapshot SQLite database: "+err.Error())
		return
	}

	f, err := os.Open(tmpFile)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "BACKUP_OPEN_FAILED", "Failed to read snapshot.")
		return
	}
	defer f.Close()
	stat, _ := f.Stat()

	dlName := fmt.Sprintf("tessera-vault-%s.sqlite", time.Now().UTC().Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/vnd.sqlite3")
	w.Header().Set("Content-Disposition", contentDisposition("attachment", dlName))
	if stat != nil {
		w.Header().Set("Content-Length", strconv.FormatInt(stat.Size(), 10))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}

func contentDisposition(dispType, fileName string) string {
	var ascii strings.Builder
	for _, r := range fileName {
		if r >= 0x20 && r <= 0x7e && r != '"' && r != '\\' {
			ascii.WriteRune(r)
		} else {
			ascii.WriteByte('_')
		}
	}
	fallback := ascii.String()
	if fallback == "" {
		fallback = "download"
	}
	encoded := url.PathEscape(fileName)
	return fmt.Sprintf(`%s; filename="%s"; filename*=UTF-8''%s`, dispType, fallback, encoded)
}

func humanBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}
