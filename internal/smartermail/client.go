package smartermail

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"smartermail-webdav/internal/config"
)

var (
	ErrNotFound      = errors.New("not found")
	ErrAlreadyExists = errors.New("already exists")
	ErrUnauthorized  = errors.New("unauthorized")
	ErrNotConfigured = errors.New("smartermail credentials not configured")
)

var systemFolderNames = map[string]bool{
	"ONLINE_MEETING_FILES": true,
	"PUBLIC_CHAT_FILES":    true,
	"ATTACHED_FILES":       true,
}

var nonIdentifierChars = regexp.MustCompile(`[^0-9a-zA-Z_-]+`)

// Folder represents a SmarterMail file storage folder node.
type Folder struct {
	Name       string     `json:"name"`
	Path       string     `json:"path"`
	Size       int64      `json:"size"`
	Files      []FileItem `json:"files"`
	SubFolders []Folder   `json:"subFolders"`
}

// FileItem represents a SmarterMail file storage entry.
type FileItem struct {
	ID                 string `json:"id"`
	FileName           string `json:"fileName"`
	Size               int64  `json:"size"`
	DateAdded          string `json:"dateAdded"`
	FolderPath         string `json:"folderPath"`
	Type               string `json:"type"`
	Published          bool   `json:"published"`
	PublishedUntil     string `json:"publishedUntil"`
	Password           string `json:"password"`
	PublicDownloadLink string `json:"publicDownloadLink"`
	ShortLink          string `json:"shortLink"`
}

// ModTime parses DateAdded into a UTC time.Time, falling back to now if missing.
func (f FileItem) ModTime() time.Time {
	if f.DateAdded == "" {
		return time.Now().UTC()
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.9999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, f.DateAdded); err == nil {
			return t.UTC()
		}
	}
	return time.Now().UTC()
}

// DiskUsage holds SmarterMail storage quota information.
type DiskUsage struct {
	Allowed         int64 `json:"allowed"`
	Used            int64 `json:"used"`
	FileStorageUsed int64 `json:"fileStorageUsed"`
	MailboxUsed     int64 `json:"mailboxUsed"`
}

// TreeIndex provides O(1) lookup by normalized WebDAV path (e.g. "/", "/docs", "/docs/a.pdf").
type TreeIndex struct {
	RootPath string // Verbatim root folder path reported by SmarterMail (usually "/")
	Folders  map[string]*Folder
	Files    map[string]*FileItem
	Children map[string][]string // Normalized parent dir -> normalized child folder paths
	Fetched  time.Time
}

// Client talks to SmarterMail's /api/v1 and /api/upload endpoints.
type Client struct {
	store        *config.Store
	apiHTTP      *http.Client
	uploadHTTP   *http.Client
	downloadHTTP *http.Client
	clientID     string

	authMu                sync.Mutex
	accessToken           string
	refreshToken          string
	accessTokenExpiration time.Time

	treeMu    sync.RWMutex
	treeCache *TreeIndex

	quotaMu    sync.RWMutex
	quotaCache *DiskUsage
	quotaTime  time.Time

	mkdirMu sync.Mutex
}

// ConnectionTestResult summarizes a SmarterMail connection check for the Admin UI.
type ConnectionTestResult struct {
	Username    string     `json:"username"`
	FolderCount int        `json:"folderCount"`
	FileCount   int        `json:"fileCount"`
	DiskUsage   *DiskUsage `json:"diskUsage,omitempty"`
}

// NewClient creates a SmarterMail API client with separate HTTP clients for API calls,
// chunk uploads, and long-lived streaming downloads.
func NewClient(store *config.Store) *Client {
	cfg := store.Get()
	baseTransport := func() *http.Transport {
		return &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   30 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   20 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
			ExpectContinueTimeout: 5 * time.Second,
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: cfg.InsecureSkipTLS,
			},
		}
	}

	dlTransport := baseTransport()
	dlTransport.ResponseHeaderTimeout = 60 * time.Second

	return &Client{
		store: store,
		apiHTTP: &http.Client{
			Timeout:   cfg.HTTPTimeout,
			Transport: baseTransport(),
		},
		uploadHTTP: &http.Client{
			Timeout:   cfg.UploadTimeout,
			Transport: baseTransport(),
		},
		// No overall timeout on downloadHTTP so multi-GB downloads / video streaming never cut off.
		downloadHTTP: &http.Client{
			Timeout:   0,
			Transport: dlTransport,
		},
		clientID: newUUIDv4(),
	}
}

// ResetSession clears cached auth tokens, directory tree, and disk quota after config changes.
func (c *Client) ResetSession() {
	c.authMu.Lock()
	c.accessToken = ""
	c.refreshToken = ""
	c.accessTokenExpiration = time.Time{}
	c.authMu.Unlock()
	c.InvalidateTree()
	c.InvalidateQuota()
}

// TestConnection validates a candidate Config against SmarterMail without mutating the live Client.
func TestConnection(ctx context.Context, candidate config.Config) (*ConnectionTestResult, error) {
	candidate.Normalize()
	if !candidate.IsConfigured() {
		return nil, ErrNotConfigured
	}
	tmp := NewClient(config.NewStore(candidate))
	if _, err := tmp.EnsureAuthenticated(ctx); err != nil {
		return nil, err
	}
	tree, err := tmp.GetTree(ctx, true)
	if err != nil {
		return nil, err
	}
	du, _ := tmp.GetDiskUsage(ctx)
	return &ConnectionTestResult{
		Username:    candidate.SmarterMailUsername,
		FolderCount: len(tree.Folders),
		FileCount:   len(tree.Files),
		DiskUsage:   du,
	}, nil
}

type apiResponse struct {
	Success    bool   `json:"success"`
	ResultCode int    `json:"resultCode"`
	Message    string `json:"message"`
}

type authResponse struct {
	apiResponse
	AccessToken           string `json:"accessToken"`
	RefreshToken          string `json:"refreshToken"`
	AccessTokenExpiration string `json:"accessTokenExpiration"`
}

// EnsureAuthenticated ensures a valid access token is available.
func (c *Client) EnsureAuthenticated(ctx context.Context) (string, error) {
	cfg := c.store.Get()
	if !cfg.IsConfigured() {
		return "", ErrNotConfigured
	}

	c.authMu.Lock()
	defer c.authMu.Unlock()

	if c.accessToken != "" && time.Now().Add(60*time.Second).Before(c.accessTokenExpiration) {
		return c.accessToken, nil
	}
	if c.refreshToken != "" {
		if err := c.refreshLocked(ctx, cfg); err == nil {
			return c.accessToken, nil
		} else if cfg.Debug {
			log.Printf("[smartermail] token refresh failed (%v), falling back to full login", err)
		}
	}
	if err := c.loginLocked(ctx, cfg); err != nil {
		return "", err
	}
	return c.accessToken, nil
}

// forceReauth refreshes or re-logs in if the token hasn't already been rotated by another goroutine.
func (c *Client) forceReauth(ctx context.Context, failedToken string) (string, error) {
	cfg := c.store.Get()
	if !cfg.IsConfigured() {
		return "", ErrNotConfigured
	}

	c.authMu.Lock()
	defer c.authMu.Unlock()

	if c.accessToken != "" && c.accessToken != failedToken && time.Now().Add(30*time.Second).Before(c.accessTokenExpiration) {
		return c.accessToken, nil
	}
	if c.refreshToken != "" {
		if err := c.refreshLocked(ctx, cfg); err == nil {
			return c.accessToken, nil
		}
	}
	if err := c.loginLocked(ctx, cfg); err != nil {
		return "", err
	}
	return c.accessToken, nil
}

func (c *Client) loginLocked(ctx context.Context, cfg config.Config) error {
	payload := map[string]any{
		"username":      cfg.SmarterMailUsername,
		"password":      cfg.SmarterMailPassword,
		"twoFactorCode": "",
		"clientId":      c.clientID,
	}
	var resp authResponse
	if err := c.doJSONNoAuth(ctx, cfg.SmarterMailURL, http.MethodPost, "/api/v1/auth/authenticate-user", payload, &resp); err != nil {
		return fmt.Errorf("smartermail login failed: %w", err)
	}
	if resp.AccessToken == "" {
		msg := resp.Message
		if msg == "" {
			msg = "empty accessToken returned"
		}
		return fmt.Errorf("smartermail login rejected: %s", msg)
	}
	c.accessToken = resp.AccessToken
	c.refreshToken = resp.RefreshToken
	c.accessTokenExpiration = parseExpiration(resp.AccessTokenExpiration)
	if cfg.Debug {
		log.Printf("[smartermail] logged in as %s (expires %s)", cfg.SmarterMailUsername, c.accessTokenExpiration.Format(time.RFC3339))
	}
	return nil
}

func (c *Client) refreshLocked(ctx context.Context, cfg config.Config) error {
	payload := map[string]any{
		"token":            c.refreshToken,
		"isWebmailRefresh": true,
	}
	var resp authResponse
	if err := c.doJSONNoAuth(ctx, cfg.SmarterMailURL, http.MethodPost, "/api/v1/auth/refresh-token", payload, &resp); err != nil {
		return err
	}
	if resp.AccessToken == "" {
		return fmt.Errorf("empty accessToken from refresh-token")
	}
	c.accessToken = resp.AccessToken
	if resp.RefreshToken != "" {
		c.refreshToken = resp.RefreshToken
	}
	c.accessTokenExpiration = parseExpiration(resp.AccessTokenExpiration)
	if cfg.Debug {
		log.Printf("[smartermail] refreshed token (expires %s)", c.accessTokenExpiration.Format(time.RFC3339))
	}
	return nil
}

func (c *Client) doJSONNoAuth(ctx context.Context, baseURL, method, endpoint string, reqBody any, out any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+endpoint, bodyReader)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	res, err := c.apiHTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(res.Body, 16*1024*1024))
	if err != nil {
		return err
	}
	if res.StatusCode == http.StatusUnauthorized {
		return ErrUnauthorized
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode %s response: %w (body=%s)", endpoint, err, truncate(string(raw), 300))
		}
	}
	return nil
}

func (c *Client) doJSON(ctx context.Context, method, endpoint string, reqBody any, out any) error {
	var rawReq []byte
	if reqBody != nil {
		var err error
		rawReq, err = json.Marshal(reqBody)
		if err != nil {
			return err
		}
	}

	cfg := c.store.Get()
	token, err := c.EnsureAuthenticated(ctx)
	if err != nil {
		return err
	}

	for attempt := 0; attempt < 2; attempt++ {
		var bodyReader io.Reader
		if rawReq != nil {
			bodyReader = bytes.NewReader(rawReq)
		}
		req, err := http.NewRequestWithContext(ctx, method, cfg.SmarterMailURL+endpoint, bodyReader)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		if rawReq != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		res, err := c.apiHTTP.Do(req)
		if err != nil {
			return err
		}
		raw, readErr := io.ReadAll(io.LimitReader(res.Body, 32*1024*1024))
		res.Body.Close()
		if readErr != nil {
			return readErr
		}

		if res.StatusCode == http.StatusUnauthorized && attempt == 0 {
			token, err = c.forceReauth(ctx, token)
			if err != nil {
				return err
			}
			continue
		}
		if res.StatusCode == http.StatusNotFound {
			return ErrNotFound
		}
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			var apiErr apiResponse
			if json.Unmarshal(raw, &apiErr) == nil && apiErr.Message != "" {
				if apiErr.Message == "FOLDER_ALREADY_EXISTS" {
					return ErrAlreadyExists
				}
				return fmt.Errorf("HTTP %d (%s)", res.StatusCode, apiErr.Message)
			}
			return fmt.Errorf("HTTP %d: %s", res.StatusCode, truncate(strings.TrimSpace(string(raw)), 300))
		}
		if out != nil && len(raw) > 0 {
			if err := json.Unmarshal(raw, out); err != nil {
				return fmt.Errorf("decode %s response: %w (body=%s)", endpoint, err, truncate(string(raw), 300))
			}
		}
		return nil
	}
	return ErrUnauthorized
}

// InvalidateTree clears the cached directory tree so the next lookup hits SmarterMail.
func (c *Client) InvalidateTree() {
	c.treeMu.Lock()
	c.treeCache = nil
	c.treeMu.Unlock()
}

// InvalidateQuota clears the cached disk usage summary.
func (c *Client) InvalidateQuota() {
	c.quotaMu.Lock()
	c.quotaCache = nil
	c.quotaMu.Unlock()
}

// GetTree returns a cached or freshly fetched TreeIndex of the user's SmarterMail File Storage.
func (c *Client) GetTree(ctx context.Context, forceRefresh bool) (*TreeIndex, error) {
	cfg := c.store.Get()
	if !forceRefresh && cfg.CacheTTL > 0 {
		c.treeMu.RLock()
		cached := c.treeCache
		c.treeMu.RUnlock()
		if cached != nil && time.Since(cached.Fetched) < cfg.CacheTTL {
			return cached, nil
		}
	}

	var resp struct {
		apiResponse
		Folder Folder `json:"folder"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/filestorage/folders", nil, &resp); err != nil {
		return nil, fmt.Errorf("list folders: %w", err)
	}

	idx := buildTreeIndex(&resp.Folder, cfg.HideSystemFolders)
	c.treeMu.Lock()
	c.treeCache = idx
	c.treeMu.Unlock()
	return idx, nil
}

func buildTreeIndex(root *Folder, hideSystem bool) *TreeIndex {
	rootPath := root.Path
	if rootPath == "" {
		rootPath = "/"
	}
	idx := &TreeIndex{
		RootPath: rootPath,
		Folders:  make(map[string]*Folder),
		Files:    make(map[string]*FileItem),
		Children: make(map[string][]string),
		Fetched:  time.Now(),
	}

	var walk func(f *Folder, davPath string, isRoot bool)
	walk = func(f *Folder, davPath string, isRoot bool) {
		node := *f
		if node.Path == "" && isRoot {
			node.Path = rootPath
		}
		idx.Folders[davPath] = &node

		for i := range node.Files {
			fi := node.Files[i]
			if fi.FileName == "" {
				continue
			}
			if fi.FolderPath == "" {
				fi.FolderPath = node.Path
			}
			fileDAVPath := joinDAVPath(davPath, fi.FileName)
			idx.Files[fileDAVPath] = &fi
		}

		for i := range f.SubFolders {
			sub := &f.SubFolders[i]
			if isRoot && hideSystem && isSystemFolder(sub) {
				continue
			}
			name := sub.Name
			if name == "" {
				name = path.Base(strings.TrimRight(sub.Path, "/"))
			}
			if name == "" || name == "." || name == "/" {
				continue
			}
			childDAVPath := joinDAVPath(davPath, name)
			idx.Children[davPath] = append(idx.Children[davPath], childDAVPath)
			walk(sub, childDAVPath, false)
		}
	}

	walk(root, "/", true)
	return idx
}

func isSystemFolder(f *Folder) bool {
	if systemFolderNames[f.Name] {
		return true
	}
	if strings.Contains(f.Path, "86bc2a5f-89d8-4e76-a3e8-c53cbebe565d") ||
		strings.Contains(f.Path, "PUBLIC_CHAT_FILES") ||
		strings.Contains(f.Path, "ONLINE_MEETING_FILES") ||
		strings.Contains(f.Path, "ATTACHED_FILES") {
		return true
	}
	return false
}

// GetDiskUsage returns cached or fresh disk usage quota information.
func (c *Client) GetDiskUsage(ctx context.Context) (*DiskUsage, error) {
	cfg := c.store.Get()
	if cfg.QuotaCacheTTL > 0 {
		c.quotaMu.RLock()
		cached := c.quotaCache
		ts := c.quotaTime
		c.quotaMu.RUnlock()
		if cached != nil && time.Since(ts) < cfg.QuotaCacheTTL {
			cp := *cached
			return &cp, nil
		}
	}

	var resp struct {
		apiResponse
		DiskUsage DiskUsage `json:"diskUsage"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/filestorage/disk-usage-summary", nil, &resp); err != nil {
		return nil, fmt.Errorf("disk-usage-summary: %w", err)
	}

	c.quotaMu.Lock()
	du := resp.DiskUsage
	c.quotaCache = &du
	c.quotaTime = time.Now()
	c.quotaMu.Unlock()
	return &du, nil
}

// CreateFolder creates a folder under parentServerPath (verbatim path from SmarterMail).
func (c *Client) CreateFolder(ctx context.Context, parentServerPath, name string) error {
	payload := map[string]string{
		"folder":       name,
		"parentFolder": parentServerPath,
	}
	var resp struct {
		apiResponse
		Folder Folder `json:"folder"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/filestorage/folder-put", payload, &resp); err != nil {
		return err
	}
	c.InvalidateTree()
	return nil
}

// DeleteFolder deletes a folder identified by its verbatim SmarterMail path.
func (c *Client) DeleteFolder(ctx context.Context, serverPath string) error {
	payload := map[string]string{
		"folder":       serverPath,
		"parentFolder": "",
	}
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/filestorage/delete-folder", payload, nil); err != nil {
		return err
	}
	c.InvalidateTree()
	c.InvalidateQuota()
	return nil
}

// RenameOrMoveFolder renames and/or moves a folder via /api/v1/filestorage/folder-patch.
func (c *Client) RenameOrMoveFolder(ctx context.Context, oldServerPath, newName, newParentServerPath string) error {
	payload := map[string]string{
		"folder":        oldServerPath,
		"newFolderName": newName,
	}
	if newParentServerPath != "" {
		payload["parentFolder"] = ""
		payload["newParentFolder"] = newParentServerPath
	}
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/filestorage/folder-patch", payload, nil); err != nil {
		return err
	}
	c.InvalidateTree()
	return nil
}

// DeleteFiles deletes one or more files by their SmarterMail IDs.
func (c *Client) DeleteFiles(ctx context.Context, fileIDs []string) error {
	if len(fileIDs) == 0 {
		return nil
	}
	payload := map[string]any{
		"fileIDs": fileIDs,
	}
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/filestorage/delete-files", payload, nil); err != nil {
		return err
	}
	c.InvalidateTree()
	c.InvalidateQuota()
	return nil
}

// MoveFiles moves one or more files into targetServerFolderPath.
func (c *Client) MoveFiles(ctx context.Context, fileIDs []string, targetServerFolderPath string) error {
	if len(fileIDs) == 0 {
		return nil
	}
	payload := map[string]any{
		"fileIDs":   fileIDs,
		"newFolder": targetServerFolderPath,
	}
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/filestorage/move-files", payload, nil); err != nil {
		return err
	}
	c.InvalidateTree()
	return nil
}

// RenameFile renames a file via /api/v1/filestorage/{id}/edit while preserving metadata.
func (c *Client) RenameFile(ctx context.Context, file *FileItem, newFileName string) error {
	publishedUntil := file.PublishedUntil
	if publishedUntil == "" {
		publishedUntil = "1000-01-01T00:00:00.000Z"
	}
	payload := map[string]any{
		"id":                 file.ID,
		"newFileName":        newFileName,
		"dateAdded":          file.DateAdded,
		"password":           file.Password,
		"publicDownloadLink": file.PublicDownloadLink,
		"published":          file.Published,
		"publishedUntil":     publishedUntil,
		"size":               file.Size,
		"type":               file.Type,
		"shortLink":          file.ShortLink,
	}
	endpoint := fmt.Sprintf("/api/v1/filestorage/%s/edit", url.PathEscape(file.ID))
	if err := c.doJSON(ctx, http.MethodPost, endpoint, payload, nil); err != nil {
		return err
	}
	c.InvalidateTree()
	return nil
}

// DownloadFile opens a streaming GET to /api/v1/filestorage/{id}/download, forwarding optional Range header.
// Caller MUST close resp.Body when err == nil.
func (c *Client) DownloadFile(ctx context.Context, fileID string, rangeHeader string) (*http.Response, error) {
	cfg := c.store.Get()
	token, err := c.EnsureAuthenticated(ctx)
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("%s/api/v1/filestorage/%s/download", cfg.SmarterMailURL, url.PathEscape(fileID))

	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if rangeHeader != "" {
			req.Header.Set("Range", rangeHeader)
		}

		res, err := c.downloadHTTP.Do(req)
		if err != nil {
			return nil, err
		}
		if res.StatusCode == http.StatusUnauthorized && attempt == 0 {
			io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
			res.Body.Close()
			token, err = c.forceReauth(ctx, token)
			if err != nil {
				return nil, err
			}
			continue
		}
		if res.StatusCode == http.StatusNotFound {
			io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
			res.Body.Close()
			return nil, ErrNotFound
		}
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			body, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
			res.Body.Close()
			return nil, fmt.Errorf("download HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(body)))
		}
		return res, nil
	}
	return nil, ErrUnauthorized
}

// ComputeResumableChunks computes the exact chunk sizes expected by SmarterMail's Resumable.js
// implementation (forceChunkSize=false: totalChunks = max(floor(totalSize/chunkSize), 1),
// where the final chunk absorbs the trailing remainder < chunkSize).
func ComputeResumableChunks(totalSize, chunkSize int64) []int64 {
	if totalSize <= 0 {
		return nil
	}
	if chunkSize <= 0 {
		chunkSize = config.DefaultChunkSize
	}
	totalChunks := totalSize / chunkSize
	if totalChunks < 1 {
		totalChunks = 1
	}
	sizes := make([]int64, totalChunks)
	for i := int64(0); i < totalChunks; i++ {
		start := i * chunkSize
		end := (i + 1) * chunkSize
		if end > totalSize {
			end = totalSize
		}
		if totalSize-end < chunkSize {
			end = totalSize
		}
		sizes[i] = end - start
	}
	return sizes
}

// GetFolder fetches a single folder's contents via /api/v1/filestorage/folder.
func (c *Client) GetFolder(ctx context.Context, serverFolderPath string) (*Folder, error) {
	payload := map[string]string{
		"folder": serverFolderPath,
	}
	var resp struct {
		apiResponse
		Folder Folder `json:"folder"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/filestorage/folder", payload, &resp); err != nil {
		return nil, err
	}
	return &resp.Folder, nil
}

// EnsureFolderPath ensures all directories along davDirPath (e.g. "/backups/2027/jan")
// exist in SmarterMail and returns the verbatim SmarterMail server folder path.
func (c *Client) EnsureFolderPath(ctx context.Context, davDirPath string) (string, error) {
	clean := path.Clean("/" + strings.TrimSpace(davDirPath))
	tree, err := c.GetTree(ctx, false)
	if err != nil {
		return "", err
	}
	if folder, ok := tree.Folders[clean]; ok {
		return folder.Path, nil
	}

	c.mkdirMu.Lock()
	defer c.mkdirMu.Unlock()

	// Re-check with fresh tree under lock to avoid redundant creates across concurrent uploads.
	tree, err = c.GetTree(ctx, true)
	if err != nil {
		return "", err
	}
	if folder, ok := tree.Folders[clean]; ok {
		return folder.Path, nil
	}

	parts := strings.Split(strings.Trim(clean, "/"), "/")
	curDAV := "/"
	curServer := tree.RootPath
	if curServer == "" {
		curServer = "/"
	}

	for _, seg := range parts {
		if seg == "" {
			continue
		}
		nextDAV := joinDAVPath(curDAV, seg)
		if existing, ok := tree.Folders[nextDAV]; ok {
			curDAV = nextDAV
			curServer = existing.Path
			continue
		}
		if err := c.CreateFolder(ctx, curServer, seg); err != nil && !errors.Is(err, ErrAlreadyExists) {
			return "", fmt.Errorf("create folder %q under %q: %w", seg, curServer, err)
		}
		tree, err = c.GetTree(ctx, true)
		if err != nil {
			return "", err
		}
		created, ok := tree.Folders[nextDAV]
		if !ok {
			return "", fmt.Errorf("folder %q not found after creation", nextDAV)
		}
		curDAV = nextDAV
		curServer = created.Path
	}
	return curServer, nil
}

// UploadStream streams a file of known totalSize (>0) to SmarterMail's /api/upload endpoint
// in exact Resumable.js chunks. Chunks 1..N-1 upload concurrently using up to UploadConcurrency
// workers (bounded RAM, zero disk), and the final chunk N uploads only after all prior chunks
// succeed so SmarterMail's server-side merge has zero race conditions.
func (c *Client) UploadStream(ctx context.Context, serverFolderPath, fileName, contentType string, totalSize int64, r io.Reader) error {
	if totalSize <= 0 {
		return fmt.Errorf("upload requires totalSize > 0")
	}
	if contentType == "" {
		contentType = mime.TypeByExtension(filepath.Ext(fileName))
		if contentType == "" {
			contentType = "application/octet-stream"
		}
	}

	cfg := c.store.Get()
	chunkSize := cfg.ChunkSize
	chunkSizes := ComputeResumableChunks(totalSize, chunkSize)
	totalChunks := len(chunkSizes)
	identifier := makeResumableIdentifier(totalSize, fileName)

	contextDataBytes, err := json.Marshal(map[string]string{
		"folder": serverFolderPath,
	})
	if err != nil {
		return err
	}
	contextData := string(contextDataBytes)

	makeParams := func(chunkNum int, data []byte) chunkParams {
		return chunkParams{
			ChunkNumber:      chunkNum,
			ChunkSize:        chunkSize,
			CurrentChunkSize: int64(len(data)),
			TotalSize:        totalSize,
			TotalChunks:      totalChunks,
			ContentType:      contentType,
			Identifier:       identifier,
			FileName:         fileName,
			RelativePath:     fileName,
			ContextData:      contextData,
			Data:             data,
		}
	}

	concurrency := cfg.UploadConcurrency
	if concurrency < 1 {
		concurrency = 1
	}

	var finalResp []byte

	if totalChunks == 1 || concurrency == 1 {
		// Sequential path: single reusable buffer.
		maxBuf := chunkSize
		if last := chunkSizes[totalChunks-1]; last > maxBuf {
			maxBuf = last
		}
		buf := make([]byte, maxBuf)
		for i, sz := range chunkSizes {
			chunkNum := i + 1
			chunkData := buf[:sz]
			if _, err := io.ReadFull(r, chunkData); err != nil {
				return fmt.Errorf("read chunk %d/%d (%d bytes): %w", chunkNum, totalChunks, sz, err)
			}
			respBytes, err := c.uploadChunkWithRetry(ctx, makeParams(chunkNum, chunkData))
			if err != nil {
				return fmt.Errorf("upload chunk %d/%d of %q: %w", chunkNum, totalChunks, fileName, err)
			}
			if chunkNum == totalChunks {
				finalResp = respBytes
			}
		}
	} else {
		// Parallel path: stream chunks 1..N-1 through a bounded worker pool, then upload final chunk N.
		workers := concurrency
		if workers > totalChunks-1 {
			workers = totalChunks - 1
		}

		type chunkJob struct {
			num int
			buf []byte
		}

		uploadCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		// Bounded buffer pool keeps total RAM strictly capped at workers * chunkSize.
		bufPool := make(chan []byte, workers)
		for i := 0; i < workers; i++ {
			bufPool <- make([]byte, chunkSize)
		}
		jobs := make(chan chunkJob)

		var (
			wg       sync.WaitGroup
			errOnce  sync.Once
			firstErr error
		)
		setErr := func(err error) {
			if err != nil {
				errOnce.Do(func() {
					firstErr = err
					cancel()
				})
			}
		}

		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for job := range jobs {
					_, err := c.uploadChunkWithRetry(uploadCtx, makeParams(job.num, job.buf))
					bufPool <- job.buf[:cap(job.buf)]
					if err != nil {
						setErr(fmt.Errorf("upload chunk %d/%d of %q: %w", job.num, totalChunks, fileName, err))
					}
				}
			}()
		}

		// Dispatch chunks 1 .. totalChunks-1
		for i := 0; i < totalChunks-1; i++ {
			var b []byte
			select {
			case <-uploadCtx.Done():
				break
			case b = <-bufPool:
			}
			if b == nil {
				break
			}
			sz := chunkSizes[i]
			chunkData := b[:sz]
			if _, err := io.ReadFull(r, chunkData); err != nil {
				bufPool <- b[:cap(b)]
				setErr(fmt.Errorf("read chunk %d/%d (%d bytes): %w", i+1, totalChunks, sz, err))
				break
			}
			select {
			case <-uploadCtx.Done():
				bufPool <- b[:cap(b)]
			case jobs <- chunkJob{num: i + 1, buf: chunkData}:
			}
		}

		close(jobs)
		wg.Wait()
		if firstErr != nil {
			return firstErr
		}

		// All chunks 1..N-1 are safely stored on SmarterMail; now send final chunk N to trigger merge.
		lastSz := chunkSizes[totalChunks-1]
		lastBuf := make([]byte, lastSz)
		if _, err := io.ReadFull(r, lastBuf); err != nil {
			return fmt.Errorf("read chunk %d/%d (%d bytes): %w", totalChunks, totalChunks, lastSz, err)
		}
		var err error
		finalResp, err = c.uploadChunkWithRetry(ctx, makeParams(totalChunks, lastBuf))
		if err != nil {
			return fmt.Errorf("upload chunk %d/%d of %q: %w", totalChunks, totalChunks, fileName, err)
		}
	}

	c.InvalidateTree()
	c.InvalidateQuota()

	if cfg.Debug {
		log.Printf("[smartermail] final chunk response for %q (%d bytes): %s", fileName, totalSize, truncate(strings.TrimSpace(string(finalResp)), 300))
	}

	if cfg.VerifyUpload {
		// SmarterMail's /api/upload often returns the merged FileItem JSON directly on the final chunk.
		if len(finalResp) > 0 {
			var uploaded FileItem
			if json.Unmarshal(finalResp, &uploaded) == nil && uploaded.ID != "" {
				if uploaded.Size == totalSize {
					if cfg.Debug {
						log.Printf("[smartermail] verified %q directly from /api/upload response (id=%s size=%d folder=%q)",
							uploaded.FileName, uploaded.ID, uploaded.Size, uploaded.FolderPath)
					}
					return nil
				}
				return fmt.Errorf("upload verification failed for %q: expected %d bytes, /api/upload returned %d bytes (resp=%s)",
					fileName, totalSize, uploaded.Size, truncate(strings.TrimSpace(string(finalResp)), 300))
			}
		}
		if err := c.verifyUploadedFile(ctx, serverFolderPath, fileName, totalSize, finalResp); err != nil {
			return err
		}
	}
	return nil
}

// verifyUploadedFile queries SmarterMail after the final chunk completes to confirm
// the merged file exists and its remote size exactly matches totalSize.
func (c *Client) verifyUploadedFile(ctx context.Context, serverFolderPath, fileName string, expectedSize int64, finalResp []byte) error {
	delays := []time.Duration{0, 1 * time.Second, 2 * time.Second, 4 * time.Second}
	var lastObservedSize int64 = -1
	var found bool
	var misplacedPath string

	checkFiles := func(files []FileItem) (matched bool) {
		for _, fi := range files {
			if strings.EqualFold(fi.FileName, fileName) {
				found = true
				lastObservedSize = fi.Size
				if fi.Size == expectedSize {
					return true
				}
			}
		}
		return false
	}

	for attempt, d := range delays {
		if d > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
			}
		}

		found = false
		lastObservedSize = -1
		misplacedPath = ""

		// 1. Targeted single-folder lookup
		if folder, err := c.GetFolder(ctx, serverFolderPath); err == nil && folder != nil {
			if checkFiles(folder.Files) {
				if c.store.Get().Debug {
					log.Printf("[smartermail] verified %q in %q (%d bytes)", fileName, serverFolderPath, expectedSize)
				}
				return nil
			}
		}

		// 2. Always fall back to full tree refresh if not matched in GetFolder
		tree, err := c.GetTree(ctx, true)
		if err != nil {
			if attempt == len(delays)-1 && !found {
				return fmt.Errorf("verify upload %q failed to refresh folder list: %w (uploadResp=%s)",
					fileName, err, truncate(strings.TrimSpace(string(finalResp)), 200))
			}
			continue
		}
		for _, f := range tree.Folders {
			if normalizeServerPath(f.Path) == normalizeServerPath(serverFolderPath) {
				if checkFiles(f.Files) {
					if c.store.Get().Debug {
						log.Printf("[smartermail] verified %q via folder tree in %q (%d bytes)", fileName, serverFolderPath, expectedSize)
					}
					return nil
				}
			}
		}
		// Check if SmarterMail placed the file in another folder (diagnostic clue)
		if !found {
			for davPath, fi := range tree.Files {
				if strings.EqualFold(fi.FileName, fileName) {
					misplacedPath = davPath
					lastObservedSize = fi.Size
					break
				}
			}
		}
	}

	respSnippet := truncate(strings.TrimSpace(string(finalResp)), 200)
	if misplacedPath != "" {
		return fmt.Errorf("upload verification failed for %q: expected in %q but found at %q (%d bytes; uploadResp=%s)",
			fileName, serverFolderPath, misplacedPath, lastObservedSize, respSnippet)
	}
	if !found {
		return fmt.Errorf("upload verification failed for %q in %q: file not found on SmarterMail after upload (uploadResp=%s)",
			fileName, serverFolderPath, respSnippet)
	}
	return fmt.Errorf("upload verification failed for %q: expected %d bytes, SmarterMail reports %d bytes (uploadResp=%s)",
		fileName, expectedSize, lastObservedSize, respSnippet)
}

func normalizeServerPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || p == "/" {
		return "/"
	}
	return "/" + strings.Trim(p, "/") + "/"
}

type chunkParams struct {
	ChunkNumber      int
	ChunkSize        int64
	CurrentChunkSize int64
	TotalSize        int64
	TotalChunks      int
	ContentType      string
	Identifier       string
	FileName         string
	RelativePath     string
	ContextData      string
	Data             []byte
}

func (c *Client) uploadChunkWithRetry(ctx context.Context, p chunkParams) ([]byte, error) {
	cfg := c.store.Get()
	var lastErr error
	maxAttempts := cfg.UploadMaxRetries + 1
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(1<<min(attempt-1, 4)) * time.Second
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
		}

		respBytes, err, permanent := c.uploadSingleChunk(ctx, p)
		if err == nil {
			return respBytes, nil
		}
		lastErr = err
		if permanent || ctx.Err() != nil {
			return nil, err
		}
		if cfg.Debug {
			log.Printf("[smartermail] chunk %d/%d retry %d/%d after error: %v", p.ChunkNumber, p.TotalChunks, attempt+1, maxAttempts-1, err)
		}
	}
	return nil, lastErr
}

func (c *Client) uploadSingleChunk(ctx context.Context, p chunkParams) (respBody []byte, err error, permanent bool) {
	cfg := c.store.Get()
	token, err := c.EnsureAuthenticated(ctx)
	if err != nil {
		return nil, err, false
	}

	for authAttempt := 0; authAttempt < 2; authAttempt++ {
		var body bytes.Buffer
		body.Grow(len(p.Data) + 2048)
		mw := multipart.NewWriter(&body)

		fields := [][2]string{
			{"resumableChunkNumber", strconv.Itoa(p.ChunkNumber)},
			{"resumableChunkSize", strconv.FormatInt(p.ChunkSize, 10)},
			{"resumableCurrentChunkSize", strconv.FormatInt(p.CurrentChunkSize, 10)},
			{"resumableTotalSize", strconv.FormatInt(p.TotalSize, 10)},
			{"resumableType", p.ContentType},
			{"resumableIdentifier", p.Identifier},
			{"resumableFilename", p.FileName},
			{"resumableRelativePath", p.RelativePath},
			{"resumableTotalChunks", strconv.Itoa(p.TotalChunks)},
			{"context", "file-storage"},
			{"contextData", p.ContextData},
		}
		for _, kv := range fields {
			if err := mw.WriteField(kv[0], kv[1]); err != nil {
				return nil, err, true
			}
		}

		// Use "blob" as the multipart part filename (matching browser Resumable.js FormData.append("file", blob))
		// so non-ASCII UTF-8 filenames in resumableFilename never break Content-Disposition parsing.
		fw, err := mw.CreateFormFile("file", "blob")
		if err != nil {
			return nil, err, true
		}
		if _, err := fw.Write(p.Data); err != nil {
			return nil, err, true
		}
		if err := mw.Close(); err != nil {
			return nil, err, true
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.SmarterMailURL+"/api/upload", &body)
		if err != nil {
			return nil, err, true
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", mw.FormDataContentType())

		res, err := c.uploadHTTP.Do(req)
		if err != nil {
			return nil, err, false
		}
		respBytes, _ := io.ReadAll(io.LimitReader(res.Body, 8192))
		res.Body.Close()

		if res.StatusCode == http.StatusUnauthorized && authAttempt == 0 {
			token, err = c.forceReauth(ctx, token)
			if err != nil {
				return nil, err, false
			}
			continue
		}
		if res.StatusCode >= 200 && res.StatusCode < 300 {
			// Check for application-level failure returned inside a 200 JSON body
			if len(respBytes) > 0 {
				var check struct {
					Success *bool  `json:"success"`
					Message string `json:"message"`
				}
				if json.Unmarshal(respBytes, &check) == nil && check.Success != nil && !*check.Success {
					msg := check.Message
					if msg == "" {
						msg = truncate(strings.TrimSpace(string(respBytes)), 200)
					}
					return nil, fmt.Errorf("SmarterMail rejected upload: %s", msg), true
				}
			}
			return respBytes, nil, false
		}

		// Permanent errors per Resumable.js defaults: 400, 401, 403, 404, 415, 500, 501
		isPerm := res.StatusCode == 400 || res.StatusCode == 401 || res.StatusCode == 403 ||
			res.StatusCode == 404 || res.StatusCode == 413 || res.StatusCode == 415 || res.StatusCode == 501
		return nil, fmt.Errorf("HTTP %d: %s", res.StatusCode, truncate(strings.TrimSpace(string(respBytes)), 300)), isPerm
	}
	return nil, ErrUnauthorized, true
}

func makeResumableIdentifier(totalSize int64, fileName string) string {
	clean := nonIdentifierChars.ReplaceAllString(fileName, "")
	if clean == "" {
		clean = "file"
	}
	if len(clean) > 64 {
		clean = clean[:64]
	}
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("%d-%s-%s", totalSize, clean, hex.EncodeToString(rnd[:]))
}

func parseExpiration(raw string) time.Time {
	if raw != "" {
		layouts := []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02T15:04:05.9999999Z07:00",
			"2006-01-02T15:04:05",
		}
		for _, layout := range layouts {
			if t, err := time.Parse(layout, raw); err == nil {
				return t.UTC()
			}
		}
	}
	// Fallback conservative lifetime (20 minutes) if header/field omitted
	return time.Now().UTC().Add(20 * time.Minute)
}

func joinDAVPath(dir, elem string) string {
	if dir == "" || dir == "/" {
		return "/" + elem
	}
	return strings.TrimRight(dir, "/") + "/" + elem
}

func newUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
