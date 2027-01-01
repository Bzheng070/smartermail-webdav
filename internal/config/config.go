package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultChunkSize matches SmarterMail's Resumable.js chunkSize (2 MiB).
	DefaultChunkSize = 2 * 1024 * 1024
	// DefaultUploadConcurrency uploads 3 chunks concurrently by default for high throughput over WAN.
	DefaultUploadConcurrency = 3
)

// Config holds all runtime configuration.
type Config struct {
	// SmarterMail connection settings
	SmarterMailURL      string `json:"smartermailUrl"`
	SmarterMailUsername string `json:"smartermailUsername"`
	SmarterMailPassword string `json:"smartermailPassword"`
	HideSystemFolders   bool   `json:"hideSystemFolders"`

	// WebDAV & Admin settings
	ListenAddr        string        `json:"-"`
	ConfigFile        string        `json:"-"`
	WebDAVUsername    string        `json:"webdavUsername"`
	WebDAVPassword    string        `json:"webdavPassword"`
	ReadOnly          bool          `json:"readOnly"`
	CacheTTL          time.Duration `json:"cacheTtl"`
	QuotaCacheTTL     time.Duration `json:"quotaCacheTtl"`
	ChunkSize         int64         `json:"chunkSize"`
	UploadConcurrency int           `json:"uploadConcurrency"`
	VerifyUpload      bool          `json:"verifyUpload"`
	UploadMaxRetries  int           `json:"uploadMaxRetries"`
	TempDir           string        `json:"-"`
	HTTPTimeout       time.Duration `json:"-"`
	UploadTimeout     time.Duration `json:"-"`
	InsecureSkipTLS   bool          `json:"insecureSkipTls"`
	Debug             bool          `json:"debug"`

	// S3-compatible gateway settings
	S3Enabled    bool   `json:"s3Enabled"`
	S3ListenAddr string `json:"-"`
	S3Bucket     string `json:"s3Bucket"`
	S3AccessKey  string `json:"s3AccessKey"`
	S3SecretKey  string `json:"s3SecretKey"`
	S3Region     string `json:"s3Region"`
	S3TempDir    string `json:"-"`
}

// IsConfigured reports whether SmarterMail credentials are filled in.
func (c Config) IsConfigured() bool {
	return strings.TrimSpace(c.SmarterMailURL) != "" &&
		strings.TrimSpace(c.SmarterMailUsername) != "" &&
		c.SmarterMailPassword != ""
}

// IsS3Ready reports whether S3 gateway is enabled and has credentials configured.
func (c Config) IsS3Ready() bool {
	return c.S3Enabled && c.IsConfigured() &&
		strings.TrimSpace(c.S3AccessKey) != "" &&
		c.S3SecretKey != ""
}

// Normalize sanitizes fields and fills defaults.
func (c *Config) Normalize() {
	c.SmarterMailURL = strings.TrimRight(strings.TrimSpace(c.SmarterMailURL), "/")
	if c.SmarterMailURL == "" {
		c.SmarterMailURL = "https://us2.workspace.org"
	}
	c.SmarterMailUsername = strings.TrimSpace(c.SmarterMailUsername)
	c.WebDAVUsername = strings.TrimSpace(c.WebDAVUsername)
	if c.ListenAddr == "" {
		c.ListenAddr = ":8080"
	}
	if c.ChunkSize <= 0 {
		c.ChunkSize = DefaultChunkSize
	}
	if c.UploadConcurrency <= 0 {
		c.UploadConcurrency = DefaultUploadConcurrency
	}
	if c.UploadConcurrency > 16 {
		c.UploadConcurrency = 16
	}
	if c.UploadMaxRetries < 0 {
		c.UploadMaxRetries = 0
	}
	if c.CacheTTL < 0 {
		c.CacheTTL = 15 * time.Second
	}
	if c.QuotaCacheTTL < 0 {
		c.QuotaCacheTTL = 60 * time.Second
	}
	if c.TempDir == "" {
		c.TempDir = os.TempDir()
	}
	if c.HTTPTimeout <= 0 {
		c.HTTPTimeout = 60 * time.Second
	}
	if c.UploadTimeout <= 0 {
		c.UploadTimeout = 120 * time.Second
	}

	if c.S3ListenAddr == "" {
		c.S3ListenAddr = ":9000"
	}
	c.S3Bucket = strings.ToLower(strings.TrimSpace(c.S3Bucket))
	if c.S3Bucket == "" {
		c.S3Bucket = "smartermail"
	}
	c.S3AccessKey = strings.TrimSpace(c.S3AccessKey)
	c.S3Region = strings.TrimSpace(c.S3Region)
	if c.S3Region == "" {
		c.S3Region = "us-east-1"
	}
	if c.S3TempDir == "" {
		c.S3TempDir = filepath.Join(c.TempDir, "s3parts")
	}
}

// Store manages thread-safe reading and atomic persistence of Config.
type Store struct {
	mu  sync.RWMutex
	cfg Config
}

// NewStore creates a Store initialized with cfg.
func NewStore(cfg Config) *Store {
	cfg.Normalize()
	return &Store{cfg: cfg}
}

// Get returns a snapshot copy of the current configuration.
func (s *Store) Get() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// Update replaces the live config and persists it to ConfigFile if configured.
func (s *Store) Update(next Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Preserve runtime-only fields from the existing config.
	if next.ListenAddr == "" {
		next.ListenAddr = s.cfg.ListenAddr
	}
	if next.ConfigFile == "" {
		next.ConfigFile = s.cfg.ConfigFile
	}
	if next.TempDir == "" {
		next.TempDir = s.cfg.TempDir
	}
	if next.HTTPTimeout <= 0 {
		next.HTTPTimeout = s.cfg.HTTPTimeout
	}
	if next.UploadTimeout <= 0 {
		next.UploadTimeout = s.cfg.UploadTimeout
	}
	if next.S3ListenAddr == "" {
		next.S3ListenAddr = s.cfg.S3ListenAddr
	}
	if next.S3TempDir == "" {
		next.S3TempDir = s.cfg.S3TempDir
	}
	next.Normalize()

	if next.ConfigFile != "" {
		if err := saveConfigFile(next.ConfigFile, next); err != nil {
			return err
		}
	}
	s.cfg = next
	return nil
}

// LoadFromEnvAndFile loads initial defaults from environment variables, then overlays
// persisted settings from CONFIG_FILE (if present) so changes saved in the Web UI survive restarts.
func LoadFromEnvAndFile() (*Store, error) {
	tempDir := getEnv("TEMP_DIR", os.TempDir())
	cfg := Config{
		SmarterMailURL:      strings.TrimRight(strings.TrimSpace(getEnv("SMARTERMAIL_URL", "https://us2.workspace.org")), "/"),
		SmarterMailUsername: strings.TrimSpace(os.Getenv("SMARTERMAIL_USERNAME")),
		SmarterMailPassword: os.Getenv("SMARTERMAIL_PASSWORD"),
		HideSystemFolders:   getEnvBool("SMARTERMAIL_HIDE_SYSTEM_FOLDERS", true),

		ListenAddr:        getEnv("LISTEN_ADDR", ":8080"),
		ConfigFile:        getEnv("CONFIG_FILE", "/data/config.json"),
		WebDAVUsername:    os.Getenv("WEBDAV_USERNAME"),
		WebDAVPassword:    os.Getenv("WEBDAV_PASSWORD"),
		ReadOnly:          getEnvBool("WEBDAV_READ_ONLY", false),
		CacheTTL:          getEnvDuration("CACHE_TTL", 15*time.Second),
		QuotaCacheTTL:     getEnvDuration("QUOTA_CACHE_TTL", 60*time.Second),
		ChunkSize:         getEnvInt64("UPLOAD_CHUNK_SIZE", DefaultChunkSize),
		UploadConcurrency: int(getEnvInt64("UPLOAD_CONCURRENCY", DefaultUploadConcurrency)),
		VerifyUpload:      getEnvBool("VERIFY_UPLOAD", true),
		UploadMaxRetries:  int(getEnvInt64("UPLOAD_MAX_RETRIES", 5)),
		TempDir:           tempDir,
		HTTPTimeout:       getEnvDuration("HTTP_TIMEOUT", 60*time.Second),
		UploadTimeout:     getEnvDuration("UPLOAD_CHUNK_TIMEOUT", 120*time.Second),
		InsecureSkipTLS:   getEnvBool("INSECURE_SKIP_TLS", false),
		Debug:             getEnvBool("DEBUG", false),

		S3Enabled:    getEnvBool("S3_ENABLED", true),
		S3ListenAddr: getEnv("S3_LISTEN_ADDR", ":9000"),
		S3Bucket:     getEnv("S3_BUCKET", "smartermail"),
		S3AccessKey:  os.Getenv("S3_ACCESS_KEY"),
		S3SecretKey:  os.Getenv("S3_SECRET_KEY"),
		S3Region:     getEnv("S3_REGION", "us-east-1"),
		S3TempDir:    getEnv("S3_TEMP_DIR", filepath.Join(tempDir, "s3parts")),
	}

	if cfg.ConfigFile != "" {
		if raw, err := os.ReadFile(cfg.ConfigFile); err == nil && len(raw) > 0 {
			// Unmarshal over defaults so newly added fields (like VerifyUpload, S3Enabled) keep sensible defaults if absent in old JSON.
			if err := json.Unmarshal(raw, &cfg); err != nil {
				return nil, fmt.Errorf("parse %s: %w", cfg.ConfigFile, err)
			}
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read %s: %w", cfg.ConfigFile, err)
		}
	}

	cfg.Normalize()
	return NewStore(cfg), nil
}

func saveConfigFile(filePath string, cfg Config) error {
	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config dir %s: %w", dir, err)
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmpPath := filePath + ".tmp"
	if err := os.WriteFile(tmpPath, raw, 0o600); err != nil {
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := os.Rename(tmpPath, filePath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("commit config file: %w", err)
	}
	return nil
}

func getEnv(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}

func getEnvBool(key string, fallback bool) bool {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback
	}
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		return fallback
	}
	return b
}

func getEnvInt64(key string, fallback int64) int64 {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return fallback
	}
	return n
}

func getEnvDuration(key string, fallback time.Duration) time.Duration {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil {
		return fallback
	}
	return d
}
