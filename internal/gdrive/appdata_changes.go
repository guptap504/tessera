package gdrive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// DriveChange represents a single incremental change event from Google Drive's changes.list API.
type DriveChange struct {
	FileID      string
	Removed     bool
	Trashed     bool
	OwnedByMe   bool
	IsFolder    bool
	HasFileMeta bool
	Name        string
	MimeType    string
	SizeBytes   int64
	MD5Checksum string
	WebViewLink string
	Parents     []string
	CreatedAt   time.Time
}

// AppDataFile represents a hidden app-private metadata file inside Google Drive's appDataFolder space.
type AppDataFile struct {
	ID            string
	Name          string
	MD5Checksum   string
	ModifiedTime  string
	AppProperties map[string]string
}

// FetchChangesStartPageToken obtains the current Drive changes cursor token before a full scan
// so subsequent syncs only fetch incremental deltas via ListDriveChanges.
func (c *Client) FetchChangesStartPageToken(ctx context.Context, accessToken string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.DriveAPIBaseURL+"/changes/startPageToken", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("fetch startPageToken (%d): %s", resp.StatusCode, sanitizeGoogleErr(body))
	}
	var parsed struct {
		StartPageToken string `json:"startPageToken"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.StartPageToken == "" {
		return "", errors.New("missing startPageToken in Google Drive response")
	}
	return parsed.StartPageToken, nil
}

// ListDriveChanges fetches all folder and file changes since startPageToken.
// If Google reports the token is expired/invalid (400/404/410), tokenInvalid=true is returned
// so the caller can self-heal via a full scan.
func (c *Client) ListDriveChanges(
	ctx context.Context,
	accessToken string,
	startPageToken string,
	onProgress func(changesFound int),
) (changes []DriveChange, newStartPageToken string, tokenInvalid bool, err error) {
	if startPageToken == "" {
		return nil, "", true, errors.New("empty changes pageToken")
	}

	pageToken := startPageToken
	for {
		v := url.Values{}
		v.Set("pageToken", pageToken)
		v.Set("spaces", "drive")
		v.Set("pageSize", "1000")
		v.Set("includeRemoved", "true")
		v.Set("restrictToMyDrive", "false")
		v.Set("fields", "nextPageToken,newStartPageToken,changes(fileId,removed,file(id,name,mimeType,size,md5Checksum,webViewLink,parents,trashed,ownedByMe,createdTime))")

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.DriveAPIBaseURL+"/changes?"+v.Encode(), nil)
		if err != nil {
			return nil, "", false, err
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)

		resp, err := c.HTTPClient.Do(req)
		if err != nil {
			return nil, "", false, err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()

		if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
			return nil, "", true, fmt.Errorf("changes pageToken expired (%d): %s", resp.StatusCode, sanitizeGoogleErr(body))
		}
		if resp.StatusCode >= 300 {
			return nil, "", false, fmt.Errorf("drive changes.list failed (%d): %s", resp.StatusCode, sanitizeGoogleErr(body))
		}

		var parsed struct {
			NextPageToken     string `json:"nextPageToken"`
			NewStartPageToken string `json:"newStartPageToken"`
			Changes           []struct {
				FileID  string `json:"fileId"`
				Removed bool   `json:"removed"`
				File    *struct {
					ID          string   `json:"id"`
					Name        string   `json:"name"`
					MimeType    string   `json:"mimeType"`
					Size        string   `json:"size"`
					MD5Checksum string   `json:"md5Checksum"`
					WebViewLink string   `json:"webViewLink"`
					Parents     []string `json:"parents"`
					Trashed     bool     `json:"trashed"`
					OwnedByMe   *bool    `json:"ownedByMe"`
					CreatedTime string   `json:"createdTime"`
				} `json:"file"`
			} `json:"changes"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, "", false, err
		}

		for _, item := range parsed.Changes {
			fid := item.FileID
			if fid == "" && item.File != nil {
				fid = item.File.ID
			}
			if fid == "" {
				continue
			}

			ch := DriveChange{
				FileID:  fid,
				Removed: item.Removed,
			}
			if item.File != nil {
				ch.HasFileMeta = true
				ch.Trashed = item.File.Trashed
				ch.OwnedByMe = item.File.OwnedByMe == nil || *item.File.OwnedByMe
				ch.IsFolder = item.File.MimeType == FolderMimeType
				ch.Name = item.File.Name
				ch.MimeType = item.File.MimeType
				ch.SizeBytes, _ = strconv.ParseInt(item.File.Size, 10, 64)
				ch.MD5Checksum = item.File.MD5Checksum
				ch.Parents = item.File.Parents
				if item.File.CreatedTime != "" {
					ch.CreatedAt, _ = time.Parse(time.RFC3339, item.File.CreatedTime)
				}
				link := item.File.WebViewLink
				if link == "" && !ch.IsFolder {
					link = fmt.Sprintf("https://drive.google.com/file/d/%s/view", url.PathEscape(fid))
				}
				ch.WebViewLink = link
			}
			changes = append(changes, ch)
		}

		if onProgress != nil {
			onProgress(len(changes))
		}

		if parsed.NextPageToken != "" {
			pageToken = parsed.NextPageToken
			continue
		}
		return changes, parsed.NewStartPageToken, false, nil
	}
}

// ListAppDataFiles lists hidden Tessera sync artifacts stored in the user's own Google Drive appDataFolder.
func (c *Client) ListAppDataFiles(ctx context.Context, accessToken string) ([]AppDataFile, error) {
	v := url.Values{}
	v.Set("spaces", "appDataFolder")
	v.Set("pageSize", "50")
	v.Set("fields", "files(id,name,md5Checksum,modifiedTime,appProperties)")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.DriveAPIBaseURL+"/files?"+v.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("list appDataFolder (%d): %s", resp.StatusCode, sanitizeGoogleErr(body))
	}

	var parsed struct {
		Files []struct {
			ID            string            `json:"id"`
			Name          string            `json:"name"`
			MD5Checksum   string            `json:"md5Checksum"`
			ModifiedTime  string            `json:"modifiedTime"`
			AppProperties map[string]string `json:"appProperties"`
		} `json:"files"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}

	out := make([]AppDataFile, 0, len(parsed.Files))
	for _, f := range parsed.Files {
		if f.ID == "" || f.Name == "" {
			continue
		}
		out = append(out, AppDataFile{
			ID:            f.ID,
			Name:          f.Name,
			MD5Checksum:   f.MD5Checksum,
			ModifiedTime:  f.ModifiedTime,
			AppProperties: f.AppProperties,
		})
	}
	return out, nil
}

// DownloadAppDataFile downloads a binary file stored inside appDataFolder.
func (c *Client) DownloadAppDataFile(ctx context.Context, accessToken, fileID string) ([]byte, error) {
	u := fmt.Sprintf("%s/files/%s?alt=media", c.DriveAPIBaseURL, url.PathEscape(fileID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	resp, err := c.UploadHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
		return nil, fmt.Errorf("download appDataFolder file (%d): %s", resp.StatusCode, sanitizeGoogleErr(b))
	}
	return io.ReadAll(io.LimitReader(resp.Body, 128<<20))
}

// UpsertAppDataFile creates or updates a file in-place inside appDataFolder using Google Drive's resumable upload session.
func (c *Client) UpsertAppDataFile(
	ctx context.Context,
	accessToken string,
	existingFileID string,
	name string,
	appProps map[string]string,
	data []byte,
) (string, error) {
	if existingFileID != "" {
		updatedID, status, err := c.uploadAppDataResumable(ctx, accessToken, http.MethodPatch, existingFileID, name, appProps, data)
		if err == nil {
			return updatedID, nil
		}
		if status != http.StatusNotFound {
			return "", err
		}
	}
	createdID, _, err := c.uploadAppDataResumable(ctx, accessToken, http.MethodPost, "", name, appProps, data)
	return createdID, err
}

func (c *Client) uploadAppDataResumable(
	ctx context.Context,
	accessToken string,
	method string,
	existingFileID string,
	name string,
	appProps map[string]string,
	data []byte,
) (string, int, error) {
	meta := map[string]any{
		"name": name,
	}
	if len(appProps) > 0 {
		meta["appProperties"] = appProps
	}
	initURL := c.DriveUploadBaseURL + "/files?uploadType=resumable&fields=id"
	if method == http.MethodPatch && existingFileID != "" {
		initURL = fmt.Sprintf("%s/files/%s?uploadType=resumable&fields=id", c.DriveUploadBaseURL, url.PathEscape(existingFileID))
	} else {
		meta["parents"] = []string{"appDataFolder"}
	}
	metaBytes, _ := json.Marshal(meta)

	initReq, err := http.NewRequestWithContext(ctx, method, initURL, bytes.NewReader(metaBytes))
	if err != nil {
		return "", 0, err
	}
	initReq.Header.Set("Authorization", "Bearer "+accessToken)
	initReq.Header.Set("Content-Type", "application/json; charset=UTF-8")
	initReq.Header.Set("X-Upload-Content-Type", "application/octet-stream")
	initReq.Header.Set("X-Upload-Content-Length", strconv.Itoa(len(data)))

	initResp, err := c.HTTPClient.Do(initReq)
	if err != nil {
		return "", 0, err
	}
	defer initResp.Body.Close()

	if initResp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(initResp.Body, 256<<10))
		return "", initResp.StatusCode, fmt.Errorf("init appDataFolder upload (%d): %s", initResp.StatusCode, sanitizeGoogleErr(b))
	}
	sessionURI := initResp.Header.Get("Location")
	if sessionURI == "" {
		return "", 0, errors.New("missing resumable Location header for appDataFolder upload")
	}

	putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURI, bytes.NewReader(data))
	if err != nil {
		return "", 0, err
	}
	putReq.Header.Set("Content-Type", "application/octet-stream")
	putReq.ContentLength = int64(len(data))

	putResp, err := c.UploadHTTPClient.Do(putReq)
	if err != nil {
		return "", 0, err
	}
	defer putResp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(putResp.Body, 256<<10))
	if putResp.StatusCode >= 300 {
		return "", putResp.StatusCode, fmt.Errorf("put appDataFolder payload (%d): %s", putResp.StatusCode, sanitizeGoogleErr(respBytes))
	}

	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(respBytes, &out); err != nil || out.ID == "" {
		if existingFileID != "" {
			return existingFileID, http.StatusOK, nil
		}
		return "", 0, errors.New("missing file id in appDataFolder upload response")
	}
	return out.ID, http.StatusOK, nil
}
