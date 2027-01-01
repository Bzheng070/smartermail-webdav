package admin

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"smartermail-webdav/internal/config"
	"smartermail-webdav/internal/smartermail"
)

//go:embed index.html
var indexHTML []byte

// SessionResetter clears cached SmarterMail tokens/tree after config updates.
type SessionResetter interface {
	ResetSession()
}

// ConnectionTester tests SmarterMail connectivity for a candidate config.
type ConnectionTester func(ctx context.Context, cfg config.Config) (*smartermail.ConnectionTestResult, error)

// Handler serves the Web Admin UI under /_admin.
type Handler struct {
	store    *config.Store
	resetter SessionResetter
	tester   ConnectionTester
}

// NewHandler creates an Admin UI HTTP handler.
func NewHandler(store *config.Store, resetter SessionResetter) *Handler {
	return &Handler{
		store:    store,
		resetter: resetter,
		tester:   smartermail.TestConnection,
	}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.checkAuth(r) {
		w.Header().Set("WWW-Authenticate", `Basic realm="SmarterMail WebDAV Admin"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	switch {
	case (r.URL.Path == "/_admin" || r.URL.Path == "/_admin/") && r.Method == http.MethodGet:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(indexHTML)

	case r.URL.Path == "/_admin/api/config" && r.Method == http.MethodGet:
		h.handleGetConfig(w)

	case r.URL.Path == "/_admin/api/config" && r.Method == http.MethodPost:
		h.handleSaveConfig(w, r)

	case r.URL.Path == "/_admin/api/test" && r.Method == http.MethodPost:
		h.handleTest(w, r)

	case r.URL.Path == "/_admin/api/status" && r.Method == http.MethodGet:
		h.handleStatus(w, r)

	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) checkAuth(r *http.Request) bool {
	cfg := h.store.Get()
	// Allow open first-time setup before a WebDAV/Admin credential is configured.
	if cfg.WebDAVUsername == "" && cfg.WebDAVPassword == "" {
		return true
	}
	user, pass, ok := r.BasicAuth()
	if !ok {
		return false
	}
	userOK := subtle.ConstantTimeCompare([]byte(user), []byte(cfg.WebDAVUsername)) == 1
	passOK := subtle.ConstantTimeCompare([]byte(pass), []byte(cfg.WebDAVPassword)) == 1
	return userOK && passOK
}

type configPayload struct {
	SmarterMailURL      string `json:"smartermailUrl"`
	SmarterMailUsername string `json:"smartermailUsername"`
	SmarterMailPassword string `json:"smartermailPassword"`
	WebDAVUsername      string `json:"webdavUsername"`
	WebDAVPassword      string `json:"webdavPassword"`
	HideSystemFolders   bool   `json:"hideSystemFolders"`
	ReadOnly            bool   `json:"readOnly"`
	Debug               bool   `json:"debug"`
	CacheTTLSeconds     int    `json:"cacheTtlSeconds"`
	ChunkSizeMiB        int    `json:"chunkSizeMiB"`
	UploadConcurrency   int    `json:"uploadConcurrency"`
	VerifyUpload        bool   `json:"verifyUpload"`

	S3Enabled   bool   `json:"s3Enabled"`
	S3Bucket    string `json:"s3Bucket"`
	S3Region    string `json:"s3Region"`
	S3AccessKey string `json:"s3AccessKey"`
	S3SecretKey string `json:"s3SecretKey"`
}

func (h *Handler) handleGetConfig(w http.ResponseWriter) {
	cfg := h.store.Get()
	chunkMiB := int(cfg.ChunkSize / (1024 * 1024))
	if chunkMiB < 1 {
		chunkMiB = 2
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"smartermailUrl":         cfg.SmarterMailURL,
		"smartermailUsername":    cfg.SmarterMailUsername,
		"hasSmarterMailPassword": cfg.SmarterMailPassword != "",
		"webdavUsername":         cfg.WebDAVUsername,
		"hasWebDAVPassword":      cfg.WebDAVPassword != "",
		"hasWebDAVAuth":          cfg.WebDAVUsername != "" || cfg.WebDAVPassword != "",
		"isConfigured":           cfg.IsConfigured(),
		"hideSystemFolders":      cfg.HideSystemFolders,
		"readOnly":               cfg.ReadOnly,
		"debug":                  cfg.Debug,
		"cacheTtlSeconds":        int(cfg.CacheTTL.Seconds()),
		"chunkSizeMiB":           chunkMiB,
		"uploadConcurrency":      cfg.UploadConcurrency,
		"verifyUpload":           cfg.VerifyUpload,
		"s3Enabled":              cfg.S3Enabled,
		"s3Ready":                cfg.IsS3Ready(),
		"s3Bucket":               cfg.S3Bucket,
		"s3Region":               cfg.S3Region,
		"s3AccessKey":            cfg.S3AccessKey,
		"hasS3SecretKey":         cfg.S3SecretKey != "",
	})
}

func (h *Handler) buildCandidate(req configPayload) config.Config {
	cur := h.store.Get()
	next := cur

	if u := strings.TrimSpace(req.SmarterMailURL); u != "" {
		next.SmarterMailURL = u
	}
	next.SmarterMailUsername = strings.TrimSpace(req.SmarterMailUsername)
	if req.SmarterMailPassword != "" {
		next.SmarterMailPassword = req.SmarterMailPassword
	}
	next.WebDAVUsername = strings.TrimSpace(req.WebDAVUsername)
	if req.WebDAVPassword != "" {
		next.WebDAVPassword = req.WebDAVPassword
	}
	next.HideSystemFolders = req.HideSystemFolders
	next.ReadOnly = req.ReadOnly
	next.Debug = req.Debug
	if req.CacheTTLSeconds >= 0 && req.CacheTTLSeconds <= 3600 {
		next.CacheTTL = time.Duration(req.CacheTTLSeconds) * time.Second
	}
	if req.ChunkSizeMiB >= 1 && req.ChunkSizeMiB <= 64 {
		next.ChunkSize = int64(req.ChunkSizeMiB) * 1024 * 1024
	}
	if req.UploadConcurrency >= 1 && req.UploadConcurrency <= 16 {
		next.UploadConcurrency = req.UploadConcurrency
	}
	next.VerifyUpload = req.VerifyUpload

	next.S3Enabled = req.S3Enabled
	if b := strings.TrimSpace(req.S3Bucket); b != "" {
		next.S3Bucket = b
	}
	if r := strings.TrimSpace(req.S3Region); r != "" {
		next.S3Region = r
	}
	next.S3AccessKey = strings.TrimSpace(req.S3AccessKey)
	if req.S3SecretKey != "" {
		next.S3SecretKey = req.S3SecretKey
	}

	next.Normalize()
	return next
}

func (h *Handler) handleSaveConfig(w http.ResponseWriter, r *http.Request) {
	var req configPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "請求 JSON 格式錯誤"})
		return
	}

	prev := h.store.Get()
	next := h.buildCandidate(req)
	if !next.IsConfigured() {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "請填寫完整的 SmarterMail 網址、帳號與密碼"})
		return
	}

	if err := h.store.Update(next); err != nil {
		log.Printf("[admin] save config error: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if h.resetter != nil {
		h.resetter.ResetSession()
	}

	authChanged := prev.WebDAVUsername != next.WebDAVUsername || prev.WebDAVPassword != next.WebDAVPassword
	log.Printf("[admin] configuration updated via Web UI (smartermail=%s user=%s concurrency=%d verify=%v s3Ready=%v)",
		next.SmarterMailURL, next.SmarterMailUsername, next.UploadConcurrency, next.VerifyUpload, next.IsS3Ready())

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"authChanged": authChanged,
	})
}

func (h *Handler) handleTest(w http.ResponseWriter, r *http.Request) {
	var req configPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "請求 JSON 格式錯誤"})
		return
	}

	candidate := h.buildCandidate(req)
	if !candidate.IsConfigured() {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "請填寫 SmarterMail 網址、帳號與密碼"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	res, err := h.tester(ctx, candidate)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"username":    res.Username,
		"folderCount": res.FolderCount,
		"fileCount":   res.FileCount,
		"diskUsage":   res.DiskUsage,
	})
}

func (h *Handler) handleStatus(w http.ResponseWriter, r *http.Request) {
	cfg := h.store.Get()
	if !cfg.IsConfigured() {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "尚未設定 SmarterMail 帳號密碼"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	res, err := h.tester(ctx, cfg)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"username":    res.Username,
		"folderCount": res.FolderCount,
		"fileCount":   res.FileCount,
		"diskUsage":   res.DiskUsage,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
