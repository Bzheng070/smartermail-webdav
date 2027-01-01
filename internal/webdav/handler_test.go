package webdav

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"smartermail-webdav/internal/config"
	"smartermail-webdav/internal/smartermail"
)

// mockSmarterMail simulates the SmarterMail REST + Resumable /api/upload endpoints.
type mockSmarterMail struct {
	mu      sync.Mutex
	folders map[string]bool // server paths like "/", "/docs/"
	files   map[string]*mockFile
	chunks  map[string]map[int][]byte
	nextID  int
}

type mockFile struct {
	ID         string
	FileName   string
	FolderPath string
	Data       []byte
	DateAdded  string
}

func newMockSmarterMail() *mockSmarterMail {
	return &mockSmarterMail{
		folders: map[string]bool{"/": true},
		files:   make(map[string]*mockFile),
		chunks:  make(map[string]map[int][]byte),
	}
}

func (m *mockSmarterMail) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/api/v1/auth/authenticate-user":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success":               true,
			"resultCode":            200,
			"accessToken":           "valid-token",
			"refreshToken":          "valid-refresh",
			"accessTokenExpiration": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})

	case r.URL.Path == "/api/v1/filestorage/disk-usage-summary":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"diskUsage": map[string]any{
				"allowed":         int64(100 * 1024 * 1024 * 1024),
				"used":            int64(10 * 1024 * 1024 * 1024),
				"fileStorageUsed": int64(5 * 1024 * 1024 * 1024),
			},
		})

	case r.URL.Path == "/api/v1/filestorage/folders":
		m.mu.Lock()
		root := m.buildTreeLocked("/")
		// Inject system folder to ensure HideSystemFolders filters it out
		root.SubFolders = append(root.SubFolders, smartermail.Folder{
			Name: "ONLINE_MEETING_FILES",
			Path: "/ONLINE_MEETING_FILES/",
		})
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"folder":  root,
		})

	case r.URL.Path == "/api/v1/filestorage/folder-put":
		var req struct {
			Folder       string `json:"folder"`
			ParentFolder string `json:"parentFolder"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		newPath := strings.TrimRight(req.ParentFolder, "/") + "/" + req.Folder + "/"
		m.folders[newPath] = true
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"folder":  map[string]any{"name": req.Folder, "path": newPath},
		})

	case r.URL.Path == "/api/v1/filestorage/delete-folder":
		var req struct {
			Folder string `json:"folder"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		delete(m.folders, req.Folder)
		for id, f := range m.files {
			if f.FolderPath == req.Folder || strings.HasPrefix(f.FolderPath, req.Folder) {
				delete(m.files, id)
			}
		}
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true})

	case r.URL.Path == "/api/v1/filestorage/delete-files":
		var req struct {
			FileIDs []string `json:"fileIDs"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		for _, id := range req.FileIDs {
			delete(m.files, id)
		}
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true})

	case r.URL.Path == "/api/v1/filestorage/move-files":
		var req struct {
			FileIDs   []string `json:"fileIDs"`
			NewFolder string   `json:"newFolder"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		for _, id := range req.FileIDs {
			if f, ok := m.files[id]; ok {
				f.FolderPath = req.NewFolder
			}
		}
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true})

	case strings.HasPrefix(r.URL.Path, "/api/v1/filestorage/") && strings.HasSuffix(r.URL.Path, "/edit"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/filestorage/"), "/edit")
		var req struct {
			NewFileName string `json:"newFileName"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		if f, ok := m.files[id]; ok && req.NewFileName != "" {
			f.FileName = req.NewFileName
		}
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true})

	case strings.HasPrefix(r.URL.Path, "/api/v1/filestorage/") && strings.HasSuffix(r.URL.Path, "/download"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/filestorage/"), "/download")
		m.mu.Lock()
		f, ok := m.files[id]
		var data []byte
		if ok {
			data = append([]byte(nil), f.Data...)
		}
		m.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, f.FileName, time.Now(), bytes.NewReader(data))

	case r.URL.Path == "/api/upload":
		if err := r.ParseMultipartForm(16 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		chunkNum, _ := strconv.Atoi(r.FormValue("resumableChunkNumber"))
		totalChunks, _ := strconv.Atoi(r.FormValue("resumableTotalChunks"))
		ident := r.FormValue("resumableIdentifier")
		fileName := r.FormValue("resumableFilename")
		var ctxData struct {
			Folder string `json:"folder"`
		}
		_ = json.Unmarshal([]byte(r.FormValue("contextData")), &ctxData)

		fh, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		chunkBytes, _ := io.ReadAll(fh)
		fh.Close()

		m.mu.Lock()
		if m.chunks[ident] == nil {
			m.chunks[ident] = make(map[int][]byte)
		}
		m.chunks[ident][chunkNum] = chunkBytes
		if len(m.chunks[ident]) == totalChunks {
			var full []byte
			for i := 1; i <= totalChunks; i++ {
				full = append(full, m.chunks[ident][i]...)
			}
			delete(m.chunks, ident)
			// Overwrite existing same-name file in folder
			for id, existing := range m.files {
				if existing.FolderPath == ctxData.Folder && existing.FileName == fileName {
					delete(m.files, id)
				}
			}
			m.nextID++
			id := fmt.Sprintf("file-%d", m.nextID)
			m.files[id] = &mockFile{
				ID:         id,
				FileName:   fileName,
				FolderPath: ctxData.Folder,
				Data:       full,
				DateAdded:  time.Now().UTC().Format(time.RFC3339),
			}
		}
		m.mu.Unlock()
		w.WriteHeader(http.StatusOK)

	default:
		http.NotFound(w, r)
	}
}

func (m *mockSmarterMail) buildTreeLocked(dir string) smartermail.Folder {
	name := path.Base(strings.TrimRight(dir, "/"))
	if dir == "/" {
		name = "ROOT"
	}
	f := smartermail.Folder{
		Name: name,
		Path: dir,
	}
	for _, mf := range m.files {
		if mf.FolderPath == dir {
			f.Files = append(f.Files, smartermail.FileItem{
				ID:         mf.ID,
				FileName:   mf.FileName,
				Size:       int64(len(mf.Data)),
				DateAdded:  mf.DateAdded,
				FolderPath: mf.FolderPath,
			})
		}
	}
	for candidate := range m.folders {
		if candidate == dir || !strings.HasPrefix(candidate, dir) {
			continue
		}
		rel := strings.Trim(strings.TrimPrefix(candidate, dir), "/")
		if rel != "" && !strings.Contains(rel, "/") {
			f.SubFolders = append(f.SubFolders, m.buildTreeLocked(candidate))
		}
	}
	return f
}

func TestWebDAVEndToEndCloudDrive2Flow(t *testing.T) {
	mockSM := newMockSmarterMail()
	smSrv := httptest.NewServer(mockSM)
	defer smSrv.Close()

	store := config.NewStore(config.Config{
		SmarterMailURL:      smSrv.URL,
		SmarterMailUsername: "me@example.com",
		SmarterMailPassword: "pw",
		HideSystemFolders:   true,
		WebDAVUsername:      "davuser",
		WebDAVPassword:      "davpass",
		CacheTTL:            5 * time.Second,
		QuotaCacheTTL:       5 * time.Second,
		ChunkSize:           1024,
		UploadMaxRetries:    1,
		TempDir:             t.TempDir(),
		HTTPTimeout:         10 * time.Second,
		UploadTimeout:       10 * time.Second,
	})
	client := smartermail.NewClient(store)
	davSrv := httptest.NewServer(NewHandler(store, client))
	defer davSrv.Close()

	doReq := func(method, reqPath string, body io.Reader, headers map[string]string, auth bool) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, davSrv.URL+reqPath, body)
		if err != nil {
			t.Fatal(err)
		}
		if auth {
			req.SetBasicAuth("davuser", "davpass")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// 1. Healthz bypasses auth
	res := doReq("GET", "/healthz", nil, nil, false)
	if res.StatusCode != 200 {
		t.Fatalf("/healthz status=%d want 200", res.StatusCode)
	}
	res.Body.Close()

	// 2. Unauthenticated PROPFIND -> 401
	res = doReq("PROPFIND", "/", nil, map[string]string{"Depth": "1"}, false)
	if res.StatusCode != 401 {
		t.Fatalf("unauth PROPFIND status=%d want 401", res.StatusCode)
	}
	res.Body.Close()

	// 3. Authenticated PROPFIND root includes quota and hides ONLINE_MEETING_FILES
	res = doReq("PROPFIND", "/", nil, map[string]string{"Depth": "1"}, true)
	bodyBytes, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 207 {
		t.Fatalf("PROPFIND / status=%d want 207", res.StatusCode)
	}
	xmlStr := string(bodyBytes)
	if !strings.Contains(xmlStr, "<D:quota-used-bytes>10737418240</D:quota-used-bytes>") {
		t.Fatalf("missing quota-used-bytes in PROPFIND: %s", xmlStr)
	}
	if !strings.Contains(xmlStr, "<D:quota-available-bytes>96636764160</D:quota-available-bytes>") {
		t.Fatalf("missing quota-available-bytes in PROPFIND: %s", xmlStr)
	}
	if strings.Contains(xmlStr, "ONLINE_MEETING_FILES") {
		t.Fatalf("system folder ONLINE_MEETING_FILES should be hidden")
	}

	// 4. MKCOL /backups
	res = doReq("MKCOL", "/backups", nil, nil, true)
	res.Body.Close()
	if res.StatusCode != 201 {
		t.Fatalf("MKCOL /backups status=%d want 201", res.StatusCode)
	}

	// 5. CloudDrive2 0-byte placeholder PUT -> PROPFIND sees it
	res = doReq("PUT", "/backups/movie.mkv", http.NoBody, nil, true)
	res.Body.Close()
	if res.StatusCode != 201 {
		t.Fatalf("0-byte PUT status=%d want 201", res.StatusCode)
	}
	res = doReq("PROPFIND", "/backups/movie.mkv", nil, map[string]string{"Depth": "0"}, true)
	res.Body.Close()
	if res.StatusCode != 207 {
		t.Fatalf("PROPFIND 0-byte placeholder status=%d want 207", res.StatusCode)
	}

	// 6. Real multi-chunk PUT overwriting placeholder (3500 bytes -> 3 chunks: 1024, 1024, 1452)
	content := bytes.Repeat([]byte("0123456789"), 350)
	res = doReq("PUT", "/backups/movie.mkv", bytes.NewReader(content), nil, true)
	res.Body.Close()
	if res.StatusCode != 201 && res.StatusCode != 204 {
		t.Fatalf("real PUT status=%d want 201/204", res.StatusCode)
	}

	// 7. Range GET bytes=10-19 (video seek)
	res = doReq("GET", "/backups/movie.mkv", nil, map[string]string{"Range": "bytes=10-19"}, true)
	part, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 206 {
		t.Fatalf("Range GET status=%d want 206", res.StatusCode)
	}
	if string(part) != "0123456789" {
		t.Fatalf("Range GET body=%q want 0123456789", string(part))
	}

	// 8. MOVE rename /backups/movie.mkv -> /backups/film.mkv
	res = doReq("MOVE", "/backups/movie.mkv", nil, map[string]string{"Destination": davSrv.URL + "/backups/film.mkv"}, true)
	res.Body.Close()
	if res.StatusCode != 201 && res.StatusCode != 204 {
		t.Fatalf("MOVE rename status=%d want 201/204", res.StatusCode)
	}

	// Verify renamed file downloadable
	res = doReq("GET", "/backups/film.mkv", nil, nil, true)
	fullGot, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !bytes.Equal(fullGot, content) {
		t.Fatalf("GET renamed file failed: status=%d len=%d", res.StatusCode, len(fullGot))
	}

	// 6b. CloudDrive2 chunked PUT (ContentLength = -1) with X-Expected-Entity-Length streams with ZERO temp disk!
	chunkedContent := bytes.Repeat([]byte("CD2CRYPTO!"), 450) // 4500 bytes
	chunkedReq, err := http.NewRequest("PUT", davSrv.URL+"/backups/encrypted.cdcrypto", io.NopCloser(bytes.NewReader(chunkedContent)))
	if err != nil {
		t.Fatal(err)
	}
	chunkedReq.ContentLength = -1 // force HTTP Transfer-Encoding: chunked
	chunkedReq.SetBasicAuth("davuser", "davpass")
	chunkedReq.Header.Set("X-Expected-Entity-Length", strconv.Itoa(len(chunkedContent)))
	res, err = http.DefaultClient.Do(chunkedReq)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 201 && res.StatusCode != 204 {
		t.Fatalf("chunked PUT with X-Expected-Entity-Length status=%d want 201/204", res.StatusCode)
	}
	res = doReq("GET", "/backups/encrypted.cdcrypto", nil, nil, true)
	gotEnc, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !bytes.Equal(gotEnc, chunkedContent) {
		t.Fatalf("GET encrypted.cdcrypto failed: status=%d len=%d", res.StatusCode, len(gotEnc))
	}

	// 9. DELETE files & folder
	res = doReq("DELETE", "/backups/encrypted.cdcrypto", nil, nil, true)
	res.Body.Close()
	if res.StatusCode != 204 {
		t.Fatalf("DELETE encrypted.cdcrypto status=%d want 204", res.StatusCode)
	}
	res = doReq("DELETE", "/backups/film.mkv", nil, nil, true)
	res.Body.Close()
	if res.StatusCode != 204 {
		t.Fatalf("DELETE file status=%d want 204", res.StatusCode)
	}
	res = doReq("DELETE", "/backups", nil, nil, true)
	res.Body.Close()
	if res.StatusCode != 204 {
		t.Fatalf("DELETE folder status=%d want 204", res.StatusCode)
	}
}
