package webdav

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"smartermail-webdav/internal/config"
	"smartermail-webdav/internal/smartermail"
)

// Backend abstracts the SmarterMail client for testability.
type Backend interface {
	EnsureAuthenticated(ctx context.Context) (string, error)
	GetTree(ctx context.Context, forceRefresh bool) (*smartermail.TreeIndex, error)
	GetDiskUsage(ctx context.Context) (*smartermail.DiskUsage, error)
	CreateFolder(ctx context.Context, parentServerPath, name string) error
	DeleteFolder(ctx context.Context, serverPath string) error
	RenameOrMoveFolder(ctx context.Context, oldServerPath, newName, newParentServerPath string) error
	DeleteFiles(ctx context.Context, fileIDs []string) error
	MoveFiles(ctx context.Context, fileIDs []string, targetServerFolderPath string) error
	RenameFile(ctx context.Context, file *smartermail.FileItem, newFileName string) error
	DownloadFile(ctx context.Context, fileID string, rangeHeader string) (*http.Response, error)
	UploadStream(ctx context.Context, serverFolderPath, fileName, contentType string, totalSize int64, r io.Reader) error
	InvalidateTree()
}

type placeholderFile struct {
	ModTime     time.Time
	ContentType string
}

// Handler implements an RFC 4918 WebDAV HTTP handler backed by SmarterMail File Storage.
type Handler struct {
	store   *config.Store
	backend Backend

	phMu         sync.RWMutex
	placeholders map[string]placeholderFile
}

// NewHandler creates a WebDAV handler.
func NewHandler(store *config.Store, backend Backend) *Handler {
	return &Handler{
		store:        store,
		backend:      backend,
		placeholders: make(map[string]placeholderFile),
	}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte("ok\n"))
		}
		return
	}

	cfg := h.store.Get()

	// Friendly browser landing: if not configured yet and a browser visits "/", redirect to /_admin.
	if !cfg.IsConfigured() && r.Method == http.MethodGet && r.URL.Path == "/" &&
		strings.Contains(r.Header.Get("Accept"), "text/html") {
		http.Redirect(w, r, "/_admin", http.StatusFound)
		return
	}

	if !h.checkAuth(r, cfg) {
		w.Header().Set("WWW-Authenticate", `Basic realm="SmarterMail WebDAV"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	if cfg.ReadOnly && isWriteMethod(r.Method) {
		http.Error(w, "Read-only WebDAV server", http.StatusForbidden)
		return
	}

	cleanPath, ok := normalizeDAVPath(r.URL.Path)
	if !ok {
		http.Error(w, "Invalid path", http.StatusBadRequest)
		return
	}

	if cfg.Debug {
		log.Printf("[webdav] %s %s (len=%d depth=%s)", r.Method, cleanPath, r.ContentLength, r.Header.Get("Depth"))
	}

	if r.Method == http.MethodOptions {
		h.handleOptions(w, cfg)
		return
	}

	if !cfg.IsConfigured() {
		http.Error(w, "SmarterMail credentials not configured yet. Open /_admin to configure.", http.StatusServiceUnavailable)
		return
	}

	switch r.Method {
	case "PROPFIND":
		h.handlePropfind(w, r, cleanPath)
	case http.MethodGet, http.MethodHead:
		h.handleGetHead(w, r, cleanPath)
	case http.MethodPut:
		h.handlePut(w, r, cleanPath)
	case "MKCOL":
		h.handleMkcol(w, r, cleanPath)
	case http.MethodDelete:
		h.handleDelete(w, r, cleanPath)
	case "MOVE":
		h.handleMove(w, r, cleanPath)
	case "COPY":
		h.handleCopy(w, r, cleanPath)
	case "LOCK":
		h.handleLock(w, r, cleanPath)
	case "UNLOCK":
		w.WriteHeader(http.StatusNoContent)
	case "PROPPATCH":
		h.handleProppatch(w, r, cleanPath)
	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

func (h *Handler) checkAuth(r *http.Request, cfg config.Config) bool {
	if cfg.WebDAVUsername == "" && cfg.WebDAVPassword == "" {
		return true
	}
	user, pass, ok := r.BasicAuth()
	if !ok {
		return false
	}
	userMatch := subtle.ConstantTimeCompare([]byte(user), []byte(cfg.WebDAVUsername)) == 1
	passMatch := subtle.ConstantTimeCompare([]byte(pass), []byte(cfg.WebDAVPassword)) == 1
	return userMatch && passMatch
}

func isWriteMethod(m string) bool {
	switch m {
	case http.MethodPut, http.MethodDelete, "MKCOL", "MOVE", "COPY", "PROPPATCH", "LOCK", "UNLOCK":
		return true
	default:
		return false
	}
}

func (h *Handler) handleOptions(w http.ResponseWriter, cfg config.Config) {
	w.Header().Set("DAV", "1, 2")
	if cfg.ReadOnly {
		w.Header().Set("Allow", "OPTIONS, GET, HEAD, PROPFIND")
	} else {
		w.Header().Set("Allow", "OPTIONS, GET, HEAD, PUT, DELETE, MKCOL, PROPFIND, PROPPATCH, MOVE, COPY, LOCK, UNLOCK")
	}
	w.Header().Set("MS-Author-Via", "DAV")
	w.WriteHeader(http.StatusOK)
}

// --- PROPFIND XML types ---

type xmlMultistatus struct {
	XMLName   xml.Name      `xml:"D:multistatus"`
	XmlnsD    string        `xml:"xmlns:D,attr"`
	Responses []xmlResponse `xml:"D:response"`
}

type xmlResponse struct {
	Href     string       `xml:"D:href"`
	Propstat xmlPropstat  `xml:"D:propstat"`
}

type xmlPropstat struct {
	Prop   xmlProp `xml:"D:prop"`
	Status string  `xml:"D:status"`
}

type xmlProp struct {
	DisplayName         string           `xml:"D:displayname,omitempty"`
	ResourceType        xmlResourceType  `xml:"D:resourcetype"`
	GetContentLength    *int64           `xml:"D:getcontentlength,omitempty"`
	GetContentType      string           `xml:"D:getcontenttype,omitempty"`
	GetLastModified     string           `xml:"D:getlastmodified,omitempty"`
	CreationDate        string           `xml:"D:creationdate,omitempty"`
	GetETag             string           `xml:"D:getetag,omitempty"`
	QuotaUsedBytes      *int64           `xml:"D:quota-used-bytes,omitempty"`
	QuotaAvailableBytes *int64           `xml:"D:quota-available-bytes,omitempty"`
}

type xmlResourceType struct {
	Collection *struct{} `xml:"D:collection,omitempty"`
}

func (h *Handler) handlePropfind(w http.ResponseWriter, r *http.Request, cleanPath string) {
	depth := strings.ToLower(strings.TrimSpace(r.Header.Get("Depth")))
	if depth == "" {
		depth = "1"
	}
	if depth != "0" && depth != "1" && depth != "infinity" {
		http.Error(w, "Invalid Depth header", http.StatusBadRequest)
		return
	}

	tree, err := h.backend.GetTree(r.Context(), false)
	if err != nil {
		log.Printf("[webdav] PROPFIND %s failed: %v", cleanPath, err)
		http.Error(w, "Upstream SmarterMail error", http.StatusBadGateway)
		return
	}

	var quota *smartermail.DiskUsage
	if _, isDir := tree.Folders[cleanPath]; isDir {
		if q, qErr := h.backend.GetDiskUsage(r.Context()); qErr == nil {
			quota = q
		} else if h.store.Get().Debug {
			log.Printf("[webdav] disk-usage-summary warning: %v", qErr)
		}
	}

	var responses []xmlResponse
	if _, isDir := tree.Folders[cleanPath]; isDir {
		responses = append(responses, h.dirPropResponse(cleanPath, quota))
		if depth == "1" || depth == "infinity" {
			h.collectDirChildren(tree, cleanPath, depth == "infinity", &responses)
		}
	} else if file, isFile := tree.Files[cleanPath]; isFile {
		responses = append(responses, h.filePropResponse(cleanPath, file))
	} else if ph, ok := h.getPlaceholder(cleanPath); ok {
		responses = append(responses, h.placeholderPropResponse(cleanPath, ph))
	} else {
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}

	ms := xmlMultistatus{
		XmlnsD:    "DAV:",
		Responses: responses,
	}
	out, err := xml.MarshalIndent(ms, "", "  ")
	if err != nil {
		http.Error(w, "XML marshal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = w.Write([]byte(xml.Header))
	_, _ = w.Write(out)
}

func (h *Handler) collectDirChildren(tree *smartermail.TreeIndex, dirPath string, recursive bool, out *[]xmlResponse) {
	// Child folders
	subPaths := append([]string(nil), tree.Children[dirPath]...)
	sort.Strings(subPaths)
	for _, sub := range subPaths {
		*out = append(*out, h.dirPropResponse(sub, nil))
		if recursive {
			h.collectDirChildren(tree, sub, true, out)
		}
	}

	// Child files in this directory
	seen := make(map[string]bool)
	if folder, ok := tree.Folders[dirPath]; ok {
		files := append([]smartermail.FileItem(nil), folder.Files...)
		sort.Slice(files, func(i, j int) bool { return files[i].FileName < files[j].FileName })
		for i := range files {
			if files[i].FileName == "" {
				continue
			}
			fp := joinDAV(dirPath, files[i].FileName)
			seen[fp] = true
			*out = append(*out, h.filePropResponse(fp, &files[i]))
		}
	}

	// Active 0-byte placeholders in this directory
	for phPath, ph := range h.listPlaceholdersInDir(dirPath) {
		if seen[phPath] {
			continue
		}
		*out = append(*out, h.placeholderPropResponse(phPath, ph))
	}
}

func (h *Handler) dirPropResponse(davPath string, quota *smartermail.DiskUsage) xmlResponse {
	displayName := path.Base(davPath)
	if davPath == "/" {
		displayName = ""
	}
	now := time.Now().UTC()
	prop := xmlProp{
		DisplayName:     displayName,
		ResourceType:    xmlResourceType{Collection: &struct{}{}},
		GetLastModified: now.Format(http.TimeFormat),
		CreationDate:    now.Format(time.RFC3339),
	}
	if quota != nil {
		used := quota.Used
		if used < 0 {
			used = 0
		}
		prop.QuotaUsedBytes = &used
		if quota.Allowed > 0 {
			avail := quota.Allowed - used
			if avail < 0 {
				avail = 0
			}
			prop.QuotaAvailableBytes = &avail
		}
	}
	return xmlResponse{
		Href: encodeDAVHref(davPath, true),
		Propstat: xmlPropstat{
			Prop:   prop,
			Status: "HTTP/1.1 200 OK",
		},
	}
}

func (h *Handler) filePropResponse(davPath string, f *smartermail.FileItem) xmlResponse {
	size := f.Size
	mod := f.ModTime()
	ct := detectContentType(f.FileName)
	return xmlResponse{
		Href: encodeDAVHref(davPath, false),
		Propstat: xmlPropstat{
			Prop: xmlProp{
				DisplayName:      f.FileName,
				GetContentLength: &size,
				GetContentType:   ct,
				GetLastModified:  mod.Format(http.TimeFormat),
				CreationDate:     mod.Format(time.RFC3339),
				GetETag:          fileETag(f),
			},
			Status: "HTTP/1.1 200 OK",
		},
	}
}

func (h *Handler) placeholderPropResponse(davPath string, ph placeholderFile) xmlResponse {
	var zero int64
	name := path.Base(davPath)
	ct := ph.ContentType
	if ct == "" {
		ct = detectContentType(name)
	}
	return xmlResponse{
		Href: encodeDAVHref(davPath, false),
		Propstat: xmlPropstat{
			Prop: xmlProp{
				DisplayName:      name,
				GetContentLength: &zero,
				GetContentType:   ct,
				GetLastModified:  ph.ModTime.Format(http.TimeFormat),
				CreationDate:     ph.ModTime.Format(time.RFC3339),
				GetETag:          fmt.Sprintf(`"ph-%d"`, ph.ModTime.UnixNano()),
			},
			Status: "HTTP/1.1 200 OK",
		},
	}
}

func (h *Handler) handleGetHead(w http.ResponseWriter, r *http.Request, cleanPath string) {
	tree, err := h.backend.GetTree(r.Context(), false)
	if err != nil {
		log.Printf("[webdav] %s %s tree error: %v", r.Method, cleanPath, err)
		http.Error(w, "Upstream SmarterMail error", http.StatusBadGateway)
		return
	}

	if _, isDir := tree.Folders[cleanPath]; isDir {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte("SmarterMail WebDAV collection: " + cleanPath + "\n"))
		}
		return
	}

	file, isFile := tree.Files[cleanPath]
	if !isFile {
		if ph, ok := h.getPlaceholder(cleanPath); ok {
			w.Header().Set("Content-Type", detectContentType(path.Base(cleanPath)))
			w.Header().Set("Content-Length", "0")
			w.Header().Set("Last-Modified", ph.ModTime.Format(http.TimeFormat))
			w.Header().Set("Accept-Ranges", "bytes")
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}

	ct := detectContentType(file.FileName)
	etag := fileETag(file)
	mod := file.ModTime().Format(http.TimeFormat)

	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Content-Length", strconv.FormatInt(file.Size, 10))
		w.Header().Set("Last-Modified", mod)
		w.Header().Set("ETag", etag)
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusOK)
		return
	}

	resp, err := h.backend.DownloadFile(r.Context(), file.ID, r.Header.Get("Range"))
	if err != nil {
		if errors.Is(err, smartermail.ErrNotFound) {
			h.backend.InvalidateTree()
			http.Error(w, "Not Found", http.StatusNotFound)
			return
		}
		log.Printf("[webdav] GET %s download error: %v", cleanPath, err)
		http.Error(w, "Upstream download failed", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if upstreamCT := resp.Header.Get("Content-Type"); upstreamCT != "" && upstreamCT != "application/octet-stream" {
		w.Header().Set("Content-Type", upstreamCT)
	} else {
		w.Header().Set("Content-Type", ct)
	}
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		w.Header().Set("Content-Length", cl)
	}
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		w.Header().Set("Content-Range", cr)
	}
	if ar := resp.Header.Get("Accept-Ranges"); ar != "" {
		w.Header().Set("Accept-Ranges", ar)
	} else {
		w.Header().Set("Accept-Ranges", "bytes")
	}
	w.Header().Set("Last-Modified", mod)
	w.Header().Set("ETag", etag)

	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(w, resp.Body); err != nil && h.store.Get().Debug {
		log.Printf("[webdav] GET %s stream interrupted: %v", cleanPath, err)
	}
}

func (h *Handler) handlePut(w http.ResponseWriter, r *http.Request, cleanPath string) {
	if cleanPath == "/" {
		http.Error(w, "Cannot PUT to root collection", http.StatusMethodNotAllowed)
		return
	}

	parentDAV, fileName := splitDAV(cleanPath)
	tree, err := h.backend.GetTree(r.Context(), false)
	if err != nil {
		log.Printf("[webdav] PUT %s tree error: %v", cleanPath, err)
		http.Error(w, "Upstream SmarterMail error", http.StatusBadGateway)
		return
	}

	parentFolder, ok := tree.Folders[parentDAV]
	if !ok {
		// Retry with a fresh tree in case parent was just created outside cache window.
		tree, err = h.backend.GetTree(r.Context(), true)
		if err != nil {
			http.Error(w, "Upstream SmarterMail error", http.StatusBadGateway)
			return
		}
		parentFolder, ok = tree.Folders[parentDAV]
		if !ok {
			http.Error(w, "Parent collection does not exist", http.StatusConflict)
			return
		}
	}

	if _, isDir := tree.Folders[cleanPath]; isDir {
		http.Error(w, "Cannot overwrite collection with file", http.StatusMethodNotAllowed)
		return
	}

	_, existed := tree.Files[cleanPath]
	contentType := r.Header.Get("Content-Type")
	if contentType == "" {
		contentType = detectContentType(fileName)
	}

	cfg := h.store.Get()
	totalSize, sizeSource := resolvePutContentLength(r)
	if cfg.Debug {
		log.Printf("[webdav] PUT %s resolvedSize=%d (source=%s rawContentLength=%d)", cleanPath, totalSize, sizeSource, r.ContentLength)
	}

	// Case 1: Explicit 0-byte placeholder (common with CloudDrive2 / FUSE / Finder).
	// SmarterMail rejects 0-byte files (minFileSize: 1), so hold it in memory until content arrives.
	if totalSize == 0 {
		h.setPlaceholder(cleanPath, placeholderFile{
			ModTime:     time.Now().UTC(),
			ContentType: contentType,
		})
		if cfg.Debug {
			log.Printf("[webdav] PUT %s stored as 0-byte placeholder", cleanPath)
		}
		if existed {
			w.WriteHeader(http.StatusNoContent)
		} else {
			w.WriteHeader(http.StatusCreated)
		}
		return
	}

	// Case 2: Known size > 0 (via Content-Length or X-Expected-Entity-Length / OC-Total-Length)
	// -> direct streaming multi-threaded 2 MiB Resumable upload with ZERO disk usage!
	if totalSize > 0 {
		if err := h.backend.UploadStream(r.Context(), parentFolder.Path, fileName, contentType, totalSize, r.Body); err != nil {
			log.Printf("[webdav] PUT %s (%d bytes via %s) upload error: %v", cleanPath, totalSize, sizeSource, err)
			http.Error(w, fmt.Sprintf("Upload to SmarterMail failed: %v", err), http.StatusBadGateway)
			return
		}
		h.deletePlaceholder(cleanPath)
		if existed {
			w.WriteHeader(http.StatusNoContent)
		} else {
			w.WriteHeader(http.StatusCreated)
		}
		return
	}

	// Case 3: Truly unknown Content-Length (Transfer-Encoding: chunked without X-Expected-Entity-Length)
	// -> spool to temp file to learn exact size, then stream 2 MiB chunks to SmarterMail and immediately remove temp file.
	if cfg.Debug {
		var hdrs []string
		for k, vals := range r.Header {
			if strings.EqualFold(k, "Authorization") || strings.EqualFold(k, "Cookie") {
				continue
			}
			hdrs = append(hdrs, fmt.Sprintf("%s=%s", k, strings.Join(vals, ",")))
		}
		sort.Strings(hdrs)
		log.Printf("[webdav] PUT %s unknown length, spooling to %s (headers: %s)", cleanPath, cfg.TempDir, strings.Join(hdrs, "; "))
	}

	tmpFile, err := os.CreateTemp(cfg.TempDir, "smwebdav-put-*")
	if err != nil {
		log.Printf("[webdav] PUT %s create temp file error: %v", cleanPath, err)
		http.Error(w, fmt.Sprintf("Temporary storage error: %v", err), http.StatusInsufficientStorage)
		return
	}
	tmpName := tmpFile.Name()
	defer func() {
		tmpFile.Close()
		_ = os.Remove(tmpName)
	}()

	written, err := io.Copy(tmpFile, r.Body)
	if err != nil {
		log.Printf("[webdav] PUT %s spool error: %v", cleanPath, err)
		if strings.Contains(strings.ToLower(err.Error()), "no space left") {
			http.Error(w, fmt.Sprintf("Temporary storage full (%s): %v", cfg.TempDir, err), http.StatusInsufficientStorage)
			return
		}
		http.Error(w, fmt.Sprintf("Failed reading/spooling request body: %v", err), http.StatusBadRequest)
		return
	}

	if written == 0 {
		h.setPlaceholder(cleanPath, placeholderFile{
			ModTime:     time.Now().UTC(),
			ContentType: contentType,
		})
		if existed {
			w.WriteHeader(http.StatusNoContent)
		} else {
			w.WriteHeader(http.StatusCreated)
		}
		return
	}

	if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
		http.Error(w, "Temporary file seek error", http.StatusInternalServerError)
		return
	}

	if err := h.backend.UploadStream(r.Context(), parentFolder.Path, fileName, contentType, written, tmpFile); err != nil {
		log.Printf("[webdav] PUT %s (%d bytes chunked) upload error: %v", cleanPath, written, err)
		http.Error(w, fmt.Sprintf("Upload to SmarterMail failed: %v", err), http.StatusBadGateway)
		return
	}
	h.deletePlaceholder(cleanPath)

	if existed {
		w.WriteHeader(http.StatusNoContent)
	} else {
		w.WriteHeader(http.StatusCreated)
	}
}

func (h *Handler) handleMkcol(w http.ResponseWriter, r *http.Request, cleanPath string) {
	if cleanPath == "/" {
		http.Error(w, "Root collection already exists", http.StatusMethodNotAllowed)
		return
	}
	if r.ContentLength > 0 {
		http.Error(w, "MKCOL body not supported", http.StatusUnsupportedMediaType)
		return
	}

	parentDAV, dirName := splitDAV(cleanPath)
	tree, err := h.backend.GetTree(r.Context(), false)
	if err != nil {
		http.Error(w, "Upstream SmarterMail error", http.StatusBadGateway)
		return
	}
	parentFolder, ok := tree.Folders[parentDAV]
	if !ok {
		tree, err = h.backend.GetTree(r.Context(), true)
		if err != nil {
			http.Error(w, "Upstream SmarterMail error", http.StatusBadGateway)
			return
		}
		parentFolder, ok = tree.Folders[parentDAV]
		if !ok {
			http.Error(w, "Parent collection does not exist", http.StatusConflict)
			return
		}
	}

	if _, exists := tree.Folders[cleanPath]; exists {
		http.Error(w, "Collection already exists", http.StatusMethodNotAllowed)
		return
	}
	if _, exists := tree.Files[cleanPath]; exists {
		http.Error(w, "Resource already exists", http.StatusMethodNotAllowed)
		return
	}

	if err := h.backend.CreateFolder(r.Context(), parentFolder.Path, dirName); err != nil {
		if errors.Is(err, smartermail.ErrAlreadyExists) {
			http.Error(w, "Collection already exists", http.StatusMethodNotAllowed)
			return
		}
		log.Printf("[webdav] MKCOL %s error: %v", cleanPath, err)
		http.Error(w, fmt.Sprintf("MKCOL failed: %v", err), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) handleDelete(w http.ResponseWriter, r *http.Request, cleanPath string) {
	if cleanPath == "/" {
		http.Error(w, "Cannot delete root collection", http.StatusForbidden)
		return
	}

	hadPlaceholder := h.deletePlaceholder(cleanPath)
	tree, err := h.backend.GetTree(r.Context(), false)
	if err != nil {
		http.Error(w, "Upstream SmarterMail error", http.StatusBadGateway)
		return
	}

	if file, isFile := tree.Files[cleanPath]; isFile {
		if err := h.backend.DeleteFiles(r.Context(), []string{file.ID}); err != nil {
			log.Printf("[webdav] DELETE file %s error: %v", cleanPath, err)
			http.Error(w, fmt.Sprintf("Delete file failed: %v", err), http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if folder, isDir := tree.Folders[cleanPath]; isDir {
		if err := h.backend.DeleteFolder(r.Context(), folder.Path); err != nil {
			log.Printf("[webdav] DELETE folder %s error: %v", cleanPath, err)
			http.Error(w, fmt.Sprintf("Delete folder failed: %v", err), http.StatusBadGateway)
			return
		}
		h.deletePlaceholdersUnder(cleanPath)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if hadPlaceholder {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Error(w, "Not Found", http.StatusNotFound)
}

func (h *Handler) handleMove(w http.ResponseWriter, r *http.Request, srcPath string) {
	if srcPath == "/" {
		http.Error(w, "Cannot move root collection", http.StatusForbidden)
		return
	}

	dstPath, ok := parseDestinationPath(r.Header.Get("Destination"))
	if !ok || dstPath == "/" {
		http.Error(w, "Invalid Destination header", http.StatusBadRequest)
		return
	}
	if srcPath == dstPath {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	overwrite := strings.ToUpper(strings.TrimSpace(r.Header.Get("Overwrite"))) != "F"

	tree, err := h.backend.GetTree(r.Context(), true)
	if err != nil {
		http.Error(w, "Upstream SmarterMail error", http.StatusBadGateway)
		return
	}

	dstParentDAV, dstName := splitDAV(dstPath)
	dstParent, ok := tree.Folders[dstParentDAV]
	if !ok {
		http.Error(w, "Destination parent collection does not exist", http.StatusConflict)
		return
	}

	dstFile, dstIsFile := tree.Files[dstPath]
	_, dstIsDir := tree.Folders[dstPath]
	dstExisted := dstIsFile || dstIsDir
	if dstExisted && !overwrite {
		http.Error(w, "Destination exists and Overwrite is F", http.StatusPreconditionFailed)
		return
	}

	// Placeholder move
	if _, srcIsRemoteFile := tree.Files[srcPath]; !srcIsRemoteFile {
		if _, srcIsRemoteDir := tree.Folders[srcPath]; !srcIsRemoteDir {
			if ph, ok := h.getPlaceholder(srcPath); ok {
				if dstIsDir {
					http.Error(w, "Cannot overwrite directory with file", http.StatusConflict)
					return
				}
				if dstIsFile {
					_ = h.backend.DeleteFiles(r.Context(), []string{dstFile.ID})
				}
				h.deletePlaceholder(srcPath)
				h.setPlaceholder(dstPath, ph)
				if dstExisted {
					w.WriteHeader(http.StatusNoContent)
				} else {
					w.WriteHeader(http.StatusCreated)
				}
				return
			}
			http.Error(w, "Not Found", http.StatusNotFound)
			return
		}
	}

	srcParentDAV, srcName := splitDAV(srcPath)

	// Move / rename file
	if srcFile, isFile := tree.Files[srcPath]; isFile {
		if dstIsDir {
			http.Error(w, "Cannot overwrite directory with file", http.StatusConflict)
			return
		}
		if dstIsFile && dstFile.ID != srcFile.ID {
			if err := h.backend.DeleteFiles(r.Context(), []string{dstFile.ID}); err != nil {
				log.Printf("[webdav] MOVE delete existing dst %s error: %v", dstPath, err)
				http.Error(w, "Failed replacing destination file", http.StatusBadGateway)
				return
			}
		}
		if srcParentDAV != dstParentDAV {
			if err := h.backend.MoveFiles(r.Context(), []string{srcFile.ID}, dstParent.Path); err != nil {
				log.Printf("[webdav] MOVE file %s -> %s error: %v", srcPath, dstPath, err)
				http.Error(w, fmt.Sprintf("Move file failed: %v", err), http.StatusBadGateway)
				return
			}
		}
		if srcName != dstName {
			if err := h.backend.RenameFile(r.Context(), srcFile, dstName); err != nil {
				log.Printf("[webdav] MOVE rename file %s -> %s error: %v", srcPath, dstPath, err)
				http.Error(w, fmt.Sprintf("Rename file failed: %v", err), http.StatusBadGateway)
				return
			}
		}
		h.deletePlaceholder(srcPath)
		h.deletePlaceholder(dstPath)
		if dstExisted {
			w.WriteHeader(http.StatusNoContent)
		} else {
			w.WriteHeader(http.StatusCreated)
		}
		return
	}

	// Move / rename folder
	if srcFolder, isDir := tree.Folders[srcPath]; isDir {
		if dstExisted {
			http.Error(w, "Cannot overwrite existing destination with folder move", http.StatusConflict)
			return
		}
		newParentServerPath := ""
		if srcParentDAV != dstParentDAV {
			newParentServerPath = dstParent.Path
		}
		if err := h.backend.RenameOrMoveFolder(r.Context(), srcFolder.Path, dstName, newParentServerPath); err != nil {
			log.Printf("[webdav] MOVE folder %s -> %s error: %v", srcPath, dstPath, err)
			http.Error(w, fmt.Sprintf("Move folder failed: %v", err), http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusCreated)
		return
	}

	http.Error(w, "Not Found", http.StatusNotFound)
}

func (h *Handler) handleCopy(w http.ResponseWriter, r *http.Request, srcPath string) {
	dstPath, ok := parseDestinationPath(r.Header.Get("Destination"))
	if !ok || dstPath == "/" {
		http.Error(w, "Invalid Destination header", http.StatusBadRequest)
		return
	}
	overwrite := strings.ToUpper(strings.TrimSpace(r.Header.Get("Overwrite"))) != "F"

	tree, err := h.backend.GetTree(r.Context(), true)
	if err != nil {
		http.Error(w, "Upstream SmarterMail error", http.StatusBadGateway)
		return
	}

	srcFile, isFile := tree.Files[srcPath]
	if !isFile {
		http.Error(w, "COPY only supported for existing files", http.StatusNotImplemented)
		return
	}
	dstParentDAV, dstName := splitDAV(dstPath)
	dstParent, ok := tree.Folders[dstParentDAV]
	if !ok {
		http.Error(w, "Destination parent collection does not exist", http.StatusConflict)
		return
	}
	_, dstExisted := tree.Files[dstPath]
	if dstExisted && !overwrite {
		http.Error(w, "Destination exists", http.StatusPreconditionFailed)
		return
	}

	resp, err := h.backend.DownloadFile(r.Context(), srcFile.ID, "")
	if err != nil {
		http.Error(w, "Failed reading source file", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	size := srcFile.Size
	if size <= 0 && resp.ContentLength > 0 {
		size = resp.ContentLength
	}
	if size <= 0 {
		h.setPlaceholder(dstPath, placeholderFile{ModTime: time.Now().UTC()})
		w.WriteHeader(http.StatusCreated)
		return
	}
	if err := h.backend.UploadStream(r.Context(), dstParent.Path, dstName, detectContentType(dstName), size, resp.Body); err != nil {
		http.Error(w, fmt.Sprintf("COPY upload failed: %v", err), http.StatusBadGateway)
		return
	}
	if dstExisted {
		w.WriteHeader(http.StatusNoContent)
	} else {
		w.WriteHeader(http.StatusCreated)
	}
}

func (h *Handler) handleLock(w http.ResponseWriter, r *http.Request, cleanPath string) {
	var b [16]byte
	_, _ = rand.Read(b[:])
	token := fmt.Sprintf("opaquelocktoken:%s", hex.EncodeToString(b[:]))
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Lock-Token", "<"+token+">")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?>
<D:prop xmlns:D="DAV:">
  <D:lockdiscovery>
    <D:activelock>
      <D:locktype><D:write/></D:locktype>
      <D:lockscope><D:exclusive/></D:lockscope>
      <D:depth>0</D:depth>
      <D:timeout>Second-600</D:timeout>
      <D:locktoken><D:href>%s</D:href></D:locktoken>
      <D:lockroot><D:href>%s</D:href></D:lockroot>
    </D:activelock>
  </D:lockdiscovery>
</D:prop>`, token, encodeDAVHref(cleanPath, false))
}

func (h *Handler) handleProppatch(w http.ResponseWriter, r *http.Request, cleanPath string) {
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>%s</D:href>
    <D:propstat>
      <D:prop/>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`, encodeDAVHref(cleanPath, false))
}

// --- Placeholder helpers ---

func (h *Handler) setPlaceholder(davPath string, ph placeholderFile) {
	h.phMu.Lock()
	h.placeholders[davPath] = ph
	h.phMu.Unlock()
}

func (h *Handler) getPlaceholder(davPath string) (placeholderFile, bool) {
	h.phMu.RLock()
	ph, ok := h.placeholders[davPath]
	h.phMu.RUnlock()
	return ph, ok
}

func (h *Handler) deletePlaceholder(davPath string) bool {
	h.phMu.Lock()
	_, ok := h.placeholders[davPath]
	delete(h.placeholders, davPath)
	h.phMu.Unlock()
	return ok
}

func (h *Handler) deletePlaceholdersUnder(dirPath string) {
	prefix := strings.TrimRight(dirPath, "/") + "/"
	h.phMu.Lock()
	for k := range h.placeholders {
		if k == dirPath || strings.HasPrefix(k, prefix) {
			delete(h.placeholders, k)
		}
	}
	h.phMu.Unlock()
}

func (h *Handler) listPlaceholdersInDir(dirPath string) map[string]placeholderFile {
	h.phMu.RLock()
	defer h.phMu.RUnlock()
	res := make(map[string]placeholderFile)
	for k, v := range h.placeholders {
		parent, _ := splitDAV(k)
		if parent == dirPath {
			res[k] = v
		}
	}
	return res
}

// --- Path & formatting helpers ---

func normalizeDAVPath(raw string) (string, bool) {
	if raw == "" {
		return "/", true
	}
	if !strings.HasPrefix(raw, "/") {
		raw = "/" + raw
	}
	// Reject explicit dot-dot segments before cleaning
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", false
		}
	}
	cleaned := path.Clean(raw)
	if !strings.HasPrefix(cleaned, "/") {
		cleaned = "/" + cleaned
	}
	return cleaned, true
}

func parseDestinationPath(dest string) (string, bool) {
	dest = strings.TrimSpace(dest)
	if dest == "" {
		return "", false
	}
	if strings.Contains(dest, "://") {
		u, err := url.Parse(dest)
		if err != nil {
			return "", false
		}
		return normalizeDAVPath(u.Path)
	}
	unescaped, err := url.PathUnescape(dest)
	if err != nil {
		return "", false
	}
	return normalizeDAVPath(unescaped)
}

func splitDAV(p string) (parent string, name string) {
	p = strings.TrimRight(p, "/")
	if p == "" || p == "/" {
		return "/", ""
	}
	parent = path.Dir(p)
	name = path.Base(p)
	return parent, name
}

func joinDAV(dir, elem string) string {
	if dir == "" || dir == "/" {
		return "/" + elem
	}
	return strings.TrimRight(dir, "/") + "/" + elem
}

func encodeDAVHref(davPath string, isDir bool) string {
	if davPath == "" || davPath == "/" {
		return "/"
	}
	segs := strings.Split(strings.Trim(davPath, "/"), "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	out := "/" + strings.Join(segs, "/")
	if isDir {
		out += "/"
	}
	return out
}

func detectContentType(fileName string) string {
	if ct := mime.TypeByExtension(filepath.Ext(fileName)); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

func fileETag(f *smartermail.FileItem) string {
	return fmt.Sprintf(`"%s-%d-%d"`, f.ID, f.Size, f.ModTime().Unix())
}

// resolvePutContentLength determines the upload size from Content-Length or standard WebDAV
// chunked-upload length headers (such as CloudDrive2's X-Expected-Entity-Length).
func resolvePutContentLength(r *http.Request) (int64, string) {
	if r.ContentLength >= 0 {
		return r.ContentLength, "Content-Length"
	}
	for _, hdr := range []string{
		"X-Expected-Entity-Length",
		"OC-Total-Length",
		"X-Content-Length",
		"X-Upload-Content-Length",
	} {
		raw := strings.TrimSpace(r.Header.Get(hdr))
		if raw == "" {
			continue
		}
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n >= 0 {
			return n, hdr
		}
	}
	return -1, "unknown"
}
