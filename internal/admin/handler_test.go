package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"smartermail-webdav/internal/config"
	"smartermail-webdav/internal/smartermail"
)

type fakeResetter struct {
	count atomic.Int32
}

func (f *fakeResetter) ResetSession() { f.count.Add(1) }

func TestAdminSetupPersistenceAndAuthLockdown(t *testing.T) {
	cfgFile := filepath.Join(t.TempDir(), "config.json")
	store := config.NewStore(config.Config{
		SmarterMailURL: "https://us2.workspace.org",
		ConfigFile:     cfgFile,
	})
	resetter := &fakeResetter{}
	h := NewHandler(store, resetter)
	h.tester = func(ctx context.Context, cfg config.Config) (*smartermail.ConnectionTestResult, error) {
		return &smartermail.ConnectionTestResult{
			Username:    cfg.SmarterMailUsername,
			FolderCount: 3,
			FileCount:   12,
			DiskUsage:   &smartermail.DiskUsage{Allowed: 1000, Used: 250},
		}, nil
	}

	srv := httptest.NewServer(h)
	defer srv.Close()

	// 1. First-time setup: /_admin HTML accessible without auth before WebDAV password is set
	res, err := http.Get(srv.URL + "/_admin")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("GET /_admin status=%d want 200", res.StatusCode)
	}

	// 2. Save SmarterMail, WebDAV & S3 credentials via POST /_admin/api/config
	body := `{"smartermailUrl":"https://us2.workspace.org","smartermailUsername":"me@example.com","smartermailPassword":"sm-secret","webdavUsername":"admin","webdavPassword":"dav-secret","s3Enabled":true,"s3Bucket":"myfiles","s3Region":"us-east-1","s3AccessKey":"AKIA123","s3SecretKey":"s3-top-secret","uploadConcurrency":4,"verifyUpload":true,"hideSystemFolders":true,"cacheTtlSeconds":20,"chunkSizeMiB":2}`
	res, err = http.Post(srv.URL+"/_admin/api/config", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("POST /_admin/api/config status=%d want 200", res.StatusCode)
	}
	if resetter.count.Load() != 1 {
		t.Fatalf("expected ResetSession called once, got %d", resetter.count.Load())
	}

	// 3. Now unauthenticated access to /_admin MUST be rejected with 401
	res, err = http.Get(srv.URL + "/_admin/api/config")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 401 {
		t.Fatalf("unauthenticated GET /_admin/api/config status=%d want 401", res.StatusCode)
	}

	// 4. Authenticated GET /_admin/api/config never leaks plaintext passwords or S3 secret
	req, _ := http.NewRequest("GET", srv.URL+"/_admin/api/config", nil)
	req.SetBasicAuth("admin", "dav-secret")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = json.NewDecoder(res.Body).Decode(&got)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("auth GET /_admin/api/config status=%d want 200", res.StatusCode)
	}
	rawJSON, _ := json.Marshal(got)
	if bytes.Contains(rawJSON, []byte("sm-secret")) || bytes.Contains(rawJSON, []byte("dav-secret")) || bytes.Contains(rawJSON, []byte("s3-top-secret")) {
		t.Fatalf("plaintext secret leaked in /_admin/api/config: %s", string(rawJSON))
	}
	if got["hasSmarterMailPassword"] != true || got["hasWebDAVPassword"] != true || got["hasS3SecretKey"] != true {
		t.Fatalf("expected password flags true, got: %v", got)
	}

	// 5. Updating config with blank passwords preserves stored passwords and S3 secret
	updateReq, _ := http.NewRequest("POST", srv.URL+"/_admin/api/config", strings.NewReader(`{"smartermailUrl":"https://us2.workspace.org","smartermailUsername":"me@example.com","smartermailPassword":"","webdavUsername":"admin","webdavPassword":"","s3Enabled":true,"s3Bucket":"myfiles","s3Region":"us-east-1","s3AccessKey":"AKIA123","s3SecretKey":"","uploadConcurrency":6,"verifyUpload":true,"hideSystemFolders":false,"cacheTtlSeconds":30,"chunkSizeMiB":2}`))
	updateReq.SetBasicAuth("admin", "dav-secret")
	res, err = http.DefaultClient.Do(updateReq)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("update status=%d want 200", res.StatusCode)
	}
	live := store.Get()
	if live.SmarterMailPassword != "sm-secret" || live.WebDAVPassword != "dav-secret" || live.S3SecretKey != "s3-top-secret" {
		t.Fatalf("blank secret overwrote existing secret")
	}
	if live.UploadConcurrency != 6 || !live.VerifyUpload || live.HideSystemFolders != false {
		t.Fatalf("unexpected live config: %+v", live)
	}
}
