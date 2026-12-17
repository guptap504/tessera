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
	"strings"
	"time"
)

const (
	FolderMimeType = "application/vnd.google-apps.folder"
	RootFolderName = "Tessera"
)

// Client talks directly to Google OAuth2 and Google Drive v3 REST endpoints with streaming I/O.
type Client struct {
	HTTPClient         *http.Client
	UploadHTTPClient   *http.Client
	AuthBaseURL        string
	TokenURL           string
	RevokeURL          string
	UserInfoURL        string
	DriveAPIBaseURL    string
	DriveUploadBaseURL string
}

// NewClient constructs a production Google Drive v3 client with tuned timeouts.
func NewClient() *Client {
	return &Client{
		HTTPClient: &http.Client{
			Timeout: 45 * time.Second,
		},
		// Streaming uploads/downloads can run for many minutes on large files
		UploadHTTPClient: &http.Client{
			Timeout: 0,
		},
		AuthBaseURL:        "https://accounts.google.com/o/oauth2/v2/auth",
		TokenURL:           "https://oauth2.googleapis.com/token",
		RevokeURL:          "https://oauth2.googleapis.com/revoke",
		UserInfoURL:        "https://www.googleapis.com/oauth2/v2/userinfo",
		DriveAPIBaseURL:    "https://www.googleapis.com/drive/v3",
		DriveUploadBaseURL: "https://www.googleapis.com/upload/drive/v3",
	}
}

type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
	TokenType    string `json:"token_type"`
}

type UserInfo struct {
	ID            string `json:"id"`
	Email         string `json:"email"`
	VerifiedEmail bool   `json:"verified_email"`
	Name          string `json:"name"`
	Picture       string `json:"picture"`
}

type QuotaInfo struct {
	TotalBytes *int64
	UsedBytes  int64
	TrashBytes int64
}

type UploadedFile struct {
	ID          string
	Name        string
	MimeType    string
	SizeBytes   int64
	MD5Checksum string
	WebViewLink string
}

type RemoteFile struct {
	ID          string
	Name        string
	MimeType    string
	SizeBytes   int64
	MD5Checksum string
	WebViewLink string
	Parents     []string
	CreatedAt   time.Time
}

type RemoteFolder struct {
	ID          string
	Name        string
	WebViewLink string
	Parents     []string
}

type DownloadStream struct {
	Body          io.ReadCloser
	StatusCode    int
	ContentType   string
	ContentLength string
	ContentRange  string
	FileNameExt   string
	IsExported    bool
}

// ScopesForMode returns OAuth scopes for:
// - "drive_metadata" (default): metadata-only view of all existing Drive files/folders + upload/manage Tessera's own files (never downloads existing file contents)
// - "drive_file": least-privilege access strictly to Tessera-created files only
// - "drive_full": full read/write access across the entire Google Drive
func ScopesForMode(mode string) []string {
	scopes := []string{
		"https://www.googleapis.com/auth/drive.appdata",
		"https://www.googleapis.com/auth/userinfo.email",
		"https://www.googleapis.com/auth/userinfo.profile",
	}
	switch mode {
	case "drive_full":
		return append([]string{"https://www.googleapis.com/auth/drive"}, scopes...)
	case "drive_file":
		return append([]string{"https://www.googleapis.com/auth/drive.file"}, scopes...)
	default: // "drive_metadata"
		return append([]string{
			"https://www.googleapis.com/auth/drive.metadata.readonly",
			"https://www.googleapis.com/auth/drive.file",
		}, scopes...)
	}
}

// BuildAuthURL generates a Google OAuth2 authorization URL protected by CSRF state and PKCE S256
// forcing explicit consent (used when linking additional Drive accounts).
func (c *Client) BuildAuthURL(clientID, redirectURI, state, codeChallenge, scopeMode string) string {
	return c.BuildAuthURLWithPrompt(clientID, redirectURI, state, codeChallenge, scopeMode, "consent")
}

// BuildAuthURLWithPrompt generates a Google OAuth2 authorization URL with a configurable prompt
// (e.g. "select_account" for fast 1-tap returning app sign-in, or "consent" when a refresh token is required).
func (c *Client) BuildAuthURLWithPrompt(clientID, redirectURI, state, codeChallenge, scopeMode, prompt string) string {
	if strings.TrimSpace(prompt) == "" {
		prompt = "select_account"
	}
	v := url.Values{}
	v.Set("client_id", clientID)
	v.Set("redirect_uri", redirectURI)
	v.Set("response_type", "code")
	v.Set("access_type", "offline")
	v.Set("prompt", prompt)
	v.Set("include_granted_scopes", "true")
	v.Set("scope", strings.Join(ScopesForMode(scopeMode), " "))
	v.Set("state", state)
	v.Set("code_challenge", codeChallenge)
	v.Set("code_challenge_method", "S256")
	return c.AuthBaseURL + "?" + v.Encode()
}

func (c *Client) ExchangeCode(ctx context.Context, clientID, clientSecret, redirectURI, code, codeVerifier string) (*TokenResponse, error) {
	form := url.Values{}
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("redirect_uri", redirectURI)
	form.Set("code", code)
	form.Set("code_verifier", codeVerifier)
	form.Set("grant_type", "authorization_code")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("oauth token exchange failed: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("google token error (%d): %s", resp.StatusCode, sanitizeGoogleErr(body))
	}

	var tok TokenResponse
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, fmt.Errorf("decode token response: %w", err)
	}
	if tok.AccessToken == "" {
		return nil, errors.New("google did not return an access_token")
	}
	if tok.ExpiresIn <= 0 {
		tok.ExpiresIn = 3600
	}
	return &tok, nil
}

func (c *Client) RefreshAccessToken(ctx context.Context, clientID, clientSecret, refreshToken string) (*TokenResponse, error) {
	form := url.Values{}
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("refresh_token", refreshToken)
	form.Set("grant_type", "refresh_token")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("refresh token request failed: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("google refresh error (%d): %s", resp.StatusCode, sanitizeGoogleErr(body))
	}

	var tok TokenResponse
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, err
	}
	if tok.AccessToken == "" {
		return nil, errors.New("empty access_token on refresh")
	}
	if tok.ExpiresIn <= 0 {
		tok.ExpiresIn = 3600
	}
	return &tok, nil
}

// RevokeToken revokes a refresh or access token with Google when disconnecting an account.
func (c *Client) RevokeToken(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	form := url.Values{}
	form.Set("token", token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.RevokeURL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return nil
}

func (c *Client) FetchUserInfo(ctx context.Context, accessToken string) (*UserInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.UserInfoURL, nil)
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
		return nil, fmt.Errorf("userinfo error (%d): %s", resp.StatusCode, sanitizeGoogleErr(body))
	}
	var info UserInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, err
	}
	if info.ID == "" || info.Email == "" {
		return nil, errors.New("google profile missing id or email")
	}
	if !info.VerifiedEmail {
		return nil, errors.New("google account email is not verified")
	}
	return &info, nil
}

func (c *Client) FetchQuota(ctx context.Context, accessToken string) (*QuotaInfo, error) {
	u := c.DriveAPIBaseURL + "/about?fields=storageQuota"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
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
		return nil, fmt.Errorf("drive quota error (%d): %s", resp.StatusCode, sanitizeGoogleErr(body))
	}

	var payload struct {
		StorageQuota struct {
			Limit             string `json:"limit"`
			Usage             string `json:"usage"`
			UsageInDriveTrash string `json:"usageInDriveTrash"`
		} `json:"storageQuota"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}

	q := &QuotaInfo{}
	if payload.StorageQuota.Limit != "" {
		if v, err := strconv.ParseInt(payload.StorageQuota.Limit, 10, 64); err == nil {
			q.TotalBytes = &v
		}
	}
	if payload.StorageQuota.Usage != "" {
		q.UsedBytes, _ = strconv.ParseInt(payload.StorageQuota.Usage, 10, 64)
	}
	if payload.StorageQuota.UsageInDriveTrash != "" {
		q.TrashBytes, _ = strconv.ParseInt(payload.StorageQuota.UsageInDriveTrash, 10, 64)
	}
	return q, nil
}

func escapeDriveQuery(val string) string {
	val = strings.ReplaceAll(val, `\`, `\\`)
	return strings.ReplaceAll(val, `'`, `\'`)
}

// EnsureFolder finds or creates a Drive folder under parentID (use "root" for Drive root).
func (c *Client) EnsureFolder(ctx context.Context, accessToken, name, parentID string) (string, error) {
	if parentID == "" {
		parentID = "root"
	}
	q := fmt.Sprintf(
		"name = '%s' and mimeType = '%s' and '%s' in parents and trashed = false",
		escapeDriveQuery(name), FolderMimeType, escapeDriveQuery(parentID),
	)
	v := url.Values{}
	v.Set("q", q)
	v.Set("spaces", "drive")
	v.Set("fields", "files(id,name)")
	v.Set("pageSize", "1")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.DriveAPIBaseURL+"/files?"+v.Encode(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("list folder error (%d): %s", resp.StatusCode, sanitizeGoogleErr(body))
	}
	var listRes struct {
		Files []struct {
			ID string `json:"id"`
		} `json:"files"`
	}
	if err := json.Unmarshal(body, &listRes); err == nil && len(listRes.Files) > 0 && listRes.Files[0].ID != "" {
		return listRes.Files[0].ID, nil
	}

	// Create folder
	createPayload, _ := json.Marshal(map[string]any{
		"name":     name,
		"mimeType": FolderMimeType,
		"parents":  []string{parentID},
	})
	creq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.DriveAPIBaseURL+"/files?fields=id", bytes.NewReader(createPayload))
	if err != nil {
		return "", err
	}
	creq.Header.Set("Authorization", "Bearer "+accessToken)
	creq.Header.Set("Content-Type", "application/json")

	cresp, err := c.HTTPClient.Do(creq)
	if err != nil {
		return "", err
	}
	defer cresp.Body.Close()

	cbody, _ := io.ReadAll(io.LimitReader(cresp.Body, 1<<20))
	if cresp.StatusCode >= 300 {
		return "", fmt.Errorf("create folder error (%d): %s", cresp.StatusCode, sanitizeGoogleErr(cbody))
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(cbody, &created); err != nil || created.ID == "" {
		return "", errors.New("failed to parse created folder id")
	}
	return created.ID, nil
}

// StreamUpload streams body directly to Google Drive using a 2-step resumable upload session
// with O(1) memory overhead (never buffers the file in RAM or on disk).
func (c *Client) StreamUpload(
	ctx context.Context,
	accessToken string,
	parentFolderID string,
	fileName string,
	mimeType string,
	declaredSize int64,
	body io.Reader,
) (*UploadedFile, error) {
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	metaBytes, _ := json.Marshal(map[string]any{
		"name":    fileName,
		"parents": []string{parentFolderID},
	})

	initURL := c.DriveUploadBaseURL + "/files?uploadType=resumable&fields=id,name,mimeType,size,md5Checksum,webViewLink"
	initReq, err := http.NewRequestWithContext(ctx, http.MethodPost, initURL, bytes.NewReader(metaBytes))
	if err != nil {
		return nil, err
	}
	initReq.Header.Set("Authorization", "Bearer "+accessToken)
	initReq.Header.Set("Content-Type", "application/json; charset=UTF-8")
	initReq.Header.Set("X-Upload-Content-Type", mimeType)
	if declaredSize >= 0 {
		initReq.Header.Set("X-Upload-Content-Length", strconv.FormatInt(declaredSize, 10))
	}

	initResp, err := c.HTTPClient.Do(initReq)
	if err != nil {
		return nil, fmt.Errorf("initiate drive upload: %w", err)
	}
	defer initResp.Body.Close()

	if initResp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(initResp.Body, 1<<20))
		return nil, fmt.Errorf("drive upload init failed (%d): %s", initResp.StatusCode, sanitizeGoogleErr(b))
	}
	sessionURI := initResp.Header.Get("Location")
	if sessionURI == "" {
		return nil, errors.New("google drive did not return a resumable session URI")
	}

	// Stream bytes straight from the incoming reader to Google Drive
	putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURI, body)
	if err != nil {
		return nil, err
	}
	putReq.Header.Set("Content-Type", mimeType)
	if declaredSize >= 0 {
		putReq.ContentLength = declaredSize
	}

	putResp, err := c.UploadHTTPClient.Do(putReq)
	if err != nil {
		return nil, fmt.Errorf("stream upload to drive: %w", err)
	}
	defer putResp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(putResp.Body, 2<<20))
	if putResp.StatusCode >= 300 {
		return nil, fmt.Errorf("drive upload failed (%d): %s", putResp.StatusCode, sanitizeGoogleErr(respBytes))
	}

	var raw struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		MimeType    string `json:"mimeType"`
		Size        string `json:"size"`
		MD5Checksum string `json:"md5Checksum"`
		WebViewLink string `json:"webViewLink"`
	}
	if err := json.Unmarshal(respBytes, &raw); err != nil {
		return nil, fmt.Errorf("parse uploaded file response: %w", err)
	}
	size, _ := strconv.ParseInt(raw.Size, 10, 64)
	if size == 0 && declaredSize > 0 {
		size = declaredSize
	}
	name := raw.Name
	if name == "" {
		name = fileName
	}
	mt := raw.MimeType
	if mt == "" {
		mt = mimeType
	}
	return &UploadedFile{
		ID:          raw.ID,
		Name:        name,
		MimeType:    mt,
		SizeBytes:   size,
		MD5Checksum: raw.MD5Checksum,
		WebViewLink: raw.WebViewLink,
	}, nil
}

var workspaceExports = map[string]struct {
	Mime string
	Ext  string
}{
	"application/vnd.google-apps.document":     {Mime: "application/pdf", Ext: ".pdf"},
	"application/vnd.google-apps.spreadsheet":  {Mime: "application/pdf", Ext: ".pdf"},
	"application/vnd.google-apps.presentation": {Mime: "application/pdf", Ext: ".pdf"},
	"application/vnd.google-apps.drawing":      {Mime: "image/png", Ext: ".png"},
}

// OpenDownloadStream opens an HTTP stream (supporting HTTP Range requests) from Google Drive.
func (c *Client) OpenDownloadStream(ctx context.Context, accessToken, driveFileID, storedMime, rangeHeader string) (*DownloadStream, error) {
	exp, isWorkspaceDoc := workspaceExports[storedMime]
	var targetURL string
	if isWorkspaceDoc {
		targetURL = fmt.Sprintf("%s/files/%s/export?mimeType=%s", c.DriveAPIBaseURL, url.PathEscape(driveFileID), url.QueryEscape(exp.Mime))
	} else {
		targetURL = fmt.Sprintf("%s/files/%s?alt=media", c.DriveAPIBaseURL, url.PathEscape(driveFileID))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	if rangeHeader != "" && !isWorkspaceDoc {
		req.Header.Set("Range", rangeHeader)
	}

	resp, err := c.UploadHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, fmt.Errorf("drive stream error (%d): %s", resp.StatusCode, sanitizeGoogleErr(b))
	}

	ct := storedMime
	if isWorkspaceDoc {
		ct = exp.Mime
	} else if got := resp.Header.Get("Content-Type"); got != "" && got != "application/octet-stream" {
		ct = got
	}

	return &DownloadStream{
		Body:          resp.Body,
		StatusCode:    resp.StatusCode,
		ContentType:   ct,
		ContentLength: resp.Header.Get("Content-Length"),
		ContentRange:  resp.Header.Get("Content-Range"),
		FileNameExt:   exp.Ext,
		IsExported:    isWorkspaceDoc,
	}, nil
}

func (c *Client) RenameOrTrashFile(ctx context.Context, accessToken, driveFileID string, newName *string, trashed *bool) error {
	payload := map[string]any{}
	if newName != nil {
		payload["name"] = *newName
	}
	if trashed != nil {
		payload["trashed"] = *trashed
	}
	b, _ := json.Marshal(payload)

	u := fmt.Sprintf("%s/files/%s?fields=id", c.DriveAPIBaseURL, url.PathEscape(driveFileID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, u, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return fmt.Errorf("drive update failed (%d): %s", resp.StatusCode, sanitizeGoogleErr(body))
	}
	return nil
}

func (c *Client) DeleteFilePermanently(ctx context.Context, accessToken, driveFileID string) error {
	u := fmt.Sprintf("%s/files/%s", c.DriveAPIBaseURL, url.PathEscape(driveFileID))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return fmt.Errorf("drive delete failed (%d): %s", resp.StatusCode, sanitizeGoogleErr(body))
	}
	return nil
}

// FetchMyDriveRootID resolves the canonical folder ID of the user's "My Drive" root.
func (c *Client) FetchMyDriveRootID(ctx context.Context, accessToken string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.DriveAPIBaseURL+"/files/root?fields=id", nil)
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
		return "", fmt.Errorf("fetch drive root error (%d): %s", resp.StatusCode, sanitizeGoogleErr(body))
	}
	var res struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &res); err != nil || res.ID == "" {
		return "", errors.New("missing root folder id")
	}
	return res.ID, nil
}

// ListOwnedDriveTree performs a metadata-only scan of all non-trashed folders and files
// owned by the user in Google Drive. Zero file bytes are downloaded.
func (c *Client) ListOwnedDriveTree(ctx context.Context, accessToken string) ([]RemoteFolder, []RemoteFile, error) {
	return c.ListOwnedDriveTreeProgress(ctx, accessToken, nil)
}

// ListOwnedDriveTreeProgress performs a metadata-only scan of all non-trashed folders and files,
// invoking onProgress after each page so callers can surface live sync progress.
func (c *Client) ListOwnedDriveTreeProgress(
	ctx context.Context,
	accessToken string,
	onProgress func(foldersFound, filesFound int),
) ([]RemoteFolder, []RemoteFile, error) {
	q := "'me' in owners and trashed = false"
	var folders []RemoteFolder
	var files []RemoteFile
	pageToken := ""

	for {
		v := url.Values{}
		v.Set("q", q)
		v.Set("spaces", "drive")
		v.Set("pageSize", "1000")
		v.Set("fields", "nextPageToken,files(id,name,mimeType,size,md5Checksum,webViewLink,parents,createdTime)")
		if pageToken != "" {
			v.Set("pageToken", pageToken)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.DriveAPIBaseURL+"/files?"+v.Encode(), nil)
		if err != nil {
			return nil, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)

		resp, err := c.HTTPClient.Do(req)
		if err != nil {
			return nil, nil, err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			return nil, nil, fmt.Errorf("drive metadata tree scan failed (%d): %s", resp.StatusCode, sanitizeGoogleErr(body))
		}

		var parsed struct {
			NextPageToken string `json:"nextPageToken"`
			Files         []struct {
				ID          string   `json:"id"`
				Name        string   `json:"name"`
				MimeType    string   `json:"mimeType"`
				Size        string   `json:"size"`
				MD5Checksum string   `json:"md5Checksum"`
				WebViewLink string   `json:"webViewLink"`
				Parents     []string `json:"parents"`
				CreatedTime string   `json:"createdTime"`
			} `json:"files"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, nil, err
		}

		for _, item := range parsed.Files {
			if item.ID == "" || item.Name == "" {
				continue
			}
			if item.MimeType == FolderMimeType {
				folders = append(folders, RemoteFolder{
					ID:          item.ID,
					Name:        item.Name,
					WebViewLink: item.WebViewLink,
					Parents:     item.Parents,
				})
				continue
			}
			sz, _ := strconv.ParseInt(item.Size, 10, 64)
			var created time.Time
			if item.CreatedTime != "" {
				created, _ = time.Parse(time.RFC3339, item.CreatedTime)
			}
			link := item.WebViewLink
			if link == "" {
				link = fmt.Sprintf("https://drive.google.com/file/d/%s/view", url.PathEscape(item.ID))
			}
			files = append(files, RemoteFile{
				ID:          item.ID,
				Name:        item.Name,
				MimeType:    item.MimeType,
				SizeBytes:   sz,
				MD5Checksum: item.MD5Checksum,
				WebViewLink: link,
				Parents:     item.Parents,
				CreatedAt:   created,
			})
		}

		if onProgress != nil {
			onProgress(len(folders), len(files))
		}

		if parsed.NextPageToken == "" {
			break
		}
		pageToken = parsed.NextPageToken
	}

	return folders, files, nil
}

// ListFilesInParents fetches non-trashed files inside any of parentIDs.
func (c *Client) ListFilesInParents(ctx context.Context, accessToken string, parentIDs []string) ([]RemoteFile, error) {
	if len(parentIDs) == 0 {
		return nil, nil
	}
	var parentParts []string
	for _, pid := range parentIDs {
		parentParts = append(parentParts, fmt.Sprintf("'%s' in parents", escapeDriveQuery(pid)))
	}
	q := fmt.Sprintf("(%s) and mimeType != '%s' and trashed = false", strings.Join(parentParts, " or "), FolderMimeType)

	var out []RemoteFile
	pageToken := ""
	for {
		v := url.Values{}
		v.Set("q", q)
		v.Set("spaces", "drive")
		v.Set("pageSize", "500")
		v.Set("fields", "nextPageToken,files(id,name,mimeType,size,md5Checksum,webViewLink,parents)")
		if pageToken != "" {
			v.Set("pageToken", pageToken)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.DriveAPIBaseURL+"/files?"+v.Encode(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)

		resp, err := c.HTTPClient.Do(req)
		if err != nil {
			return nil, err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			return nil, fmt.Errorf("drive list failed (%d): %s", resp.StatusCode, sanitizeGoogleErr(body))
		}

		var parsed struct {
			NextPageToken string `json:"nextPageToken"`
			Files         []struct {
				ID          string   `json:"id"`
				Name        string   `json:"name"`
				MimeType    string   `json:"mimeType"`
				Size        string   `json:"size"`
				MD5Checksum string   `json:"md5Checksum"`
				WebViewLink string   `json:"webViewLink"`
				Parents     []string `json:"parents"`
			} `json:"files"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, err
		}
		for _, f := range parsed.Files {
			if f.ID == "" || f.Name == "" {
				continue
			}
			sz, _ := strconv.ParseInt(f.Size, 10, 64)
			out = append(out, RemoteFile{
				ID:          f.ID,
				Name:        f.Name,
				MimeType:    f.MimeType,
				SizeBytes:   sz,
				MD5Checksum: f.MD5Checksum,
				WebViewLink: f.WebViewLink,
				Parents:     f.Parents,
			})
		}
		if parsed.NextPageToken == "" {
			break
		}
		pageToken = parsed.NextPageToken
	}
	return out, nil
}

func sanitizeGoogleErr(raw []byte) string {
	var structured struct {
		Error struct {
			Message          string `json:"message"`
			ErrorDescription string `json:"error_description"`
		} `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.Unmarshal(raw, &structured); err == nil {
		if structured.Error.Message != "" {
			return structured.Error.Message
		}
		if structured.ErrorDescription != "" {
			return structured.ErrorDescription
		}
	}
	s := strings.TrimSpace(string(raw))
	if len(s) > 240 {
		s = s[:240] + "..."
	}
	return s
}
