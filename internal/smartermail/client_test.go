package smartermail

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"smartermail-webdav/internal/config"
)

func TestComputeResumableChunks(t *testing.T) {
	const mb = 1024 * 1024
	const chunk = 2 * mb

	cases := []struct {
		name  string
		total int64
		want  []int64
	}{
		{"1 byte", 1, []int64{1}},
		{"below 2MB", mb, []int64{mb}},
		{"exact 2MB", 2 * mb, []int64{2 * mb}},
		{"3MB absorbed into 1 chunk", 3 * mb, []int64{3 * mb}},
		{"4MB exact 2 chunks", 4 * mb, []int64{2 * mb, 2 * mb}},
		{"5MB last chunk absorbs 1MB", 5 * mb, []int64{2 * mb, 3 * mb}},
		{"6MB exact 3 chunks", 6 * mb, []int64{2 * mb, 2 * mb, 2 * mb}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeResumableChunks(tc.total, chunk)
			if len(got) != len(tc.want) {
				t.Fatalf("len=%d want %d (got=%v want=%v)", len(got), len(tc.want), got, tc.want)
			}
			var sum int64
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("chunk[%d]=%d want %d (got=%v want=%v)", i, got[i], tc.want[i], got, tc.want)
				}
				sum += got[i]
			}
			if sum != tc.total {
				t.Fatalf("sum=%d want %d", sum, tc.total)
			}
		})
	}
}

func TestClientAuthRefreshParallelChunksAndVerify(t *testing.T) {
	var (
		mu             sync.Mutex
		refreshCount   atomic.Int32
		receivedChunks = make(map[int][]byte)
		uploadOrder    []int
		totalChunksGot int
		contextGot     string
		contextDataGot string
		reportedSize   atomic.Int64
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/authenticate-user":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success":               true,
				"resultCode":            200,
				"accessToken":           "tok-initial",
				"refreshToken":          "ref-1",
				"accessTokenExpiration": time.Now().UTC().Add(30 * time.Minute).Format(time.RFC3339),
			})
		case "/api/v1/auth/refresh-token":
			refreshCount.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success":               true,
				"resultCode":            200,
				"accessToken":           "tok-refreshed",
				"refreshToken":          "ref-2",
				"accessTokenExpiration": time.Now().UTC().Add(30 * time.Minute).Format(time.RFC3339),
			})
		case "/api/v1/filestorage/folder":
			sz := reportedSize.Load()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"folder": map[string]any{
					"name": "backups",
					"path": "/backups/",
					"files": []map[string]any{
						{"id": "f1", "fileName": "big.bin", "size": sz, "folderPath": "/backups/"},
					},
				},
			})
		case "/api/upload":
			// Force 401 on initial token to verify thread-safe refresh + retry
			if r.Header.Get("Authorization") == "Bearer tok-initial" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Header.Get("Authorization") != "Bearer tok-refreshed" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if err := r.ParseMultipartForm(16 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			chunkNum, _ := strconv.Atoi(r.FormValue("resumableChunkNumber"))
			totChunks, _ := strconv.Atoi(r.FormValue("resumableTotalChunks"))
			f, _, err := r.FormFile("file")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(f)
			f.Close()

			mu.Lock()
			receivedChunks[chunkNum] = data
			uploadOrder = append(uploadOrder, chunkNum)
			totalChunksGot = totChunks
			contextGot = r.FormValue("context")
			contextDataGot = r.FormValue("contextData")
			mu.Unlock()

			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 6500 bytes with 1024 chunkSize -> 6 chunks: 1..5 in parallel (concurrency=3), then chunk 6 strictly last
	payload := bytes.Repeat([]byte("A1B2C3D4E5"), 650)
	reportedSize.Store(int64(len(payload)))

	cfg := config.Config{
		SmarterMailURL:      srv.URL,
		SmarterMailUsername: "user@example.com",
		SmarterMailPassword: "secret",
		ChunkSize:           1024,
		UploadConcurrency:   3,
		VerifyUpload:        true,
		UploadMaxRetries:    2,
		HTTPTimeout:         10 * time.Second,
		UploadTimeout:       10 * time.Second,
	}
	client := NewClient(config.NewStore(cfg))

	if err := client.UploadStream(context.Background(), "/backups/", "big.bin", "application/octet-stream", int64(len(payload)), bytes.NewReader(payload)); err != nil {
		t.Fatalf("UploadStream failed: %v", err)
	}

	if refreshCount.Load() != 1 {
		t.Fatalf("expected exactly 1 token refresh under concurrent upload, got %d", refreshCount.Load())
	}
	if totalChunksGot != 6 {
		t.Fatalf("expected 6 chunks, got %d", totalChunksGot)
	}
	if uploadOrder[len(uploadOrder)-1] != 6 {
		t.Fatalf("expected final chunk 6 to be uploaded strictly last, order=%v", uploadOrder)
	}
	if contextGot != "file-storage" || contextDataGot != `{"folder":"/backups/"}` {
		t.Fatalf("unexpected context=%q data=%q", contextGot, contextDataGot)
	}

	var reassembled []byte
	for i := 1; i <= totalChunksGot; i++ {
		reassembled = append(reassembled, receivedChunks[i]...)
	}
	if !bytes.Equal(reassembled, payload) {
		t.Fatalf("reassembled payload mismatch: got %d bytes, want %d bytes", len(reassembled), len(payload))
	}

	// Verify size mismatch fails when VerifyUpload=true
	reportedSize.Store(int64(len(payload) - 10))
	err := client.UploadStream(context.Background(), "/backups/", "big.bin", "application/octet-stream", int64(len(payload)), bytes.NewReader(payload))
	if err == nil || !strings.Contains(err.Error(), "verification failed") {
		t.Fatalf("expected verification failure on size mismatch, got: %v", err)
	}
}
