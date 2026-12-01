package updatersim

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	platformtypes "github.com/cyfox-labs/updates-mysoc-ai/pkg/types"
)

// gzipRequestThreshold is the JSON body size above which the client gzips the
// request. Below it, gzip framing overhead outweighs the savings.
const gzipRequestThreshold = 4096

var (
	// ErrChecksumMismatch indicates that downloaded bytes do not match metadata.
	ErrChecksumMismatch = errors.New("artifact checksum mismatch")
	// ErrMissingChecksum indicates that no trusted digest accompanied a download.
	ErrMissingChecksum = errors.New("artifact checksum is required")
	// ErrExternalDownload indicates an unapproved cross-origin artifact URL.
	ErrExternalDownload = errors.New("external artifact download is not allowed")
	// ErrDownloadStalled indicates a download that sent no bytes for the stall
	// timeout.
	ErrDownloadStalled = errors.New("artifact download stalled")
	// ErrDownloadTooSlow indicates a download whose average speed over the
	// stall window fell below the minimum.
	ErrDownloadTooSlow = errors.New("artifact download too slow")
)

// APIError is a non-success response from the Updates Server.
type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("updates server returned HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("updates server returned HTTP %d: %s", e.StatusCode, e.Message)
}

// HeartbeatResponse is the current heartbeat response contract.
type HeartbeatResponse struct {
	Status  string                      `json:"status"`
	Updates []platformtypes.ReleaseInfo `json:"updates"`
	// ReportedNodes echoes how many rollup nodes the server ingested.
	ReportedNodes int `json:"reported_nodes,omitempty"`
	// RelayToken is issued by a relay parent on first contact; the child
	// presents it on every subsequent request to that relay.
	RelayToken string `json:"relay_token,omitempty"`
	// AckCursor acknowledges the highest delta sequence the parent durably
	// ingested (Fleet Scalability 1.12). The sender prunes acked, unchanged
	// entries from its forwarding queue. Zero means "nothing acked".
	AckCursor uint64 `json:"ack_cursor,omitempty"`
	// HeartbeatIntervalSeconds, when non-zero, hints the interval the parent
	// wants this child to heartbeat at (larger at scale). Advisory only.
	HeartbeatIntervalSeconds int `json:"heartbeat_interval_seconds,omitempty"`
}

// UpdateCheckRequest is the current group-aware update-check request. ProductTier
// and ParentInstanceID carry the self-reported product hierarchy; servers that
// do not understand them ignore the extra fields.
type UpdateCheckRequest struct {
	InstanceID           string                     `json:"instance_id"`
	CurrentVersion       string                     `json:"current_version"`
	UpdaterVersion       string                     `json:"updater_version"`
	OS                   string                     `json:"os"`
	Arch                 string                     `json:"arch"`
	Hostname             string                     `json:"hostname"`
	Channel              string                     `json:"channel"`
	ProductTier          string                     `json:"product_tier,omitempty"`
	ParentInstanceID     string                     `json:"parent_instance_id,omitempty"`
	RequestedUpdateGroup string                     `json:"requested_update_group,omitempty"`
	Lifecycle            string                     `json:"lifecycle,omitempty"`
	InstalledVersion     string                     `json:"installed_version,omitempty"`
	CachedDependencies   []platformtypes.Dependency `json:"cached_dependencies"`
	ProtocolVersion      string                     `json:"protocol_version,omitempty"`
	Capabilities         []string                   `json:"capabilities,omitempty"`
}

// UpdateCheckResponse is the current group-aware update-check response.
type UpdateCheckResponse struct {
	ProtocolVersion      string                     `json:"protocol_version,omitempty"`
	UpdateAvailable      bool                       `json:"update_available"`
	CurrentVersion       string                     `json:"current_version,omitempty"`
	LatestVersion        string                     `json:"latest_version,omitempty"`
	DownloadURL          string                     `json:"download_url,omitempty"`
	UpdateURL            string                     `json:"update_url,omitempty"`
	SHA256               string                     `json:"sha256,omitempty"`
	Signature            string                     `json:"signature,omitempty"` // base64 ed25519 release signature
	ReleaseNotes         string                     `json:"release_notes,omitempty"`
	Channel              string                     `json:"channel,omitempty"`
	UpdateGroup          string                     `json:"update_group,omitempty"`
	AutoUpdate           *bool                      `json:"auto_update,omitempty"`
	Artifacts            []platformtypes.Artifact   `json:"artifacts,omitempty"`
	SelectedArtifactKind string                     `json:"selected_artifact_kind,omitempty"`
	DependencyValidation string                     `json:"dependency_validation,omitempty"`
	RequiredDependencies []platformtypes.Dependency `json:"required_dependencies,omitempty"`
}

// UpdateReportRequest is the current update-result request. Kind and Stage are
// optional monitoring fields that let the server distinguish single-artifact
// updates from manifest reconciliation and record the stage a failure occurred
// in. Servers that do not understand them ignore the extra fields.
type UpdateReportRequest struct {
	SelectedArtifactKind string `json:"selected_artifact_kind,omitempty"`
	DependencyValidation string `json:"dependency_validation,omitempty"`
	ArtifactDigest       string `json:"artifact_digest,omitempty"`
	InstanceID           string `json:"instance_id"`
	FromVersion          string `json:"from_version"`
	ToVersion            string `json:"to_version"`
	Success              bool   `json:"success"`
	Error                string `json:"error,omitempty"`
	Kind                 string `json:"kind,omitempty"`
	Stage                string `json:"stage,omitempty"`
	// UnavailableSeconds is the measured process restart window for this change
	// (invariant 7); AvailabilityViolation is set when it exceeded the host's
	// max_unavailable_seconds budget. Both are additive and advisory to the
	// server, which uses the violation flag to gate ring promotion.
	UnavailableSeconds    int  `json:"unavailable_seconds,omitempty"`
	AvailabilityViolation bool `json:"availability_violation,omitempty"`
}

// UpdateOffer normalizes the current policy and legacy response formats.
type UpdateOffer struct {
	ProtocolVersion      string
	Product              string
	CurrentVersion       string
	LatestVersion        string
	UpdateAvailable      bool
	DownloadURL          string
	Checksum             string
	Signature            string
	ReleaseNotes         string
	Channel              string
	UpdateGroup          string
	Source               string
	Artifacts            []platformtypes.Artifact
	SelectedArtifactKind string
	DependencyValidation string
	RequiredDependencies []platformtypes.Dependency
}

// DownloadResult describes a verified artifact saved by the simulator.
type DownloadResult struct {
	Path     string
	Checksum string
	Size     int64
}

// Client communicates with the current Updates Server API.
type Client struct {
	baseURL    *url.URL
	httpClient *http.Client
	// downloadClient has no overall Timeout: artifact downloads are bounded by
	// a context deadline (download_timeout) plus a stall guard, so a large
	// artifact on a slow-but-progressing link completes instead of failing at
	// server.timeout. server.timeout keeps bounding only metadata calls on
	// httpClient.
	downloadClient         *http.Client
	downloadStallTimeout   time.Duration
	downloadMinRate        int64 // bytes per second over the stall window
	licenseKey             string
	apiKey                 string
	relayToken             string
	maxResponseBytes       int64
	allowExternalDownloads bool
	// progressFn, when set, is called while an artifact download is advancing.
	// The simulator wires it to its liveness marker so a long but progressing
	// download keeps the systemd watchdog fed instead of being mistaken for a
	// wedged cycle.
	progressFn func()
}

// SetProgressCallback registers a callback invoked while a download advances.
func (c *Client) SetProgressCallback(fn func()) { c.progressFn = fn }

// NewClient creates an Updates Server client.
func NewClient(cfg ServerConfig) (*Client, error) {
	baseURL, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("parse server URL: %w", err)
	}

	stall := cfg.DownloadStallTimeout.Duration
	if stall <= 0 {
		stall = defaultDownloadStallTimeout
	}
	minRate := cfg.DownloadMinBytesPerSecond
	if minRate <= 0 {
		minRate = defaultDownloadMinBytesPerSecond
	}
	client := &Client{
		baseURL:                baseURL,
		downloadStallTimeout:   stall,
		downloadMinRate:        minRate,
		licenseKey:             cfg.LicenseKey,
		apiKey:                 cfg.APIKey,
		maxResponseBytes:       cfg.MaxResponseBytes,
		allowExternalDownloads: cfg.AllowExternalDownloads,
	}
	checkRedirect := func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("too many redirects")
		}
		if !sameOrigin(baseURL, req.URL) {
			req.Header.Del("X-API-Key")
			req.Header.Del("X-License-Key")
			req.Header.Del("X-Relay-Token")
			if !cfg.AllowExternalDownloads {
				return ErrExternalDownload
			}
		}
		return nil
	}
	client.httpClient = &http.Client{
		Timeout:       cfg.Timeout.Duration,
		CheckRedirect: checkRedirect,
	}
	// No Timeout: bounded by context + transfer guard in DownloadArtifact.
	client.downloadClient = &http.Client{CheckRedirect: checkRedirect}
	if cfg.CAFile != "" {
		transport, err := transportWithCA(cfg.CAFile)
		if err != nil {
			return nil, err
		}
		client.httpClient.Transport = transport
		client.downloadClient.Transport = transport.Clone()
	}
	return client, nil
}

// transportWithCA builds a transport that trusts exactly the given PEM bundle
// for TLS verification. Used to pin a cascade relay's self-provisioned
// certificate instead of the system roots.
func transportWithCA(caFile string) (*http.Transport, error) {
	pemData, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read ca_file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemData) {
		return nil, fmt.Errorf("ca_file %s contains no usable PEM certificates", caFile)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
	}
	return transport, nil
}

// SetAPIKey updates the credential returned by enrollment.
func (c *Client) SetAPIKey(apiKey string) {
	c.apiKey = apiKey
}

// SetRelayToken sets the token a relay parent issued to this node.
func (c *Client) SetRelayToken(token string) {
	c.relayToken = token
}

// GetReleaseMeta fetches release metadata (checksum, signature, size) for one
// version. Used by relays to verify artifacts before caching.
func (c *Client) GetReleaseMeta(
	ctx context.Context,
	product, version string,
	kinds ...string,
) (*platformtypes.Release, error) {
	if !productNamePattern.MatchString(product) {
		return nil, fmt.Errorf("invalid product name %q", product)
	}
	path := "/api/v1/releases/" + url.PathEscape(product) + "/" + url.PathEscape(version)
	if len(kinds) > 0 && kinds[0] != "" {
		path += "?artifact_kind=" + url.QueryEscape(kinds[0])
	}
	var release platformtypes.Release
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &release); err != nil {
		return nil, err
	}
	return &release, nil
}

// ActivateLicense enrolls a simulator instance. This mutates server state.
func (c *Client) ActivateLicense(
	ctx context.Context,
	request platformtypes.LicenseActivationRequest,
) (*platformtypes.LicenseActivationResponse, error) {
	var response platformtypes.LicenseActivationResponse
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/license/activate", request, &response); err != nil {
		return nil, err
	}
	if !response.Success {
		return &response, fmt.Errorf("license activation failed: %s", response.Error)
	}
	return &response, nil
}

// SendHeartbeat posts a heartbeat and parses update offers returned by the server.
func (c *Client) SendHeartbeat(
	ctx context.Context,
	heartbeat platformtypes.Heartbeat,
) (*HeartbeatResponse, error) {
	var response HeartbeatResponse
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/heartbeat", heartbeat, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

// CheckUpdate calls the preferred group-aware policy endpoint.
func (c *Client) CheckUpdate(
	ctx context.Context,
	product string,
	request UpdateCheckRequest,
) (*UpdateOffer, error) {
	offer, _, err := c.CheckUpdateRaw(ctx, product, request)
	return offer, err
}

// CheckUpdateRaw returns both the typed offer and the raw top-level JSON fields
// of the upstream response. A relay uses the raw map to forward an update offer
// to its children field-for-field — including any field a future server adds
// that this relay's build does not yet know — so a new additive protocol field
// survives every relay hop instead of being silently dropped by an old relay's
// typed re-encode. The self-update offer in particular must pass through a relay
// of any version unchanged (invariant 8); see handleChildCheck.
func (c *Client) CheckUpdateRaw(
	ctx context.Context,
	product string,
	request UpdateCheckRequest,
) (*UpdateOffer, map[string]json.RawMessage, error) {
	if !productNamePattern.MatchString(product) {
		return nil, nil, fmt.Errorf("invalid product name %q", product)
	}

	var raw json.RawMessage
	path := "/api/v1/updates/" + url.PathEscape(product) + "/check"
	if err := c.doJSON(ctx, http.MethodPost, path, request, &raw); err != nil {
		return nil, nil, err
	}
	var response UpdateCheckResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, nil, fmt.Errorf("decode update check response: %w", err)
	}
	fields := map[string]json.RawMessage{}
	// Best-effort: a non-object body still yields a usable typed offer above.
	_ = json.Unmarshal(raw, &fields)

	downloadURL := response.DownloadURL
	if downloadURL == "" {
		downloadURL = response.UpdateURL
	}
	return &UpdateOffer{
		Product:              product,
		CurrentVersion:       request.CurrentVersion,
		LatestVersion:        response.LatestVersion,
		UpdateAvailable:      response.UpdateAvailable,
		DownloadURL:          downloadURL,
		Checksum:             normalizeChecksum(response.SHA256),
		Signature:            response.Signature,
		ReleaseNotes:         response.ReleaseNotes,
		Channel:              response.Channel,
		UpdateGroup:          response.UpdateGroup,
		Artifacts:            response.Artifacts,
		SelectedArtifactKind: response.SelectedArtifactKind,
		ProtocolVersion:      response.ProtocolVersion,
		DependencyValidation: response.DependencyValidation,
		RequiredDependencies: response.RequiredDependencies,
		Source:               "policy",
	}, fields, nil
}

// CheckLatest calls the legacy group-unaware release endpoint.
func (c *Client) CheckLatest(
	ctx context.Context,
	product, channel, currentVersion string,
) (*UpdateOffer, error) {
	if !productNamePattern.MatchString(product) {
		return nil, fmt.Errorf("invalid product name %q", product)
	}

	query := url.Values{}
	query.Set("channel", channel)
	query.Set("current_version", currentVersion)
	path := "/api/v1/releases/" + url.PathEscape(product) + "/latest?" + query.Encode()

	var response platformtypes.ReleaseInfo
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &response); err != nil {
		return nil, err
	}
	return &UpdateOffer{
		Product:         response.Product,
		CurrentVersion:  response.CurrentVersion,
		LatestVersion:   response.LatestVersion,
		UpdateAvailable: response.UpdateAvailable,
		DownloadURL:     response.DownloadURL,
		Checksum:        normalizeChecksum(response.Checksum),
		Signature:       response.Signature,
		ReleaseNotes:    response.ReleaseNotes,
		Channel:         response.Channel,
		Source:          "legacy",
	}, nil
}

// DownloadArtifact downloads and verifies an artifact without executing it.
// maxBytes caps the artifact; 0 bounds it by the destination's free disk.
func (c *Client) DownloadArtifact(
	ctx context.Context,
	rawURL, expectedChecksum, destinationDir, fileName string,
	maxBytes int64,
) (*DownloadResult, error) {
	downloadURL, err := c.resolveURL(rawURL)
	if err != nil {
		return nil, err
	}
	external := !sameOrigin(c.baseURL, downloadURL)
	if external && !c.allowExternalDownloads {
		return nil, ErrExternalDownload
	}

	// The transfer guard cancels this request if no bytes arrive for the stall
	// window or the speed falls below the minimum, which is how a slow or dead
	// link fails. The time it spends moving bytes fast enough is given back to
	// the phase budgets on ctx; any fixed deadline on ctx (download_timeout)
	// still applies.
	dlCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	request, err := http.NewRequestWithContext(dlCtx, http.MethodGet, downloadURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("create artifact request: %w", err)
	}
	if !external {
		c.addAuthHeaders(request)
	}

	response, err := c.downloadClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("download artifact: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		data, readErr := readBounded(response.Body, c.maxResponseBytes)
		if readErr != nil {
			return nil, fmt.Errorf("read artifact error response: %w", readErr)
		}
		return nil, apiError(response.StatusCode, data)
	}

	expectedChecksum = normalizeChecksum(expectedChecksum)
	headerChecksum := normalizeChecksum(response.Header.Get("X-Checksum-SHA256"))
	if expectedChecksum == "" && headerChecksum == "" {
		return nil, ErrMissingChecksum
	}
	if expectedChecksum != "" && headerChecksum != "" && expectedChecksum != headerChecksum {
		return nil, fmt.Errorf("%w: metadata and response header disagree", ErrChecksumMismatch)
	}
	if err := os.MkdirAll(destinationDir, 0700); err != nil {
		return nil, fmt.Errorf("create artifact directory: %w", err)
	}
	limit := maxBytes
	if limit <= 0 {
		limit, err = downloadDiskBudget(destinationDir)
		if err != nil {
			return nil, err
		}
	}
	if limit > 0 && response.ContentLength > limit {
		if maxBytes > 0 {
			return nil, fmt.Errorf("artifact is %d bytes, above the maximum of %d", response.ContentLength, maxBytes)
		}
		return nil, fmt.Errorf("%w: artifact is %d bytes, %s can take %d", ErrInsufficientDisk, response.ContentLength, destinationDir, limit)
	}
	body := io.Reader(response.Body)
	if limit > 0 {
		body = io.LimitReader(response.Body, limit+1)
	}
	safeName := safeFileName(fileName)
	tempFile, err := os.CreateTemp(destinationDir, "."+safeName+".tmp-*")
	if err != nil {
		return nil, fmt.Errorf("create artifact temp file: %w", err)
	}
	tempPath := tempFile.Name()
	defer os.Remove(tempPath)
	if err := tempFile.Chmod(0600); err != nil {
		tempFile.Close()
		return nil, fmt.Errorf("protect artifact temp file: %w", err)
	}

	hasher := sha256.New()
	guard := transferGuard{
		stall:      c.downloadStallTimeout,
		minRate:    c.downloadMinRate,
		onProgress: c.progressFn,
		onHealthy:  func(d time.Duration) { extendBudgets(ctx, d) },
	}
	written, copyErr := guard.copy(io.MultiWriter(tempFile, hasher), body, cancel)
	if copyErr != nil {
		tempFile.Close()
		if ctx.Err() != nil {
			return nil, fmt.Errorf("download artifact: %w", ctx.Err())
		}
		if errors.Is(copyErr, ErrDownloadStalled) || errors.Is(copyErr, ErrDownloadTooSlow) {
			return nil, copyErr
		}
		return nil, fmt.Errorf("write artifact: %w", copyErr)
	}
	if limit > 0 && written > limit {
		tempFile.Close()
		if maxBytes > 0 {
			return nil, fmt.Errorf("artifact exceeds maximum size of %d bytes", maxBytes)
		}
		return nil, fmt.Errorf("%w: artifact exceeds the %d bytes %s can take", ErrInsufficientDisk, limit, destinationDir)
	}
	if err := tempFile.Sync(); err != nil {
		tempFile.Close()
		return nil, fmt.Errorf("sync artifact: %w", err)
	}
	if err := tempFile.Close(); err != nil {
		return nil, fmt.Errorf("close artifact: %w", err)
	}

	actualChecksum := hex.EncodeToString(hasher.Sum(nil))
	if expectedChecksum != "" && actualChecksum != expectedChecksum {
		return nil, fmt.Errorf("%w: expected %s, got %s", ErrChecksumMismatch, expectedChecksum, actualChecksum)
	}
	if headerChecksum != "" && actualChecksum != headerChecksum {
		return nil, fmt.Errorf("%w: expected header %s, got %s", ErrChecksumMismatch, headerChecksum, actualChecksum)
	}

	destinationPath := filepath.Join(destinationDir, safeName)
	if err := os.Rename(tempPath, destinationPath); err != nil {
		return nil, fmt.Errorf("commit verified artifact: %w", err)
	}
	return &DownloadResult{
		Path:     destinationPath,
		Checksum: actualChecksum,
		Size:     written,
	}, nil
}

// ReportUpdate reports a simulated result to the current acknowledgement endpoint.
func (c *Client) ReportUpdate(
	ctx context.Context,
	product string,
	request UpdateReportRequest,
) error {
	if !productNamePattern.MatchString(product) {
		return fmt.Errorf("invalid product name %q", product)
	}
	path := "/api/v1/updates/" + url.PathEscape(product) + "/report"
	var response struct {
		Status string `json:"status"`
	}
	return c.doJSON(ctx, http.MethodPost, path, request, &response)
}

func (c *Client) doJSON(
	ctx context.Context,
	method, path string,
	requestBody, responseBody interface{},
) error {
	target, err := c.resolveURL(path)
	if err != nil {
		return err
	}

	var body io.Reader
	gzipped := false
	if requestBody != nil {
		data, err := json.Marshal(requestBody)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		// Compress large bodies (the cascade rollup heartbeat dominates and
		// is highly compressible ~10x). Small bodies skip it — gzip framing
		// would only add overhead. Receivers advertise no requirement; they
		// simply honor Content-Encoding, and pre-1.12 receivers never see a
		// gzipped body because they run older clients.
		if len(data) >= gzipRequestThreshold {
			var buf bytes.Buffer
			zw := gzip.NewWriter(&buf)
			if _, err := zw.Write(data); err != nil {
				return fmt.Errorf("gzip request: %w", err)
			}
			if err := zw.Close(); err != nil {
				return fmt.Errorf("gzip request: %w", err)
			}
			body = &buf
			gzipped = true
		} else {
			body = bytes.NewReader(data)
		}
	}

	request, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	if requestBody != nil {
		request.Header.Set("Content-Type", "application/json")
		if gzipped {
			request.Header.Set("Content-Encoding", "gzip")
		}
	}
	request.Header.Set("Accept", "application/json")
	c.addAuthHeaders(request)

	response, err := c.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("call updates server: %w", err)
	}
	defer response.Body.Close()

	data, err := readBounded(response.Body, c.maxResponseBytes)
	if err != nil {
		return fmt.Errorf("read updates server response: %w", err)
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return apiError(response.StatusCode, data)
	}
	if responseBody == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, responseBody); err != nil {
		return fmt.Errorf("decode updates server response: %w", err)
	}
	return nil
}

func (c *Client) resolveURL(rawURL string) (*url.URL, error) {
	reference, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse updates server URL: %w", err)
	}
	resolved := c.baseURL.ResolveReference(reference)
	if resolved.Scheme != "http" && resolved.Scheme != "https" {
		return nil, fmt.Errorf("resolved URL must use http or https")
	}
	return resolved, nil
}

func (c *Client) addAuthHeaders(request *http.Request) {
	if c.apiKey != "" {
		request.Header.Set("X-API-Key", c.apiKey)
	}
	if c.licenseKey != "" {
		request.Header.Set("X-License-Key", c.licenseKey)
	}
	if c.relayToken != "" {
		request.Header.Set("X-Relay-Token", c.relayToken)
	}
}

// transferGuard bounds a download by how it moves rather than how long it
// takes: it aborts one that sends no bytes for stall, or whose average speed
// over the last stall window falls below minRate, and reports the time spent
// moving bytes fast enough so the caller's phase budgets can be pushed back by
// it. stall <= 0 disables the guard; minRate <= 0 disables the speed check.
type transferGuard struct {
	stall      time.Duration
	minRate    int64
	onProgress func()              // liveness: keeps the watchdog fed
	onHealthy  func(time.Duration) // time that moved bytes fast enough
}

// copy copies src to dst. When the guard trips it cancels the request (a
// blocked HTTP body Read then unblocks with a context error) and returns
// ErrDownloadStalled or ErrDownloadTooSlow instead of that context error.
func (g transferGuard) copy(dst io.Writer, src io.Reader, cancel context.CancelFunc) (int64, error) {
	if g.stall <= 0 {
		if g.onProgress != nil {
			g.onProgress()
		}
		return io.Copy(dst, src)
	}

	var progress atomic.Int64
	var tripped atomic.Value // error
	done := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		g.watch(&progress, done, func(err error) {
			tripped.Store(err)
			cancel()
		})
	}()
	written, err := copyCounting(dst, src, &progress)
	close(done)
	<-watched
	if err != nil {
		if reason, ok := tripped.Load().(error); ok {
			return written, reason
		}
	}
	return written, err
}

func (g transferGuard) watch(progress *atomic.Int64, done <-chan struct{}, trip func(error)) {
	type sample struct {
		at    time.Time
		bytes int64
	}
	tick := g.stall / 8
	if tick <= 0 {
		tick = g.stall
	}
	start := time.Now()
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	window := []sample{{start, 0}}
	lastBytes, lastAdvance, lastTick := int64(0), start, start
	for {
		select {
		case <-done:
			return
		case now := <-ticker.C:
			bytes := progress.Load()
			elapsed := now.Sub(lastTick)
			lastTick = now
			window = append(window, sample{now, bytes})
			// Keep one sample at or before the window start as the base.
			for len(window) > 1 && !window[1].at.After(now.Add(-g.stall)) {
				window = window[1:]
			}
			advanced := bytes > lastBytes
			if advanced {
				lastBytes, lastAdvance = bytes, now
			}
			if now.Sub(lastAdvance) >= g.stall {
				trip(fmt.Errorf("%w: no data for %s", ErrDownloadStalled, g.stall))
				return
			}
			// Speed is judged when bytes arrive: a crawl trips it on its next
			// trickle, while a download that stopped is left to the stall check.
			if advanced && g.minRate > 0 && now.Sub(start) >= g.stall {
				base := window[0]
				rate := float64(bytes-base.bytes) / now.Sub(base.at).Seconds()
				if rate < float64(g.minRate) {
					trip(fmt.Errorf("%w: %.0f bytes/s over the last %s, minimum %d",
						ErrDownloadTooSlow, rate, g.stall, g.minRate))
					return
				}
			}
			if advanced {
				if g.onProgress != nil {
					g.onProgress()
				}
				if g.onHealthy != nil {
					g.onHealthy(elapsed)
				}
			}
		}
	}
}

func copyCounting(dst io.Writer, src io.Reader, progress *atomic.Int64) (int64, error) {
	var written int64
	buf := make([]byte, 32*1024)
	for {
		n, readErr := src.Read(buf)
		if n > 0 {
			progress.Add(int64(n))
			if _, writeErr := dst.Write(buf[:n]); writeErr != nil {
				return written, writeErr
			}
			written += int64(n)
		}
		if readErr != nil {
			if readErr == io.EOF {
				return written, nil
			}
			return written, readErr
		}
	}
}

// downloadDiskBudget is the largest artifact dir can take while keeping
// downloadDiskReserve free, or 0 (no bound) where free disk cannot be measured.
func downloadDiskBudget(dir string) (int64, error) {
	free, err := freeDiskBytes(dir)
	if err != nil {
		return 0, nil
	}
	budget := int64(free) - downloadDiskReserve
	if budget <= 0 {
		return 0, fmt.Errorf("%w: %d bytes free in %s, %d kept in reserve", ErrInsufficientDisk, free, dir, downloadDiskReserve)
	}
	return budget, nil
}

func readBounded(reader io.Reader, maximum int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, maximum+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maximum {
		return nil, fmt.Errorf("response exceeds maximum size of %d bytes", maximum)
	}
	return data, nil
}

func apiError(statusCode int, data []byte) error {
	var response struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(data, &response)
	message := strings.TrimSpace(response.Error)
	if message == "" {
		message = strings.TrimSpace(string(data))
	}
	if len(message) > 512 {
		message = message[:512] + "..."
	}
	return &APIError{StatusCode: statusCode, Message: message}
}

func normalizeChecksum(checksum string) string {
	checksum = strings.ToLower(strings.TrimSpace(checksum))
	checksum = strings.TrimPrefix(checksum, "sha256:")
	return checksum
}

func sameOrigin(left, right *url.URL) bool {
	return strings.EqualFold(left.Scheme, right.Scheme) &&
		strings.EqualFold(left.Host, right.Host)
}

func safeFileName(name string) string {
	name = filepath.Base(strings.TrimSpace(name))
	if name == "" || name == "." {
		return "artifact.bin"
	}

	var builder strings.Builder
	for _, char := range name {
		switch {
		case char >= 'a' && char <= 'z':
			builder.WriteRune(char)
		case char >= 'A' && char <= 'Z':
			builder.WriteRune(char)
		case char >= '0' && char <= '9':
			builder.WriteRune(char)
		case char == '.', char == '-', char == '_':
			builder.WriteRune(char)
		default:
			builder.WriteRune('_')
		}
	}
	if builder.Len() == 0 {
		return "artifact.bin"
	}
	return builder.String()
}
