package updatersim

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cyfox-labs/updates-mysoc-ai/pkg/types"
)

func TestBudgetExpiresLikeADeadline(t *testing.T) {
	t.Parallel()
	ctx, cancel := withBudget(context.Background(), 30*time.Millisecond)
	defer cancel()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("budget never expired")
	}
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", ctx.Err())
	}
}

func TestExtendBudgetsPushesBackEveryEnclosingBudget(t *testing.T) {
	t.Parallel()
	cycle, cancelCycle := withBudget(context.Background(), 80*time.Millisecond)
	defer cancelCycle()
	product, cancelProduct := withBudget(cycle, 60*time.Millisecond)
	defer cancelProduct()
	download, cancelDownload := context.WithCancel(product)
	defer cancelDownload()

	cycleWas, _ := cycle.Deadline()
	productWas, _ := product.Deadline()
	for i := 0; i < 10; i++ {
		time.Sleep(20 * time.Millisecond)
		extendBudgets(download, 20*time.Millisecond)
	}
	if download.Err() != nil || product.Err() != nil || cycle.Err() != nil {
		t.Fatalf("budgets expired while being extended: %v %v %v", download.Err(), product.Err(), cycle.Err())
	}
	if now, _ := cycle.Deadline(); now.Sub(cycleWas) < 200*time.Millisecond {
		t.Fatalf("cycle deadline moved %s, want 200ms", now.Sub(cycleWas))
	}
	if now, _ := product.Deadline(); now.Sub(productWas) < 200*time.Millisecond {
		t.Fatalf("product deadline moved %s, want 200ms", now.Sub(productWas))
	}
	select {
	case <-download.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("product budget never expired once extensions stopped")
	}
	if !errors.Is(product.Err(), context.DeadlineExceeded) {
		t.Fatalf("product err = %v", product.Err())
	}
}

func TestBudgetEndsWithItsParent(t *testing.T) {
	t.Parallel()
	parent, cancelParent := context.WithCancel(context.Background())
	ctx, cancel := withBudget(parent, time.Hour)
	defer cancel()
	cancelParent()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("budget outlived its parent")
	}
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("err = %v, want Canceled", ctx.Err())
	}
}

// trickleServer serves body in chunk-sized writes, one every interval.
func trickleServer(t *testing.T, body []byte, chunk int, interval time.Duration) *httptest.Server {
	t.Helper()
	sum := sha256.Sum256(body)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Checksum-SHA256", hex.EncodeToString(sum[:]))
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		for off := 0; off < len(body); off += chunk {
			end := min(off+chunk, len(body))
			if _, err := w.Write(body[off:end]); err != nil {
				return
			}
			flusher.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(interval):
			}
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestDownloadBelowMinimumSpeedAborts(t *testing.T) {
	t.Parallel()
	server := trickleServer(t, make([]byte, 1<<20), 100, 20*time.Millisecond) // ~5 KB/s
	client, err := NewClient(ServerConfig{
		URL:                       server.URL,
		Timeout:                   Duration{Duration: time.Second},
		MaxResponseBytes:          1 << 20,
		DownloadStallTimeout:      Duration{Duration: 300 * time.Millisecond},
		DownloadMinBytesPerSecond: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = client.DownloadArtifact(context.Background(), "/artifact", "", t.TempDir(), "a.bin", 0)
	if !errors.Is(err, ErrDownloadTooSlow) {
		t.Fatalf("err = %v, want ErrDownloadTooSlow", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("slow download took %s to abort", took)
	}
}

// TestHealthyDownloadOutlivesItsPhaseBudget is the point of the change: a
// download that keeps moving at a healthy speed finishes even when it takes
// longer than the product budget it runs under.
func TestHealthyDownloadOutlivesItsPhaseBudget(t *testing.T) {
	t.Parallel()
	body := make([]byte, 2<<20)
	for i := range body {
		body[i] = byte(i)
	}
	server := trickleServer(t, body, 64<<10, 30*time.Millisecond) // ~2 MB/s for ~1s
	client, err := NewClient(ServerConfig{
		URL:                       server.URL,
		Timeout:                   Duration{Duration: time.Second},
		MaxResponseBytes:          1 << 20,
		DownloadStallTimeout:      Duration{Duration: 200 * time.Millisecond},
		DownloadMinBytesPerSecond: 100 << 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := withBudget(context.Background(), 300*time.Millisecond)
	defer cancel()
	was, _ := ctx.Deadline()
	result, err := client.DownloadArtifact(ctx, "/artifact", "", t.TempDir(), "a.bin", 0)
	if err != nil {
		t.Fatalf("healthy download failed under a shorter phase budget: %v", err)
	}
	if result.Size != int64(len(body)) {
		t.Fatalf("size = %d, want %d", result.Size, len(body))
	}
	if now, _ := ctx.Deadline(); !now.After(was) {
		t.Fatal("the phase budget was not pushed back while the download moved")
	}
}

func TestDownloadStallReportsStalled(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Checksum-SHA256", strings.Repeat("a", 64))
		w.Header().Set("Content-Length", "1024")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		<-release
	}))
	defer server.Close()
	defer close(release)
	client, err := NewClient(ServerConfig{
		URL:                  server.URL,
		Timeout:              Duration{Duration: time.Second},
		MaxResponseBytes:     1 << 20,
		DownloadStallTimeout: Duration{Duration: 200 * time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.DownloadArtifact(context.Background(), "/artifact", "", t.TempDir(), "a.bin", 0)
	if !errors.Is(err, ErrDownloadStalled) {
		t.Fatalf("err = %v, want ErrDownloadStalled", err)
	}
}

func TestDownloadWithoutSizeCapTakesLargeArtifact(t *testing.T) {
	t.Parallel()
	body := make([]byte, 3<<20)
	server := trickleServer(t, body, len(body), 0)
	client, err := NewClient(ServerConfig{URL: server.URL, Timeout: Duration{Duration: time.Second}, MaxResponseBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.DownloadArtifact(context.Background(), "/artifact", "", t.TempDir(), "a.bin", 0)
	if err != nil {
		t.Fatalf("uncapped download failed: %v", err)
	}
	if result.Size != int64(len(body)) {
		t.Fatalf("size = %d", result.Size)
	}
}

func TestDownloadRefusesDeclaredSizeAboveCapBeforeReading(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Checksum-SHA256", strings.Repeat("a", 64))
		w.Header().Set("Content-Length", strconv.Itoa(10<<20))
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-release // the body never comes; only the header can refuse it
	}))
	defer server.Close()
	defer close(release)
	client, err := NewClient(ServerConfig{URL: server.URL, Timeout: Duration{Duration: time.Second}, MaxResponseBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := client.DownloadArtifact(context.Background(), "/artifact", "", t.TempDir(), "a.bin", 1<<20)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "above the maximum") {
			t.Fatalf("err = %v, want a refusal of the declared size", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("declared oversize artifact was not refused up front")
	}
}

func TestPriorConfigLoadsWithoutFixedCaps(t *testing.T) {
	cfg, err := LoadConfig(filepath.Join("testdata", "compat", "1.17.1.1", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Simulation.MaxDownloadBytes != 0 || cfg.Relay.MaxArtifactBytes != 0 {
		t.Fatalf("a config that never set a size cap must get none, got %d / %d",
			cfg.Simulation.MaxDownloadBytes, cfg.Relay.MaxArtifactBytes)
	}
	if cfg.downloadTimeout() != 0 {
		t.Fatalf("download_timeout default = %s, want none", cfg.downloadTimeout())
	}
	if cfg.Server.DownloadMinBytesPerSecond != defaultDownloadMinBytesPerSecond {
		t.Fatalf("download_min_bytes_per_second = %d", cfg.Server.DownloadMinBytesPerSecond)
	}
}

func TestConfigRejectsNegativeCaps(t *testing.T) {
	for name, set := range map[string]func(*Config){
		"max_download_bytes":            func(c *Config) { c.Simulation.MaxDownloadBytes = -1 },
		"relay.max_artifact_bytes":      func(c *Config) { c.Relay.MaxArtifactBytes = -1 },
		"download_timeout":              func(c *Config) { c.Server.DownloadTimeout.Duration = -time.Second },
		"download_min_bytes_per_second": func(c *Config) { c.Server.DownloadMinBytesPerSecond = -1 },
	} {
		cfg := newSimulatorTestConfig(t, "https://updates.example", ModeObserve)
		cfg.Relay.Listen = ":0"
		cfg.Relay.Enabled = true
		cfg.setDefaults()
		set(cfg)
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// TestRelayPullOutlivesAChildThatGivesUp: the pull from the parent is not tied
// to the child's request, so a child that times out waiting does not throw the
// partial pull away; the next request finds the artifact cached. Another
// artifact's cache hit does not wait behind the pull.
func TestRelayPullOutlivesAChildThatGivesUp(t *testing.T) {
	t.Parallel()
	slow := make([]byte, 512<<10)
	fast := []byte("fast artifact")
	var slowPulls atomic.Int32
	sums := map[string]string{}
	for v, b := range map[string][]byte{"1.1.0": slow, "1.0.0": fast} {
		s := sha256.Sum256(b)
		sums[v] = hex.EncodeToString(s[:])
	}
	parent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		version := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/releases/siemcore/"), "/")[0]
		body := fast
		if version == "1.1.0" {
			body = slow
		}
		if !strings.HasSuffix(r.URL.Path, "/download") {
			writeTestJSON(t, w, types.Release{ProductName: "siemcore", Version: version, Checksum: sums[version], ArtifactSize: int64(len(body))})
			return
		}
		w.Header().Set("X-Checksum-SHA256", sums[version])
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if version != "1.1.0" {
			_, _ = w.Write(body)
			return
		}
		slowPulls.Add(1)
		for off := 0; off < len(body); off += 32 << 10 {
			_, _ = w.Write(body[off : off+32<<10])
			w.(http.Flusher).Flush()
			time.Sleep(25 * time.Millisecond) // ~1.3 MB/s for ~400ms
		}
	}))
	defer parent.Close()

	cfg := newSimulatorTestConfig(t, parent.URL, ModeReal)
	cfg.Server.LicenseKey = "fixture"
	cfg.Relay.Enabled = true
	cfg.Relay.CacheDir = t.TempDir()
	client, err := NewClient(cfg.Server)
	if err != nil {
		t.Fatal(err)
	}
	relay, err := NewRelay(cfg, client, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := relay.ensureCached(context.Background(), "siemcore", "1.0.0"); err != nil {
		t.Fatal(err)
	}

	impatient, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, _, err := relay.ensureCached(impatient, "siemcore", "1.1.0"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("impatient child: err = %v, want its own deadline", err)
	}

	hitStart := time.Now()
	if _, _, err := relay.ensureCached(context.Background(), "siemcore", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(hitStart); took > 200*time.Millisecond {
		t.Fatalf("a cache hit waited %s behind another artifact's pull", took)
	}

	_, path, err := relay.ensureCached(context.Background(), "siemcore", "1.1.0")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); len(got) != len(slow) {
		t.Fatalf("cached %d bytes, want %d", len(got), len(slow))
	}
	if n := slowPulls.Load(); n != 1 {
		t.Fatalf("parent served the slow artifact %d times, want 1 (the second request joins the first pull)", n)
	}
}

func TestRelayChildDownloadDeclaresLength(t *testing.T) {
	t.Parallel()
	body := []byte("artifact bytes")
	s := sha256.Sum256(body)
	sum := hex.EncodeToString(s[:])
	parent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/download") {
			writeTestJSON(t, w, types.Release{ProductName: "siemcore", Version: "1.1.0", Checksum: sum, ArtifactSize: int64(len(body))})
			return
		}
		w.Header().Set("X-Checksum-SHA256", sum)
		_, _ = w.Write(body)
	}))
	defer parent.Close()
	cfg := newSimulatorTestConfig(t, parent.URL, ModeReal)
	cfg.Server.LicenseKey = "fixture"
	cfg.Relay.Enabled = true
	cfg.Relay.CacheDir = t.TempDir()
	client, err := NewClient(cfg.Server)
	if err != nil {
		t.Fatal(err)
	}
	relay, err := NewRelay(cfg, client, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/releases/siemcore/1.1.0/download", nil)
	req.SetPathValue("product", "siemcore")
	req.SetPathValue("version", "1.1.0")
	req.Header.Set("X-License-Key", "child")
	rec := httptest.NewRecorder()
	relay.handleChildDownload(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(body)) {
		t.Fatalf("Content-Length = %q, want %d", got, len(body))
	}
}
