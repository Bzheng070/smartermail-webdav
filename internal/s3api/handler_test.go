package s3api

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"smartermail-webdav/internal/config"
	"smartermail-webdav/internal/smartermail"
)

type mockSM struct {
	mu      sync.Mutex
	folders map[string]bool
	files   map[string]*mockSMFile
	chunks  map[string]map[int][]byte
	nextID  int
}

type mockSMFile struct {
	ID         string
	FileName   string
	FolderPath string
	Data       []byte
	DateAdded  string
}

func newMockSM() *mockSM {
	return &mockSM{
		folders: map[string]bool{"/": true},
		files:   make(map[string]*mockSMFile),
		chunks:  make(map[string]map[int][]byte),
	}
}

func (m *mockSM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/api/v1/auth/authenticate-user":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success":               true,
			"accessToken":           "tok",
			"refreshToken":          "ref",
			"accessTokenExpiration": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})
	case r.URL.Path == "/api/v1/filestorage/folders":
		m.mu.Lock()
		root := m.treeLocked("/")
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "folder": root})
	case r.URL.Path == "/api/v1/filestorage/folder":
		var req struct {
			Folder string `json:"folder"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		f := m.treeLocked(req.Folder)
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "folder": f})
	case r.URL.Path == "/api/v1/filestorage/folder-put":
		var req struct {
			Folder       string `json:"folder"`
			ParentFolder string `json:"parentFolder"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		np := strings.TrimRight(req.ParentFolder, "/") + "/" + req.Folder + "/"
		m.folders[np] = true
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "folder": map[string]any{"name": req.Folder, "path": np}})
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
		_ = r.ParseMultipartForm(16 << 20)
		cn, _ := strconv.Atoi(r.FormValue("resumableChunkNumber"))
		tc, _ := strconv.Atoi(r.FormValue("resumableTotalChunks"))
		ident := r.FormValue("resumableIdentifier")
		fn := r.FormValue("resumableFilename")
		var ctxData struct {
			Folder string `json:"folder"`
		}
		_ = json.Unmarshal([]byte(r.FormValue("contextData")), &ctxData)
		fh, _, _ := r.FormFile("file")
		b, _ := io.ReadAll(fh)
		fh.Close()

		m.mu.Lock()
		if m.chunks[ident] == nil {
			m.chunks[ident] = make(map[int][]byte)
		}
		m.chunks[ident][cn] = b
		if len(m.chunks[ident]) == tc {
			var full []byte
			for i := 1; i <= tc; i++ {
				full = append(full, m.chunks[ident][i]...)
			}
			delete(m.chunks, ident)
			for id, ex := range m.files {
				if ex.FolderPath == ctxData.Folder && ex.FileName == fn {
					delete(m.files, id)
				}
			}
			m.nextID++
			id := fmt.Sprintf("f-%d", m.nextID)
			m.files[id] = &mockSMFile{
				ID:         id,
				FileName:   fn,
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

func (m *mockSM) treeLocked(dir string) smartermail.Folder {
	if dir == "" {
		dir = "/"
	}
	name := path.Base(strings.TrimRight(dir, "/"))
	if dir == "/" {
		name = "ROOT"
	}
	f := smartermail.Folder{Name: name, Path: dir}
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
	for c := range m.folders {
		if c == dir || !strings.HasPrefix(c, dir) {
			continue
		}
		rel := strings.Trim(strings.TrimPrefix(c, dir), "/")
		if rel != "" && !strings.Contains(rel, "/") {
			f.SubFolders = append(f.SubFolders, m.treeLocked(c))
		}
	}
	return f
}

func signSigV4(req *http.Request, accessKey, secretKey, region, payloadHash string) {
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	req.Host = req.URL.Host

	signedHeaders := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	canonicalReq := buildCanonicalRequest(req, signedHeaders, payloadHash, false)
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, region)
	sig := computeSigV4(secretKey, dateStamp, region, "s3", amzDate, scope, canonicalReq)
	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		accessKey, scope, strings.Join(signedHeaders, ";"), sig,
	))
}

func makeAWSChunkedBody(data []byte, chunkSize int) []byte {
	var b bytes.Buffer
	for len(data) > 0 {
		n := chunkSize
		if n > len(data) {
			n = len(data)
		}
		fmt.Fprintf(&b, "%x;chunk-signature=deadbeef\r\n", n)
		b.Write(data[:n])
		b.WriteString("\r\n")
		data = data[n:]
	}
	b.WriteString("0;chunk-signature=deadbeef\r\n\r\n")
	return b.Bytes()
}

func TestS3EndToEndSigV4StreamingAndMultipart(t *testing.T) {
	sm := newMockSM()
	smSrv := httptest.NewServer(sm)
	defer smSrv.Close()

	s3Tmp := t.TempDir()
	store := config.NewStore(config.Config{
		SmarterMailURL:      smSrv.URL,
		SmarterMailUsername: "u@example.com",
		SmarterMailPassword: "pw",
		ChunkSize:           1024,
		UploadConcurrency:   3,
		VerifyUpload:        true,
		UploadMaxRetries:    1,
		S3Enabled:           true,
		S3Bucket:            "smartermail",
		S3AccessKey:         "AKIA_TEST_KEY",
		S3SecretKey:         "SECRET_TEST_VALUE",
		S3Region:            "us-east-1",
		S3TempDir:           s3Tmp,
		TempDir:             t.TempDir(),
		HTTPTimeout:         10 * time.Second,
		UploadTimeout:       10 * time.Second,
	})
	client := smartermail.NewClient(store)
	s3Srv := httptest.NewServer(NewHandler(store, client))
	defer s3Srv.Close()

	doS3 := func(method, reqPath string, body []byte, extraHeaders map[string]string, secret string) *http.Response {
		t.Helper()
		var r io.Reader
		if body != nil {
			r = bytes.NewReader(body)
		}
		req, err := http.NewRequest(method, s3Srv.URL+reqPath, r)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}
		payloadHash := "UNSIGNED-PAYLOAD"
		if h := req.Header.Get("X-Amz-Content-Sha256"); h != "" {
			payloadHash = h
		}
		signSigV4(req, "AKIA_TEST_KEY", secret, "us-east-1", payloadHash)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// 1. Invalid signature -> 403
	res := doS3("GET", "/", nil, nil, "WRONG_SECRET")
	res.Body.Close()
	if res.StatusCode != 403 {
		t.Fatalf("wrong secret status=%d want 403", res.StatusCode)
	}

	// 2. ListBuckets -> returns smartermail
	res = doS3("GET", "/", nil, nil, "SECRET_TEST_VALUE")
	raw, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(raw), "<Name>smartermail</Name>") {
		t.Fatalf("ListBuckets failed: status=%d body=%s", res.StatusCode, string(raw))
	}

	// 3. PutObject using AWS streaming chunked payload into nested path (auto-creates /2027/jan/)
	orig := bytes.Repeat([]byte("HELLO-S3-CHUNKED-"), 200) // 3400 bytes -> 3 Resumable chunks
	framed := makeAWSChunkedBody(orig, 700)
	res = doS3("PUT", "/smartermail/2027/jan/test.bin", framed, map[string]string{
		"X-Amz-Content-Sha256":         "STREAMING-AWS4-HMAC-SHA256-PAYLOAD",
		"X-Amz-Decoded-Content-Length": strconv.Itoa(len(orig)),
		"Content-Encoding":             "aws-chunked",
	}, "SECRET_TEST_VALUE")
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("PutObject aws-chunked status=%d want 200", res.StatusCode)
	}

	// 4. GetObject with Range header
	res = doS3("GET", "/smartermail/2027/jan/test.bin", nil, map[string]string{"Range": "bytes=0-16"}, "SECRET_TEST_VALUE")
	gotPart, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 206 || string(gotPart) != "HELLO-S3-CHUNKED-" {
		t.Fatalf("Range GetObject status=%d body=%q", res.StatusCode, string(gotPart))
	}

	// 5. ListObjectsV2 with delimiter=/
	res = doS3("GET", "/smartermail?list-type=2&delimiter=/", nil, nil, "SECRET_TEST_VALUE")
	raw, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(raw), "<Prefix>2027/</Prefix>") {
		t.Fatalf("ListObjectsV2 delimiter failed: status=%d body=%s", res.StatusCode, string(raw))
	}

	// 6. Multipart Upload (out-of-order parts 2 then 1 -> Complete -> verifies reassembled bytes & temp dir cleaned)
	res = doS3("POST", "/smartermail/big/video.mp4?uploads", nil, nil, "SECRET_TEST_VALUE")
	var initResp struct {
		UploadId string `xml:"UploadId"`
	}
	_ = xml.NewDecoder(res.Body).Decode(&initResp)
	res.Body.Close()
	if res.StatusCode != 200 || initResp.UploadId == "" {
		t.Fatalf("CreateMultipartUpload failed: status=%d", res.StatusCode)
	}

	part1 := bytes.Repeat([]byte("P1"), 1500) // 3000 bytes
	part2 := bytes.Repeat([]byte("P2"), 1200) // 2400 bytes

	res = doS3("PUT", "/smartermail/big/video.mp4?partNumber=2&uploadId="+initResp.UploadId, part2, nil, "SECRET_TEST_VALUE")
	etag2 := res.Header.Get("ETag")
	res.Body.Close()
	if res.StatusCode != 200 || etag2 == "" {
		t.Fatalf("UploadPart 2 failed: status=%d", res.StatusCode)
	}

	res = doS3("PUT", "/smartermail/big/video.mp4?partNumber=1&uploadId="+initResp.UploadId, part1, nil, "SECRET_TEST_VALUE")
	etag1 := res.Header.Get("ETag")
	res.Body.Close()
	if res.StatusCode != 200 || etag1 == "" {
		t.Fatalf("UploadPart 1 failed: status=%d", res.StatusCode)
	}

	completeXML := fmt.Sprintf(`<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>%s</ETag></Part><Part><PartNumber>2</PartNumber><ETag>%s</ETag></Part></CompleteMultipartUpload>`, etag1, etag2)
	res = doS3("POST", "/smartermail/big/video.mp4?uploadId="+initResp.UploadId, []byte(completeXML), nil, "SECRET_TEST_VALUE")
	raw, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("CompleteMultipartUpload failed: status=%d body=%s", res.StatusCode, string(raw))
	}

	// Verify temp upload dir was removed
	if entries, _ := os.ReadDir(s3Tmp); len(entries) != 0 {
		t.Fatalf("expected s3 temp dir cleaned up, found %d entries", len(entries))
	}

	// Verify downloaded multipart file matches part1+part2 byte-for-byte
	res = doS3("GET", "/smartermail/big/video.mp4", nil, nil, "SECRET_TEST_VALUE")
	fullMP, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !bytes.Equal(fullMP, append(append([]byte(nil), part1...), part2...)) {
		t.Fatalf("Multipart GetObject mismatch: status=%d len=%d", res.StatusCode, len(fullMP))
	}

	// 7. Batch DeleteObjects
	delXML := `<Delete><Object><Key>2027/jan/test.bin</Key></Object><Object><Key>big/video.mp4</Key></Object></Delete>`
	res = doS3("POST", "/smartermail?delete", []byte(delXML), nil, "SECRET_TEST_VALUE")
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("DeleteObjects failed: status=%d", res.StatusCode)
	}

	// Verify deleted
	res = doS3("HEAD", "/smartermail/big/video.mp4", nil, nil, "SECRET_TEST_VALUE")
	res.Body.Close()
	if res.StatusCode != 404 {
		t.Fatalf("expected 404 after delete, got %d", res.StatusCode)
	}
}
