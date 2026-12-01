package api

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/cyfox-labs/updates-mysoc-ai/internal/server/config"
)

// fakeDisks makes every directory report free bytes; sameDisk puts the temp
// dir and storage on one device.
func fakeDisks(t *testing.T, free int64, sameDisk bool) {
	t.Helper()
	was := measureDisk
	t.Cleanup(func() { measureDisk = was })
	measureDisk = func(dir string) (uint64, int64, error) {
		if !sameDisk && dir == os.TempDir() {
			return 1, free, nil
		}
		return 2, free, nil
	}
}

func uploadServer(t *testing.T) *Server {
	t.Helper()
	cfg := &config.Config{}
	cfg.Storage.Type = "local"
	cfg.Storage.LocalPath = t.TempDir()
	cfg.Server.UploadTimeout = time.Minute
	return &Server{config: cfg}
}

func uploadRequest(t *testing.T, artifact []byte, declareLength bool) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("product", "widecore")
	_ = mw.WriteField("version", "1.0.0.1")
	fw, _ := mw.CreateFormFile("artifact", "widecore.tar.gz")
	_, _ = fw.Write(artifact)
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/releases/", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if !declareLength {
		req.ContentLength = -1
	}
	return req
}

func TestUploadLimitSharesOneDiskBetweenSpoolAndStorage(t *testing.T) {
	s := uploadServer(t)
	fakeDisks(t, uploadDiskReserve+10<<20, true)
	if limit, ok, err := s.uploadLimit(true); err != nil || !ok || limit != 5<<20 {
		t.Fatalf("one disk: limit=%d ok=%v err=%v, want 5 MiB", limit, ok, err)
	}
	if limit, ok, err := s.uploadLimit(false); err != nil || !ok || limit != 10<<20 {
		t.Fatalf("unspooled: limit=%d ok=%v err=%v, want 10 MiB", limit, ok, err)
	}
	fakeDisks(t, uploadDiskReserve+10<<20, false)
	if limit, ok, err := s.uploadLimit(true); err != nil || !ok || limit != 10<<20 {
		t.Fatalf("two disks: limit=%d ok=%v err=%v, want 10 MiB", limit, ok, err)
	}
	fakeDisks(t, uploadDiskReserve/2, true)
	if limit, ok, _ := s.uploadLimit(true); !ok || limit != 0 {
		t.Fatalf("a disk below the reserve must leave no room, got limit=%d ok=%v", limit, ok)
	}
}

func TestBinaryUploadAboveFreeDiskIsRefused(t *testing.T) {
	s := uploadServer(t)
	fakeDisks(t, uploadDiskReserve+1<<20, true)
	req := httptest.NewRequest(http.MethodPut, "/api/v1/releases/widecore/1.0.0.1/widecore.tar.gz", bytes.NewReader(make([]byte, 2<<20)))
	rec := httptest.NewRecorder()
	s.handleUploadBinary(rec, req)
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("status %d (%s), want 507", rec.Code, rec.Body.String())
	}
}

func TestUploadAboveFreeDiskIsRefusedUpFront(t *testing.T) {
	s := uploadServer(t)
	fakeDisks(t, uploadDiskReserve+2<<20, true) // room for 1 MiB
	rec := httptest.NewRecorder()
	s.handleUploadRelease(rec, uploadRequest(t, make([]byte, 2<<20), true))
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("status %d (%s), want 507", rec.Code, rec.Body.String())
	}
}

func TestUndeclaredUploadAboveFreeDiskIsCutWhileStreaming(t *testing.T) {
	s := uploadServer(t)
	fakeDisks(t, uploadDiskReserve+2<<20, true)
	rec := httptest.NewRecorder()
	s.handleUploadRelease(rec, uploadRequest(t, make([]byte, 2<<20), false))
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("status %d (%s), want 507", rec.Code, rec.Body.String())
	}
}

// slowArtifact yields chunk bytes every interval, n times.
type slowArtifact struct {
	chunk    int
	n        int
	interval time.Duration
}

func (a *slowArtifact) Read(p []byte) (int, error) {
	if a.n == 0 {
		return 0, io.EOF
	}
	time.Sleep(a.interval)
	a.n--
	return copy(p, make([]byte, min(a.chunk, len(p)))), nil
}

// TestDownloadOutlivesTheServerWriteTimeout: the server-wide write timeout is
// sized for ordinary requests, and an artifact that keeps moving outlasts it.
func TestDownloadOutlivesTheServerWriteTimeout(t *testing.T) {
	t.Parallel()
	const chunk, n = 64 << 10, 16
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		serveArtifact(w, &slowArtifact{chunk: chunk, n: n, interval: 40 * time.Millisecond})
	}))
	server.Config.WriteTimeout = 200 * time.Millisecond
	server.Start()
	defer server.Close()

	resp, err := http.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.Copy(io.Discard, resp.Body)
	if err != nil || got != chunk*n {
		t.Fatalf("read %d of %d bytes: %v", got, chunk*n, err)
	}
}
