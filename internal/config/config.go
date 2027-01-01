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
)

// Config holds all runtime configuration.
type Config struct {
	// SmarterMail connection settings
	SmarterMailURL      string `json:"smartermailUrl"`
	SmarterMailUsername string `json:"smartermailUsername"`
	SmarterMailPassword string `json:"smartermailPassword"`
	HideSystemFolders   bool   `json:"hideSystemFolders"`

	// WebDAV & Admin settings
	ListenAddr       string        `json:"-"`
	ConfigFile       string        `json:"-"`
	WebDAVUsername   string        `json:"webdavUsername"`
	WebDAVPassword   string        `json:"webdavPassword"`
	ReadOnly         bool          `json:"readOnly"`
	CacheTTL         time.Duration `json:"cacheTtl"`
	QuotaCacheTTL    time.Duration `json:"quotaCacheTtl"`
	ChunkSize        int64         `json:"chunkSize"`
	UploadMaxRetries int           `json:"uploadMaxRetries"`
	TempDir          string        `json:"-"`
	HTTPTimeout      time.Duration `json:"-"`
	UploadTimeout    time.Duration `json:"-"`
	InsecureSkipTLS  bool          `json:"insecureSkipTls"`
	Debug            bool          `json:"debug"`
}

// IsConfigured reports whether SmarterMail credentials are filled in.
func (c Config) IsConfigured() bool {
	return strings.TrimSpace(c.SmarterMailURL) != "" &&
		strings.TrimSpace(c.SmarterMailUsername) != "" &&
		c.SmarterMailPassword != ""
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
	cfg := Config{
		SmarterMailURL:      strings.TrimRight(strings.TrimSpace(getEnv("SMARTERMAIL_URL", "https://us2.workspace.org")), "/"),
		SmarterMailUsername: strings.TrimSpace(os.Getenv("SMARTERMAIL_USERNAME")),
		SmarterMailPassword: os.Getenv("SMARTERMAIL_PASSWORD"),
		HideSystemFolders:   getEnvBool("SMARTERMAIL_HIDE_SYSTEM_FOLDERS", true),

		ListenAddr:       getEnv("LISTEN_ADDR", ":8080"),
		ConfigFile:       getEnv("CONFIG_FILE", "/data/config.json"),
		WebDAVUsername:   os.Getenv("WEBDAV_USERNAME"),
		WebDAVPassword:   os.Getenv("WEBDAV_PASSWORD"),
		ReadOnly:         getEnvBool("WEBDAV_READ_ONLY", false),
		CacheTTL:         getEnvDuration("CACHE_TTL", 15*time.Second),
		QuotaCacheTTL:    getEnvDuration("QUOTA_CACHE_TTL", 60*time.Second),
		ChunkSize:        getEnvInt64("UPLOAD_CHUNK_SIZE", DefaultChunkSize),
		UploadMaxRetries: int(getEnvInt64("UPLOAD_MAX_RETRIES", 5)),
		TempDir:          getEnv("TEMP_DIR", os.TempDir()),
		HTTPTimeout:      getEnvDuration("HTTP_TIMEOUT", 60*time.Second),
		UploadTimeout:    getEnvDuration("UPLOAD_CHUNK_TIMEOUT", 120*time.Second),
		InsecureSkipTLS:  getEnvBool("INSECURE_SKIP_TLS", false),
		Debug:            getEnvBool("DEBUG", false),
	}

	if cfg.ConfigFile != "" {
		if raw, err := os.ReadFile(cfg.ConfigFile); err == nil && len(raw) > 0 {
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
