package s3api

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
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

const s3XMLNS = "http://s3.amazonaws.com/doc/2006-03-01/"

// Backend abstracts the SmarterMail client for S3 operations.
type Backend interface {
	GetTree(ctx context.Context, forceRefresh bool) (*smartermail.TreeIndex, error)
	EnsureFolderPath(ctx context.Context, davDirPath string) (string, error)
	DeleteFolder(ctx context.Context, serverPath string) error
	DeleteFiles(ctx context.Context, fileIDs []string) error
	DownloadFile(ctx context.Context, fileID string, rangeHeader string) (*http.Response, error)
	UploadStream(ctx context.Context, serverFolderPath, fileName, contentType string, totalSize int64, r io.Reader) error
	InvalidateTree()
}

type multipartMeta struct {
	UploadID    string    `json:"uploadId"`
	Bucket      string    `json:"bucket"`
	Key         string    `json:"key"`
	ContentType string    `json:"contentType"`
	CreatedAt   time.Time `json:"createdAt"`
}

type partInfo struct {
	PartNumber int
	ETag       string // unquoted md5 hex
	Size       int64
	ModTime    time.Time
}

// Handler implements an S3-compatible HTTP gateway backed by SmarterMail File Storage.
type Handler struct {
	store   *config.Store
	backend Backend

	mpMu sync.Mutex
}

// NewHandler creates an S3 API handler.
func NewHandler(store *config.Store, backend Backend) *Handler {
	return &Handler{
		store:   store,
		backend: backend,
	}
}

// StartJanitor periodically removes abandoned multipart upload temp directories older than maxAge.
func (h *Handler) StartJanitor(ctx context.Context, maxAge time.Duration) {
	if maxAge <= 0 {
		maxAge = 24 * time.Hour
	}
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				h.cleanupStaleUploads(maxAge)
			}
		}
	}()
}

func (h *Handler) cleanupStaleUploads(maxAge time.Duration) {
	dir := h.store.Get().S3TempDir
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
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
	if !cfg.S3Enabled {
		writeS3Error(w, http.StatusServiceUnavailable, "ServiceUnavailable", "S3 gateway is disabled. Enable it in /_admin.", r.URL.Path)
		return
	}
	if !cfg.IsConfigured() || cfg.S3AccessKey == "" || cfg.S3SecretKey == "" {
		writeS3Error(w, http.StatusServiceUnavailable, "ServiceUnavailable", "S3 credentials or SmarterMail account not configured. Open /_admin to configure.", r.URL.Path)
		return
	}

	if err := verifySigV4(r, cfg.S3AccessKey, cfg.S3SecretKey); err != nil {
		code := "SignatureDoesNotMatch"
		if errors.Is(err, errMissingAuth) {
			code = "AccessDenied"
		} else if errors.Is(err, errInvalidKey) {
			code = "InvalidAccessKeyId"
		}
		writeS3Error(w, http.StatusForbidden, code, err.Error(), r.URL.Path)
		return
	}

	if cfg.ReadOnly && isS3WriteMethod(r) {
		writeS3Error(w, http.StatusForbidden, "AccessDenied", "Server is in read-only mode", r.URL.Path)
		return
	}

	bucket, key := splitBucketAndKey(r, cfg.S3Bucket)
	if cfg.Debug {
		log.Printf("[s3] %s bucket=%q key=%q query=%q len=%d", r.Method, bucket, key, r.URL.RawQuery, r.ContentLength)
	}

	// Service-level ListBuckets
	if bucket == "" {
		if r.Method == http.MethodGet {
			h.handleListBuckets(w, cfg.S3Bucket)
			return
		}
		writeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "Method not allowed on service root", r.URL.Path)
		return
	}

	if bucket != cfg.S3Bucket {
		writeS3Error(w, http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist", "/"+bucket)
		return
	}

	q := r.URL.Query()

	// Bucket-level operations
	if key == "" {
		switch r.Method {
		case http.MethodHead:
			w.WriteHeader(http.StatusOK)
		case http.MethodPut:
			// Bucket already exists (single configured bucket)
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			if q.Has("uploads") {
				h.handleListMultipartUploads(w, bucket)
			} else if q.Has("location") {
				h.handleGetBucketLocation(w, cfg.S3Region)
			} else {
				h.handleListObjects(w, r, bucket)
			}
		case http.MethodPost:
			if q.Has("delete") {
				h.handleDeleteObjects(w, r, bucket)
			} else {
				writeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "Unsupported bucket POST", r.URL.Path)
			}
		default:
			writeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "Method not allowed on bucket", r.URL.Path)
		}
		return
	}

	// Object-level operations
	uploadID := q.Get("uploadId")
	switch r.Method {
	case http.MethodHead:
		h.handleHeadObject(w, r, bucket, key)
	case http.MethodGet:
		if uploadID != "" {
			h.handleListParts(w, bucket, key, uploadID)
		} else {
			h.handleGetObject(w, r, bucket, key)
		}
	case http.MethodPost:
		if q.Has("uploads") {
			h.handleCreateMultipartUpload(w, r, bucket, key)
		} else if uploadID != "" {
			h.handleCompleteMultipartUpload(w, r, bucket, key, uploadID)
		} else {
			writeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "Unsupported object POST", r.URL.Path)
		}
	case http.MethodPut:
		if uploadID != "" && q.Get("partNumber") != "" {
			h.handleUploadPart(w, r, bucket, key, uploadID, q.Get("partNumber"))
		} else if copySrc := r.Header.Get("X-Amz-Copy-Source"); copySrc != "" {
			h.handleCopyObject(w, r, bucket, key, copySrc)
		} else {
			h.handlePutObject(w, r, bucket, key)
		}
	case http.MethodDelete:
		if uploadID != "" {
			h.handleAbortMultipartUpload(w, bucket, key, uploadID)
		} else {
			h.handleDeleteObject(w, r, bucket, key)
		}
	default:
		writeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "Method not allowed", r.URL.Path)
	}
}

func isS3WriteMethod(r *http.Request) bool {
	return r.Method == http.MethodPut || r.Method == http.MethodPost || r.Method == http.MethodDelete
}

func splitBucketAndKey(r *http.Request, configuredBucket string) (bucket, key string) {
	// Support virtual-hosted-style (e.g. smartermail.s3.example.com)
	host := r.Host
	if idx := strings.IndexByte(host, ':'); idx > 0 {
		host = host[:idx]
	}
	if strings.HasPrefix(strings.ToLower(host), configuredBucket+".") {
		k := strings.TrimPrefix(r.URL.Path, "/")
		return configuredBucket, k
	}

	// Path-style: /{bucket} or /{bucket}/{key...}
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	if trimmed == "" {
		return "", ""
	}
	b, k, found := strings.Cut(trimmed, "/")
	if !found {
		return b, ""
	}
	return b, k
}

// --- Service & Bucket handlers ---

func (h *Handler) handleListBuckets(w http.ResponseWriter, bucket string) {
	type xmlBucket struct {
		Name         string `xml:"Name"`
		CreationDate string `xml:"CreationDate"`
	}
	type xmlListBuckets struct {
		XMLName xml.Name `xml:"ListAllMyBucketsResult"`
		Xmlns   string   `xml:"xmlns,attr"`
		Owner   struct {
			ID          string `xml:"ID"`
			DisplayName string `xml:"DisplayName"`
		} `xml:"Owner"`
		Buckets struct {
			Bucket []xmlBucket `xml:"Bucket"`
		} `xml:"Buckets"`
	}

	var out xmlListBuckets
	out.Xmlns = s3XMLNS
	out.Owner.ID = "smartermail"
	out.Owner.DisplayName = "smartermail"
	out.Buckets.Bucket = []xmlBucket{{
		Name:         bucket,
		CreationDate: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339),
	}}
	writeXML(w, http.StatusOK, out)
}

func (h *Handler) handleGetBucketLocation(w http.ResponseWriter, region string) {
	type xmlLocation struct {
		XMLName xml.Name `xml:"LocationConstraint"`
		Xmlns   string   `xml:"xmlns,attr"`
		Value   string   `xml:",chardata"`
	}
	val := region
	if val == "us-east-1" {
		val = ""
	}
	writeXML(w, http.StatusOK, xmlLocation{Xmlns: s3XMLNS, Value: val})
}

func (h *Handler) handleListObjects(w http.ResponseWriter, r *http.Request, bucket string) {
	tree, err := h.backend.GetTree(r.Context(), false)
	if err != nil {
		writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), "/"+bucket)
		return
	}

	q := r.URL.Query()
	isV2 := q.Get("list-type") == "2"
	prefix := q.Get("prefix")
	delimiter := q.Get("delimiter")
	encodingType := q.Get("encoding-type")
	maxKeys := 1000
	if mk := q.Get("max-keys"); mk != "" {
		if n, err := strconv.Atoi(mk); err == nil && n >= 0 && n <= 1000 {
			maxKeys = n
		}
	}
	startAfter := q.Get("start-after")
	if isV2 && q.Get("continuation-token") != "" {
		startAfter = q.Get("continuation-token")
	} else if !isV2 && q.Get("marker") != "" {
		startAfter = q.Get("marker")
	}

	// Collect all matching file keys and common prefixes
	type objEntry struct {
		key  string
		file *smartermail.FileItem
	}
	var allKeys []objEntry
	for davPath, fi := range tree.Files {
		k := strings.TrimPrefix(davPath, "/")
		if prefix != "" && !strings.HasPrefix(k, prefix) {
			continue
		}
		allKeys = append(allKeys, objEntry{key: k, file: fi})
	}
	sort.Slice(allKeys, func(i, j int) bool { return allKeys[i].key < allKeys[j].key })

	// Also include empty directories as common prefixes when delimiter == "/"
	commonPrefixSet := make(map[string]bool)
	if delimiter == "/" {
		for davDir := range tree.Folders {
			if davDir == "/" {
				continue
			}
			k := strings.TrimPrefix(davDir, "/") + "/"
			if prefix != "" && !strings.HasPrefix(k, prefix) {
				continue
			}
			if k == prefix {
				continue
			}
			rest := strings.TrimPrefix(k, prefix)
			if idx := strings.Index(rest, delimiter); idx >= 0 {
				cp := prefix + rest[:idx+len(delimiter)]
				if startAfter == "" || cp > startAfter {
					commonPrefixSet[cp] = true
				}
			}
		}
	}

	type xmlContent struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
		Size         int64  `xml:"Size"`
		StorageClass string `xml:"StorageClass"`
	}
	type xmlCommonPrefix struct {
		Prefix string `xml:"Prefix"`
	}

	var contents []xmlContent
	for _, item := range allKeys {
		if delimiter != "" {
			rest := strings.TrimPrefix(item.key, prefix)
			if idx := strings.Index(rest, delimiter); idx >= 0 {
				cp := prefix + rest[:idx+len(delimiter)]
				if startAfter == "" || cp > startAfter {
					commonPrefixSet[cp] = true
				}
				continue
			}
		}
		if startAfter != "" && item.key <= startAfter {
			continue
		}
		contents = append(contents, xmlContent{
			Key:          maybeEncodeS3Key(item.key, encodingType),
			LastModified: item.file.ModTime().Format("2006-01-02T15:04:05.000Z"),
			ETag:         objectETag(item.file),
			Size:         item.file.Size,
			StorageClass: "STANDARD",
		})
	}

	var sortedPrefixes []string
	for cp := range commonPrefixSet {
		sortedPrefixes = append(sortedPrefixes, cp)
	}
	sort.Strings(sortedPrefixes)

	// Enforce maxKeys across contents + commonPrefixes
	truncated := false
	nextToken := ""
	totalItems := len(contents) + len(sortedPrefixes)
	if totalItems > maxKeys {
		truncated = true
		if len(contents) >= maxKeys {
			if maxKeys > 0 {
				nextToken = contents[maxKeys-1].Key
			}
			contents = contents[:maxKeys]
			sortedPrefixes = nil
		} else {
			rem := maxKeys - len(contents)
			if rem > 0 {
				nextToken = sortedPrefixes[rem-1]
			}
			sortedPrefixes = sortedPrefixes[:rem]
		}
	}

	var commonPrefixes []xmlCommonPrefix
	for _, cp := range sortedPrefixes {
		commonPrefixes = append(commonPrefixes, xmlCommonPrefix{Prefix: maybeEncodeS3Key(cp, encodingType)})
	}

	if isV2 {
		type xmlListV2 struct {
			XMLName               xml.Name          `xml:"ListBucketResult"`
			Xmlns                 string            `xml:"xmlns,attr"`
			Name                  string            `xml:"Name"`
			Prefix                string            `xml:"Prefix"`
			Delimiter             string            `xml:"Delimiter,omitempty"`
			KeyCount              int               `xml:"KeyCount"`
			MaxKeys               int               `xml:"MaxKeys"`
			EncodingType          string            `xml:"EncodingType,omitempty"`
			IsTruncated           bool              `xml:"IsTruncated"`
			ContinuationToken     string            `xml:"ContinuationToken,omitempty"`
			NextContinuationToken string            `xml:"NextContinuationToken,omitempty"`
			Contents              []xmlContent      `xml:"Contents"`
			CommonPrefixes        []xmlCommonPrefix `xml:"CommonPrefixes"`
		}
		writeXML(w, http.StatusOK, xmlListV2{
			Xmlns:                 s3XMLNS,
			Name:                  bucket,
			Prefix:                maybeEncodeS3Key(prefix, encodingType),
			Delimiter:             delimiter,
			KeyCount:              len(contents) + len(commonPrefixes),
			MaxKeys:               maxKeys,
			EncodingType:          encodingType,
			IsTruncated:           truncated,
			ContinuationToken:     q.Get("continuation-token"),
			NextContinuationToken: nextToken,
			Contents:              contents,
			CommonPrefixes:        commonPrefixes,
		})
		return
	}

	type xmlListV1 struct {
		XMLName        xml.Name          `xml:"ListBucketResult"`
		Xmlns          string            `xml:"xmlns,attr"`
		Name           string            `xml:"Name"`
		Prefix         string            `xml:"Prefix"`
		Marker         string            `xml:"Marker"`
		NextMarker     string            `xml:"NextMarker,omitempty"`
		Delimiter      string            `xml:"Delimiter,omitempty"`
		MaxKeys        int               `xml:"MaxKeys"`
		EncodingType   string            `xml:"EncodingType,omitempty"`
		IsTruncated    bool              `xml:"IsTruncated"`
		Contents       []xmlContent      `xml:"Contents"`
		CommonPrefixes []xmlCommonPrefix `xml:"CommonPrefixes"`
	}
	writeXML(w, http.StatusOK, xmlListV1{
		Xmlns:          s3XMLNS,
		Name:           bucket,
		Prefix:         maybeEncodeS3Key(prefix, encodingType),
		Marker:         q.Get("marker"),
		NextMarker:     nextToken,
		Delimiter:      delimiter,
		MaxKeys:        maxKeys,
		EncodingType:   encodingType,
		IsTruncated:    truncated,
		Contents:       contents,
		CommonPrefixes: commonPrefixes,
	})
}

// --- Object handlers ---

func (h *Handler) handleHeadObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	tree, err := h.backend.GetTree(r.Context(), false)
	if err != nil {
		writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), "/"+bucket+"/"+key)
		return
	}

	davPath := "/" + strings.TrimLeft(key, "/")
	if fi, ok := tree.Files[davPath]; ok {
		w.Header().Set("Content-Type", detectContentType(fi.FileName))
		w.Header().Set("Content-Length", strconv.FormatInt(fi.Size, 10))
		w.Header().Set("Last-Modified", fi.ModTime().Format(http.TimeFormat))
		w.Header().Set("ETag", objectETag(fi))
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusOK)
		return
	}
	if strings.HasSuffix(key, "/") {
		dirPath := "/" + strings.Trim(key, "/")
		if _, ok := tree.Folders[dirPath]; ok {
			w.Header().Set("Content-Type", "application/x-directory")
			w.Header().Set("Content-Length", "0")
			w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
			w.WriteHeader(http.StatusOK)
			return
		}
	}
	w.WriteHeader(http.StatusNotFound)
}

func (h *Handler) handleGetObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	tree, err := h.backend.GetTree(r.Context(), false)
	if err != nil {
		writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), "/"+bucket+"/"+key)
		return
	}

	davPath := "/" + strings.TrimLeft(key, "/")
	fi, ok := tree.Files[davPath]
	if !ok {
		writeS3Error(w, http.StatusNotFound, "NoSuchKey", "The specified key does not exist.", "/"+bucket+"/"+key)
		return
	}

	resp, err := h.backend.DownloadFile(r.Context(), fi.ID, r.Header.Get("Range"))
	if err != nil {
		if errors.Is(err, smartermail.ErrNotFound) {
			h.backend.InvalidateTree()
			writeS3Error(w, http.StatusNotFound, "NoSuchKey", "The specified key does not exist.", "/"+bucket+"/"+key)
			return
		}
		writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), "/"+bucket+"/"+key)
		return
	}
	defer resp.Body.Close()

	ct := resp.Header.Get("Content-Type")
	if ct == "" || ct == "application/octet-stream" {
		ct = detectContentType(fi.FileName)
	}
	w.Header().Set("Content-Type", ct)
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		w.Header().Set("Content-Length", cl)
	}
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		w.Header().Set("Content-Range", cr)
	}
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Last-Modified", fi.ModTime().Format(http.TimeFormat))
	w.Header().Set("ETag", objectETag(fi))
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (h *Handler) handlePutObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	body, totalSize := unwrapBody(r)

	// Folder marker (e.g. key = "docs/" with 0 bytes)
	if strings.HasSuffix(key, "/") {
		dirPath := "/" + strings.Trim(key, "/")
		if dirPath != "/" {
			if _, err := h.backend.EnsureFolderPath(r.Context(), dirPath); err != nil {
				writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), "/"+bucket+"/"+key)
				return
			}
		}
		w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
		w.WriteHeader(http.StatusOK)
		return
	}

	parentDAV, fileName := splitKey(key)
	serverFolder, err := h.backend.EnsureFolderPath(r.Context(), parentDAV)
	if err != nil {
		writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), "/"+bucket+"/"+key)
		return
	}

	ct := r.Header.Get("Content-Type")
	if ct == "" {
		ct = detectContentType(fileName)
	}

	// Explicit 0-byte object (SmarterMail minFileSize=1 does not store 0-byte files).
	if totalSize == 0 {
		w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
		w.WriteHeader(http.StatusOK)
		return
	}

	// Known size > 0: direct streaming multi-threaded 2 MiB upload while computing MD5 on the fly.
	if totalSize > 0 {
		hasher := md5.New()
		tee := io.TeeReader(body, hasher)
		if err := h.backend.UploadStream(r.Context(), serverFolder, fileName, ct, totalSize, tee); err != nil {
			log.Printf("[s3] PutObject %s (%d bytes) error: %v", key, totalSize, err)
			writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), "/"+bucket+"/"+key)
			return
		}
		w.Header().Set("ETag", `"`+hex.EncodeToString(hasher.Sum(nil))+`"`)
		w.WriteHeader(http.StatusOK)
		return
	}

	// Unknown size: spool to temp file, compute MD5 & size, stream upload, and delete temp file.
	tmpFile, err := os.CreateTemp(h.store.Get().TempDir, "sms3-put-*")
	if err != nil {
		writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error(), "/"+bucket+"/"+key)
		return
	}
	tmpName := tmpFile.Name()
	defer func() {
		tmpFile.Close()
		_ = os.Remove(tmpName)
	}()

	hasher := md5.New()
	written, err := io.Copy(io.MultiWriter(tmpFile, hasher), body)
	if err != nil {
		writeS3Error(w, http.StatusBadRequest, "IncompleteBody", err.Error(), "/"+bucket+"/"+key)
		return
	}
	if written == 0 {
		w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
		w.WriteHeader(http.StatusOK)
		return
	}
	if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
		writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error(), "/"+bucket+"/"+key)
		return
	}
	if err := h.backend.UploadStream(r.Context(), serverFolder, fileName, ct, written, tmpFile); err != nil {
		log.Printf("[s3] PutObject %s (%d bytes spooled) error: %v", key, written, err)
		writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), "/"+bucket+"/"+key)
		return
	}
	w.Header().Set("ETag", `"`+hex.EncodeToString(hasher.Sum(nil))+`"`)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleCopyObject(w http.ResponseWriter, r *http.Request, dstBucket, dstKey, rawCopySrc string) {
	decoded, err := url.PathUnescape(strings.TrimPrefix(rawCopySrc, "/"))
	if err != nil {
		decoded = strings.TrimPrefix(rawCopySrc, "/")
	}
	// Strip optional ?versionId=...
	decoded, _, _ = strings.Cut(decoded, "?")
	srcBucket, srcKey, ok := strings.Cut(decoded, "/")
	if !ok || srcBucket != dstBucket || srcKey == "" {
		writeS3Error(w, http.StatusBadRequest, "InvalidArgument", "Invalid x-amz-copy-source", "/"+dstBucket+"/"+dstKey)
		return
	}

	tree, err := h.backend.GetTree(r.Context(), true)
	if err != nil {
		writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), "/"+dstBucket+"/"+dstKey)
		return
	}

	srcFile, exists := tree.Files["/"+strings.TrimLeft(srcKey, "/")]
	if !exists {
		writeS3Error(w, http.StatusNotFound, "NoSuchKey", "Copy source does not exist", "/"+srcBucket+"/"+srcKey)
		return
	}

	dstParentDAV, dstName := splitKey(dstKey)
	dstServerFolder, err := h.backend.EnsureFolderPath(r.Context(), dstParentDAV)
	if err != nil {
		writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), "/"+dstBucket+"/"+dstKey)
		return
	}

	resp, err := h.backend.DownloadFile(r.Context(), srcFile.ID, "")
	if err != nil {
		writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), "/"+srcBucket+"/"+srcKey)
		return
	}
	defer resp.Body.Close()

	size := srcFile.Size
	if size <= 0 && resp.ContentLength > 0 {
		size = resp.ContentLength
	}
	hasher := md5.New()
	if size > 0 {
		tee := io.TeeReader(resp.Body, hasher)
		if err := h.backend.UploadStream(r.Context(), dstServerFolder, dstName, detectContentType(dstName), size, tee); err != nil {
			writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), "/"+dstBucket+"/"+dstKey)
			return
		}
	}

	type xmlCopyResult struct {
		XMLName      xml.Name `xml:"CopyObjectResult"`
		Xmlns        string   `xml:"xmlns,attr"`
		LastModified string   `xml:"LastModified"`
		ETag         string   `xml:"ETag"`
	}
	writeXML(w, http.StatusOK, xmlCopyResult{
		Xmlns:        s3XMLNS,
		LastModified: time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		ETag:         `"` + hex.EncodeToString(hasher.Sum(nil)) + `"`,
	})
}

func (h *Handler) handleDeleteObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	tree, err := h.backend.GetTree(r.Context(), false)
	if err != nil {
		writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), "/"+bucket+"/"+key)
		return
	}

	davPath := "/" + strings.TrimLeft(key, "/")
	if fi, ok := tree.Files[davPath]; ok {
		if err := h.backend.DeleteFiles(r.Context(), []string{fi.ID}); err != nil {
			writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), "/"+bucket+"/"+key)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if strings.HasSuffix(key, "/") {
		dirPath := "/" + strings.Trim(key, "/")
		if folder, ok := tree.Folders[dirPath]; ok && dirPath != "/" {
			if err := h.backend.DeleteFolder(r.Context(), folder.Path); err != nil {
				writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), "/"+bucket+"/"+key)
				return
			}
		}
	}
	// S3 DeleteObject is idempotent (returns 204 even if key didn't exist)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleDeleteObjects(w http.ResponseWriter, r *http.Request, bucket string) {
	var req struct {
		Objects []struct {
			Key string `xml:"Key"`
		} `xml:"Object"`
	}
	body, _ := unwrapBody(r)
	if err := xml.NewDecoder(io.LimitReader(body, 4<<20)).Decode(&req); err != nil {
		writeS3Error(w, http.StatusBadRequest, "MalformedXML", err.Error(), "/"+bucket)
		return
	}

	tree, err := h.backend.GetTree(r.Context(), false)
	if err != nil {
		writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), "/"+bucket)
		return
	}

	var fileIDs []string
	var deletedKeys []string
	for _, obj := range req.Objects {
		davPath := "/" + strings.TrimLeft(obj.Key, "/")
		if fi, ok := tree.Files[davPath]; ok {
			fileIDs = append(fileIDs, fi.ID)
		}
		deletedKeys = append(deletedKeys, obj.Key)
	}

	if len(fileIDs) > 0 {
		if err := h.backend.DeleteFiles(r.Context(), fileIDs); err != nil {
			writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), "/"+bucket)
			return
		}
	}

	type xmlDeleted struct {
		Key string `xml:"Key"`
	}
	type xmlDeleteResult struct {
		XMLName xml.Name     `xml:"DeleteResult"`
		Xmlns   string       `xml:"xmlns,attr"`
		Deleted []xmlDeleted `xml:"Deleted"`
	}
	out := xmlDeleteResult{Xmlns: s3XMLNS}
	for _, k := range deletedKeys {
		out.Deleted = append(out.Deleted, xmlDeleted{Key: k})
	}
	writeXML(w, http.StatusOK, out)
}

// --- Multipart Upload handlers ---

func (h *Handler) uploadDir(uploadID string) (string, error) {
	if uploadID == "" || strings.ContainsAny(uploadID, `/\..`) {
		return "", fmt.Errorf("invalid uploadId")
	}
	return filepath.Join(h.store.Get().S3TempDir, uploadID), nil
}

func (h *Handler) handleCreateMultipartUpload(w http.ResponseWriter, r *http.Request, bucket, key string) {
	var rnd [16]byte
	_, _ = rand.Read(rnd[:])
	uploadID := hex.EncodeToString(rnd[:])

	dir, err := h.uploadDir(uploadID)
	if err != nil {
		writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error(), "/"+bucket+"/"+key)
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error(), "/"+bucket+"/"+key)
		return
	}

	ct := r.Header.Get("Content-Type")
	if ct == "" {
		ct = detectContentType(path.Base(key))
	}
	meta := multipartMeta{
		UploadID:    uploadID,
		Bucket:      bucket,
		Key:         key,
		ContentType: ct,
		CreatedAt:   time.Now().UTC(),
	}
	raw, _ := json.Marshal(meta)
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), raw, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error(), "/"+bucket+"/"+key)
		return
	}

	type xmlInitResult struct {
		XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
		Xmlns    string   `xml:"xmlns,attr"`
		Bucket   string   `xml:"Bucket"`
		Key      string   `xml:"Key"`
		UploadId string   `xml:"UploadId"`
	}
	writeXML(w, http.StatusOK, xmlInitResult{
		Xmlns:    s3XMLNS,
		Bucket:   bucket,
		Key:      key,
		UploadId: uploadID,
	})
}

func (h *Handler) loadMultipartMeta(uploadID, bucket, key string) (*multipartMeta, string, error) {
	dir, err := h.uploadDir(uploadID)
	if err != nil {
		return nil, "", err
	}
	raw, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return nil, "", err
	}
	var meta multipartMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, "", err
	}
	if meta.Bucket != bucket || meta.Key != key {
		return nil, "", fmt.Errorf("uploadId does not match bucket/key")
	}
	return &meta, dir, nil
}

func (h *Handler) handleUploadPart(w http.ResponseWriter, r *http.Request, bucket, key, uploadID, partNumStr string) {
	partNum, err := strconv.Atoi(partNumStr)
	if err != nil || partNum < 1 || partNum > 10000 {
		writeS3Error(w, http.StatusBadRequest, "InvalidArgument", "Invalid partNumber", "/"+bucket+"/"+key)
		return
	}

	_, dir, err := h.loadMultipartMeta(uploadID, bucket, key)
	if err != nil {
		writeS3Error(w, http.StatusNotFound, "NoSuchUpload", "The specified upload does not exist.", "/"+bucket+"/"+key)
		return
	}

	partPath := filepath.Join(dir, fmt.Sprintf("part-%05d.bin", partNum))
	tmpPath := partPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error(), "/"+bucket+"/"+key)
		return
	}

	body, _ := unwrapBody(r)
	hasher := md5.New()
	_, copyErr := io.Copy(io.MultiWriter(f, hasher), body)
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(tmpPath)
		writeS3Error(w, http.StatusBadRequest, "IncompleteBody", "Failed writing upload part", "/"+bucket+"/"+key)
		return
	}
	if err := os.Rename(tmpPath, partPath); err != nil {
		_ = os.Remove(tmpPath)
		writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error(), "/"+bucket+"/"+key)
		return
	}

	etagHex := hex.EncodeToString(hasher.Sum(nil))
	_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("part-%05d.etag", partNum)), []byte(etagHex), 0o600)

	w.Header().Set("ETag", `"`+etagHex+`"`)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleListMultipartUploads(w http.ResponseWriter, bucket string) {
	type xmlUpload struct {
		Key       string `xml:"Key"`
		UploadId  string `xml:"UploadId"`
		Initiated string `xml:"Initiated"`
	}
	type xmlListUploads struct {
		XMLName xml.Name    `xml:"ListMultipartUploadsResult"`
		Xmlns   string      `xml:"xmlns,attr"`
		Bucket  string      `xml:"Bucket"`
		Uploads []xmlUpload `xml:"Upload"`
	}
	out := xmlListUploads{Xmlns: s3XMLNS, Bucket: bucket}
	entries, err := os.ReadDir(h.store.Get().S3TempDir)
	if err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(h.store.Get().S3TempDir, e.Name(), "meta.json"))
			if err != nil {
				continue
			}
			var meta multipartMeta
			if json.Unmarshal(raw, &meta) == nil && meta.Bucket == bucket {
				out.Uploads = append(out.Uploads, xmlUpload{
					Key:       meta.Key,
					UploadId:  meta.UploadID,
					Initiated: meta.CreatedAt.Format("2006-01-02T15:04:05.000Z"),
				})
			}
		}
	}
	writeXML(w, http.StatusOK, out)
}

func (h *Handler) handleListParts(w http.ResponseWriter, bucket, key, uploadID string) {
	_, dir, err := h.loadMultipartMeta(uploadID, bucket, key)
	if err != nil {
		writeS3Error(w, http.StatusNotFound, "NoSuchUpload", "The specified upload does not exist.", "/"+bucket+"/"+key)
		return
	}

	parts := listStoredParts(dir)
	type xmlPart struct {
		PartNumber   int    `xml:"PartNumber"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
		Size         int64  `xml:"Size"`
	}
	type xmlListParts struct {
		XMLName     xml.Name  `xml:"ListPartsResult"`
		Xmlns       string    `xml:"xmlns,attr"`
		Bucket      string    `xml:"Bucket"`
		Key         string    `xml:"Key"`
		UploadId    string    `xml:"UploadId"`
		IsTruncated bool      `xml:"IsTruncated"`
		Parts       []xmlPart `xml:"Part"`
	}
	out := xmlListParts{Xmlns: s3XMLNS, Bucket: bucket, Key: key, UploadId: uploadID}
	for _, p := range parts {
		out.Parts = append(out.Parts, xmlPart{
			PartNumber:   p.PartNumber,
			LastModified: p.ModTime.Format("2006-01-02T15:04:05.000Z"),
			ETag:         `"` + p.ETag + `"`,
			Size:         p.Size,
		})
	}
	writeXML(w, http.StatusOK, out)
}

func (h *Handler) handleCompleteMultipartUpload(w http.ResponseWriter, r *http.Request, bucket, key, uploadID string) {
	meta, dir, err := h.loadMultipartMeta(uploadID, bucket, key)
	if err != nil {
		writeS3Error(w, http.StatusNotFound, "NoSuchUpload", "The specified upload does not exist.", "/"+bucket+"/"+key)
		return
	}

	var req struct {
		Parts []struct {
			PartNumber int    `xml:"PartNumber"`
			ETag       string `xml:"ETag"`
		} `xml:"Part"`
	}
	body, _ := unwrapBody(r)
	if err := xml.NewDecoder(io.LimitReader(body, 4<<20)).Decode(&req); err != nil {
		writeS3Error(w, http.StatusBadRequest, "MalformedXML", err.Error(), "/"+bucket+"/"+key)
		return
	}
	if len(req.Parts) == 0 {
		writeS3Error(w, http.StatusBadRequest, "MalformedXML", "No parts listed in CompleteMultipartUpload", "/"+bucket+"/"+key)
		return
	}

	sort.Slice(req.Parts, func(i, j int) bool { return req.Parts[i].PartNumber < req.Parts[j].PartNumber })

	// Open all part files and compute exact totalSize + standard S3 composite ETag.
	var (
		totalSize int64
		partFiles []*os.File
		readers   []io.Reader
		md5Concat = md5.New()
	)
	closeParts := func() {
		for _, f := range partFiles {
			_ = f.Close()
		}
	}

	for _, rp := range req.Parts {
		partPath := filepath.Join(dir, fmt.Sprintf("part-%05d.bin", rp.PartNumber))
		etagPath := filepath.Join(dir, fmt.Sprintf("part-%05d.etag", rp.PartNumber))

		storedETagBytes, err := os.ReadFile(etagPath)
		if err != nil {
			closeParts()
			writeS3Error(w, http.StatusBadRequest, "InvalidPart", fmt.Sprintf("Part %d not found", rp.PartNumber), "/"+bucket+"/"+key)
			return
		}
		storedETag := strings.TrimSpace(string(storedETagBytes))
		reqETag := strings.Trim(strings.TrimSpace(rp.ETag), `"`)
		if reqETag != "" && !strings.EqualFold(reqETag, storedETag) {
			closeParts()
			writeS3Error(w, http.StatusBadRequest, "InvalidPart", fmt.Sprintf("ETag mismatch for part %d", rp.PartNumber), "/"+bucket+"/"+key)
			return
		}
		if rawMD5, err := hex.DecodeString(storedETag); err == nil {
			md5Concat.Write(rawMD5)
		}

		f, err := os.Open(partPath)
		if err != nil {
			closeParts()
			writeS3Error(w, http.StatusBadRequest, "InvalidPart", fmt.Sprintf("Part %d unreadable", rp.PartNumber), "/"+bucket+"/"+key)
			return
		}
		st, err := f.Stat()
		if err != nil {
			f.Close()
			closeParts()
			writeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error(), "/"+bucket+"/"+key)
			return
		}
		totalSize += st.Size()
		partFiles = append(partFiles, f)
		readers = append(readers, f)
	}

	parentDAV, fileName := splitKey(key)
	serverFolder, err := h.backend.EnsureFolderPath(r.Context(), parentDAV)
	if err != nil {
		closeParts()
		writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), "/"+bucket+"/"+key)
		return
	}

	var uploadErr error
	if totalSize > 0 {
		uploadErr = h.backend.UploadStream(r.Context(), serverFolder, fileName, meta.ContentType, totalSize, io.MultiReader(readers...))
	}
	closeParts()

	if uploadErr != nil {
		log.Printf("[s3] CompleteMultipartUpload %s (%d bytes) error: %v", key, totalSize, uploadErr)
		writeS3Error(w, http.StatusBadGateway, "InternalError", uploadErr.Error(), "/"+bucket+"/"+key)
		return
	}

	// Clean up temp part directory immediately after confirmed upload!
	_ = os.RemoveAll(dir)

	finalETag := fmt.Sprintf(`"%s-%d"`, hex.EncodeToString(md5Concat.Sum(nil)), len(req.Parts))
	type xmlCompleteResult struct {
		XMLName  xml.Name `xml:"CompleteMultipartUploadResult"`
		Xmlns    string   `xml:"xmlns,attr"`
		Location string   `xml:"Location"`
		Bucket   string   `xml:"Bucket"`
		Key      string   `xml:"Key"`
		ETag     string   `xml:"ETag"`
	}
	writeXML(w, http.StatusOK, xmlCompleteResult{
		Xmlns:    s3XMLNS,
		Location: "/" + bucket + "/" + key,
		Bucket:   bucket,
		Key:      key,
		ETag:     finalETag,
	})
}

func (h *Handler) handleAbortMultipartUpload(w http.ResponseWriter, bucket, key, uploadID string) {
	_, dir, err := h.loadMultipartMeta(uploadID, bucket, key)
	if err == nil {
		_ = os.RemoveAll(dir)
	}
	w.WriteHeader(http.StatusNoContent)
}

func listStoredParts(dir string) []partInfo {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []partInfo
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "part-") || !strings.HasSuffix(name, ".bin") {
			continue
		}
		numStr := strings.TrimSuffix(strings.TrimPrefix(name, "part-"), ".bin")
		num, err := strconv.Atoi(numStr)
		if err != nil {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		etagBytes, _ := os.ReadFile(filepath.Join(dir, fmt.Sprintf("part-%05d.etag", num)))
		out = append(out, partInfo{
			PartNumber: num,
			ETag:       strings.TrimSpace(string(etagBytes)),
			Size:       info.Size(),
			ModTime:    info.ModTime().UTC(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PartNumber < out[j].PartNumber })
	return out
}

// --- Helpers ---

func splitKey(key string) (parentDAV, fileName string) {
	clean := strings.TrimLeft(key, "/")
	if !strings.Contains(clean, "/") {
		return "/", clean
	}
	dir := path.Dir(clean)
	base := path.Base(clean)
	if dir == "." || dir == "/" {
		return "/", base
	}
	return "/" + strings.Trim(dir, "/"), base
}

func objectETag(f *smartermail.FileItem) string {
	sum := md5.Sum([]byte(fmt.Sprintf("%s:%d:%d", f.ID, f.Size, f.ModTime().Unix())))
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func detectContentType(fileName string) string {
	if ct := mime.TypeByExtension(filepath.Ext(fileName)); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

func maybeEncodeS3Key(key, encodingType string) string {
	if strings.EqualFold(encodingType, "url") {
		segs := strings.Split(key, "/")
		for i, s := range segs {
			segs[i] = url.QueryEscape(s)
		}
		return strings.Join(segs, "/")
	}
	return key
}

func writeXML(w http.ResponseWriter, status int, v any) {
	out, err := xml.MarshalIndent(v, "", "  ")
	if err != nil {
		http.Error(w, "XML marshal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(xml.Header))
	_, _ = w.Write(out)
}

func writeS3Error(w http.ResponseWriter, status int, code, message, resource string) {
	type xmlErr struct {
		XMLName  xml.Name `xml:"Error"`
		Code     string   `xml:"Code"`
		Message  string   `xml:"Message"`
		Resource string   `xml:"Resource"`
	}
	writeXML(w, status, xmlErr{
		Code:     code,
		Message:  message,
		Resource: resource,
	})
}
