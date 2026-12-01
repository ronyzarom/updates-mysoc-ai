package updatersim

import (
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cyfox-labs/updates-mysoc-ai/pkg/artifactprotocol"
	"github.com/cyfox-labs/updates-mysoc-ai/pkg/signing"
	platformtypes "github.com/cyfox-labs/updates-mysoc-ai/pkg/types"
)

// Relay serves the updater API subset to child updaters while remaining a
// normal updater toward its own parent. It is the only distribution component
// in the cascade: no siemcore/swf/mysoc product code is involved.
//
//   - POST /api/v1/heartbeat           — child check-in; stored for the rollup
//   - POST /api/v1/decommission        — child announces its own clean removal
//   - POST /api/v1/updates/{p}/check   — forwarded upstream with the relay's credential
//   - POST /api/v1/updates/{p}/report  — recorded and carried up in the rollup
//   - GET  /api/v1/releases/{p}/{v}/download — pull-through verified cache
//   - GET  /health                     — liveness + child count
type Relay struct {
	config      *Config
	upstream    *Client
	logger      *slog.Logger
	publicKey   ed25519.PublicKey // nil = signature verification disabled
	guard       *relayGuard       // port self-protection (see relayguard.go)
	maxChildren int               // enrolled-child registry bound (relay.max_children)

	mu       sync.Mutex
	children map[string]*childState
	// ipChildren counts enrolled children per source IP, kept incrementally
	// so the guard's learned-tier bucket can scale for NATed customer sites
	// without an O(children) scan on the hot path.
	ipChildren map[string]int

	// delta is the change-only upward forwarding queue (Fleet Scalability
	// 1.12). Child heartbeats that carry material changes record into it, and
	// child delta envelopes are folded in for store-and-forward; the relay's
	// own upward heartbeat drains a bounded, acked batch. nil when the relay
	// runs standalone (no simulator driving upward heartbeats), so the pure
	// full-rollup path keeps working unchanged.
	delta *deltaTracker
	// lastSummary is the last per-customer summary emitted, so the relay only
	// re-queues a summary when its aggregates actually changed.
	lastSummary *platformtypes.FleetSummary

	// pulls holds the in-flight cache fills, one per artifact: requests for the
	// same artifact share one check and one pull from the parent, and other
	// artifacts (cached or not) never wait behind it. A pull runs on pullCtx,
	// not on a child's request, so a child that gives up waiting does not
	// cancel it; pullCtx ends only when the relay shuts down.
	pullMu    sync.Mutex
	pulls     map[string]*relayPull
	pullCtx   context.Context
	stopPulls context.CancelFunc

	// draining is set while the relay is shutting down (self-update activation
	// or SIGTERM): new child requests are refused with 503 + Retry-After so the
	// child retries the next cycle, while in-flight downloads finish within the
	// drain window. It prevents a relay from cutting a child mid-download and
	// also prevents the relay's own self-update exit from deadlocking.
	draining atomic.Bool

	// parentRejectedCred is set when the parent rejects THIS relay's credential
	// (401/403 forwarding a child check) and cleared on the next accepted
	// forward. It is a cascade-wide signal (expired/rotated license) surfaced in
	// the upward heartbeat, distinct from a child presenting a bad token.
	parentRejectedCred atomic.Bool

	// probeClient is the single shared client used by ListenerHealthy. Building
	// a fresh client (and its Transport) on every watchdog tick leaked idle
	// connections, goroutines and file descriptors; one keep-alive-disabled
	// client, reused, closes each self-probe connection cleanly.
	probeOnce   sync.Once
	probeClient *http.Client
}

type childState struct {
	Heartbeat  platformtypes.Heartbeat
	LastSeen   time.Time
	Token      string
	LastReport *platformtypes.UpdateAttempt
	SourceIP   string // address the child last connected from
	// Decommissioned marks a child that announced its own removal
	// (POST /api/v1/decommission). The mark rolls up as a child status and is
	// cleared by any subsequent genuine heartbeat (honest revival).
	Decommissioned   bool
	DecommissionedAt time.Time
}

// incIPChildLocked / decIPChildLocked maintain the per-source-IP enrolled
// child count used for NAT-aware guard scaling. r.mu must be held.
func (r *Relay) incIPChildLocked(ip string) int {
	if ip == "" {
		return 0
	}
	r.ipChildren[ip]++
	return r.ipChildren[ip]
}

func (r *Relay) decIPChildLocked(ip string) {
	if ip == "" {
		return
	}
	if n := r.ipChildren[ip] - 1; n > 0 {
		r.ipChildren[ip] = n
	} else {
		delete(r.ipChildren, ip)
	}
}

// decommissionRetention bounds how long a decommissioned child stays in relay
// state after the mark: the updates server row is the durable record, the
// relay only needs to deliver the status via rollups for a while.
const decommissionRetention = 7 * 24 * time.Hour

// NewRelay builds the relay listener component.
func NewRelay(cfg *Config, upstream *Client, logger *slog.Logger) (*Relay, error) {
	if !cfg.Relay.Enabled {
		return nil, fmt.Errorf("relay is not enabled in configuration")
	}
	if logger == nil {
		logger = slog.Default()
	}
	maxChildren := cfg.Relay.MaxChildren
	if maxChildren <= 0 {
		maxChildren = defaultRelayMaxChildren
	}
	// Size the guard's per-IP state to hold one learned entry per potential
	// child (each customer relay is a distinct source IP at the mysoc hop),
	// plus headroom for transient unknown sources.
	guardIPCap := maxChildren + guardIPStateHeadroom
	relay := &Relay{
		config:      cfg,
		upstream:    upstream,
		logger:      logger,
		guard:       newRelayGuard(guardIPCap),
		maxChildren: maxChildren,
		children:    map[string]*childState{},
		ipChildren:  map[string]int{},
		delta:       newDeltaTracker(defaultDeltaBatch),
		pulls:       map[string]*relayPull{},
	}
	relay.pullCtx, relay.stopPulls = context.WithCancel(context.Background())
	if pubHex := strings.TrimSpace(cfg.Signing.PublicKey); pubHex != "" {
		pub, err := signing.ParsePublicKeyHex(pubHex)
		if err != nil {
			return nil, fmt.Errorf("relay signing key: %w", err)
		}
		relay.publicKey = pub
	}
	if err := os.MkdirAll(cfg.Relay.CacheDir, 0700); err != nil {
		return nil, fmt.Errorf("create relay cache dir: %w", err)
	}
	relay.loadTombstones()
	return relay, nil
}

// relayGzipDecode inflates gzipped child request bodies (a child relay's
// upward rollup heartbeat can be large and is highly compressible). It sits
// inside the guard so banned/rate-limited sources are rejected before any
// decompression work. The per-handler body limit still applies to the
// inflated stream, bounding decompression.
func relayGzipDecode(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Content-Encoding") == "gzip" && req.Body != nil {
			zr, err := gzip.NewReader(req.Body)
			if err != nil {
				relayError(w, http.StatusBadRequest, "invalid gzip request body")
				return
			}
			orig := req.Body
			req.Body = &relayGzipBody{zr: zr, orig: orig}
			req.Header.Del("Content-Encoding")
			req.Header.Del("Content-Length")
			req.ContentLength = -1
		}
		next.ServeHTTP(w, req)
	})
}

type relayGzipBody struct {
	zr   *gzip.Reader
	orig io.ReadCloser
}

func (g *relayGzipBody) Read(p []byte) (int, error) { return g.zr.Read(p) }
func (g *relayGzipBody) Close() error {
	_ = g.zr.Close()
	return g.orig.Close()
}

// Serve runs the relay listener until the context is canceled.
func (r *Relay) Serve(ctx context.Context) error {
	// A relay is the cascade backbone: before it accepts a single child it
	// self-heals its cache, dropping any artifact whose bytes no longer match
	// the checksum encoded in its name. A corrupt cache must never be served
	// downstream, and a relay must never refuse to start because of one.
	r.verifyCacheIntegrity()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", r.handleHealth)
	mux.HandleFunc("POST /api/v1/heartbeat", r.handleChildHeartbeat)
	mux.HandleFunc("POST /api/v1/decommission", r.handleChildDecommission)
	mux.HandleFunc("POST /api/v1/updates/{product}/check", r.handleChildCheck)
	mux.HandleFunc("POST /api/v1/updates/{product}/report", r.handleChildReport)
	mux.HandleFunc("GET /api/v1/releases/{product}/{version}", r.handleChildReleaseMeta)
	mux.HandleFunc("GET /api/v1/releases/{product}/{version}/download", r.handleChildDownload)

	// The child-facing listener is TLS-only: the child token and telemetry
	// must never cross the network in cleartext.
	certFile, keyFile, err := ensureRelayTLS(r.config, r.logger)
	if err != nil {
		return fmt.Errorf("relay TLS material: %w", err)
	}

	// The guard fronts every route: temp-bans, per-IP rate limits, and the
	// learned-source restriction are applied before any handler runs. The drain
	// gate wraps the guard so that during shutdown new requests are refused with
	// 503 + Retry-After before any work is done, while in-flight downloads that
	// already passed the gate are allowed to finish.
	server := &http.Server{
		Addr:              r.config.Relay.Listen,
		Handler:           r.drainGate(r.guard.middleware(relayGzipDecode(mux))),
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    16 << 10,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
	}
	errCh := make(chan error, 1)
	go func() {
		r.logger.Info("relay listening",
			"listen", r.config.Relay.Listen,
			"tls_cert", certFile,
			"cache_dir", r.config.Relay.CacheDir,
			"signature_verification", r.publicKey != nil,
		)
		errCh <- server.ListenAndServeTLS(certFile, keyFile)
	}()

	select {
	case <-ctx.Done():
		// Refuse new child work, then let in-flight downloads finish within the
		// drain window so no child is cut mid-download; after that the listener
		// is forced closed so the relay's own self-update exit never deadlocks.
		r.draining.Store(true)
		drain := r.config.Relay.DrainTimeout.Duration
		if drain <= 0 {
			drain = defaultRelayDrainTimeout
		}
		r.logger.Info("relay draining before shutdown", "drain_timeout", drain)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), drain)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			r.logger.Warn("relay drain window exceeded; forcing close", "error", err)
			_ = server.Close()
		}
		r.stopPulls()
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// drainGate refuses new child requests with 503 + Retry-After while the relay
// is draining for shutdown. /health is always answered so an orchestrator can
// still observe the node. Requests already inside a handler are untouched, so
// in-flight artifact downloads complete within the drain window.
func (r *Relay) drainGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if r.draining.Load() && req.URL.Path != "/health" {
			w.Header().Set("Retry-After", "5")
			relayError(w, http.StatusServiceUnavailable, "relay is draining for restart; retry shortly")
			return
		}
		next.ServeHTTP(w, req)
	})
}

// ChildrenReport builds the recursive fleet rollup for the relay's own upward
// heartbeat. Children that are themselves relays contribute their subtree via
// the Children field of their stored heartbeat.
func (r *Relay) ChildrenReport() []platformtypes.ChildReport {
	r.mu.Lock()
	defer r.mu.Unlock()

	offlineAfter := r.config.Relay.ChildOfflineAfter.Duration
	now := time.Now()
	pruned := false
	reports := make([]platformtypes.ChildReport, 0, len(r.children))
	for id, child := range r.children {
		// Decommissioned entries are kept only long enough to deliver the
		// status upward; the server row is the durable record.
		if child.Decommissioned && now.Sub(child.DecommissionedAt) > decommissionRetention {
			delete(r.children, id)
			r.decIPChildLocked(child.SourceIP)
			pruned = true
			continue
		}
		hb := child.Heartbeat
		status := "online"
		lastSeen := child.LastSeen
		if offlineAfter > 0 && now.Sub(lastSeen) > offlineAfter {
			status = "offline"
		}
		if child.Decommissioned {
			status = "decommissioned"
			// The mark postdates any heartbeat or forwarded check by this
			// child; reporting it as the last-seen moment keeps the server's
			// rollup freshness guard from discarding the status.
			lastSeen = child.DecommissionedAt
		}
		attempt := hb.LastUpdateAttempt
		if attempt == nil || (child.LastReport != nil && child.LastReport.Timestamp.After(attempt.Timestamp)) {
			attempt = child.LastReport
		}
		system := hb.System
		reports = append(reports, platformtypes.ChildReport{
			InstanceID:        hb.InstanceID,
			InstanceType:      hb.InstanceType,
			ProductTier:       hb.ProductTier,
			CustomerID:        hb.CustomerID,
			CustomerName:      hb.CustomerName,
			Hostname:          hb.Hostname,
			UpdaterVersion:    hb.UpdaterVersion,
			Products:          hb.Products,
			System:            &system,
			Status:            status,
			LastSeen:          lastSeen,
			LastUpdateAttempt: attempt,
			Children:          hb.Children,
			SourceIP:          child.SourceIP,
		})
	}
	sort.Slice(reports, func(i, j int) bool { return reports[i].InstanceID < reports[j].InstanceID })
	if pruned {
		r.saveTombstonesLocked()
	}
	return reports
}

// ---- child-facing handlers ----

func (r *Relay) handleHealth(w http.ResponseWriter, _ *http.Request) {
	r.mu.Lock()
	count := len(r.children)
	r.mu.Unlock()
	relayJSON(w, http.StatusOK, map[string]interface{}{
		"status":   "ok",
		"role":     "relay",
		"children": count,
	})
}

// handleChildHeartbeat enrolls or refreshes a child. The first contact issues
// a relay token; later contacts must present it (trust on first contact — a
// relay restart re-adopts the token the child presents). A decommissioned
// child re-binds its token on the next honest heartbeat, so a purged reinstall
// can reclaim its instance_id; a live (non-decommissioned) binding still
// requires an exact token match.
func (r *Relay) handleChildHeartbeat(w http.ResponseWriter, req *http.Request) {
	var heartbeat platformtypes.Heartbeat
	if err := json.NewDecoder(io.LimitReader(req.Body, 4<<20)).Decode(&heartbeat); err != nil {
		relayError(w, http.StatusBadRequest, "invalid heartbeat body")
		return
	}
	if strings.TrimSpace(heartbeat.InstanceID) == "" {
		relayError(w, http.StatusBadRequest, "instance_id is required")
		return
	}
	if strings.TrimSpace(req.Header.Get("X-License-Key")) == "" {
		r.guard.noteAuthFailure(req.RemoteAddr)
		relayError(w, http.StatusUnauthorized, "a child credential (X-License-Key) is required")
		return
	}

	presented := strings.TrimSpace(req.Header.Get("X-Relay-Token"))

	r.mu.Lock()
	child, known := r.children[heartbeat.InstanceID]
	issuedToken := ""
	switch {
	case !known:
		// Bound the child map: an internet-reachable listener must not let
		// arbitrary instance_ids balloon relay memory.
		if len(r.children) >= r.maxChildren {
			r.mu.Unlock()
			r.logger.Warn("relay children capacity reached; rejecting new enrollment",
				"instance_id", heartbeat.InstanceID, "remote", req.RemoteAddr)
			relayError(w, http.StatusTooManyRequests, "relay children capacity reached")
			return
		}
		token := presented
		if token == "" {
			token = newRelayToken()
			issuedToken = token
		}
		child = &childState{Token: token}
		r.children[heartbeat.InstanceID] = child
	case child.Decommissioned:
		// Honest revival: a heartbeat contradicts the mark. A purge may have
		// wiped the child's saved relay token, so re-bind here (adopt the
		// presented token, or issue a fresh one) instead of locking the node
		// out of its own instance_id. Live, non-decommissioned bindings stay
		// strict via the mismatch case below.
		token := presented
		if token == "" {
			token = newRelayToken()
			issuedToken = token
		}
		child.Token = token
	case child.Token != "" && presented != child.Token:
		r.mu.Unlock()
		r.guard.noteAuthFailure(req.RemoteAddr)
		// Distinguish "no token against a live binding" (a first-contact race:
		// a second process read the credential before the enrolling one
		// persisted the token — retryable after re-reading) from a genuine
		// wrong-token mismatch (stale token or id reuse — investigate). Both
		// stay 401; the code lets the client branch, and the log gives the
		// forensic pair with the "child enrolled at relay" line.
		reason := "relay_token_mismatch"
		if presented == "" {
			reason = "relay_token_absent"
		}
		r.logger.Warn("relay rejected child heartbeat: token check failed",
			"instance_id", heartbeat.InstanceID, "remote", req.RemoteAddr, "reason", reason)
		relayErrorCode(w, http.StatusUnauthorized, reason, "relay token mismatch for this instance_id")
		return
	}
	// Capture prior state before overwriting so we can tell whether this
	// heartbeat is a material change worth pushing as an inventory delta.
	prevVersion := primaryVersion(child.Heartbeat)
	prevAttempt := child.Heartbeat.LastUpdateAttempt
	child.Heartbeat = heartbeat
	child.LastSeen = time.Now()
	newIP := remoteIP(req.RemoteAddr)
	oldIP := child.SourceIP
	child.SourceIP = newIP
	// Keep the per-IP enrolled-child count current for NAT-aware guard
	// scaling: a new child (oldIP=="") increments; a child that reappeared
	// behind a different NAT address moves the count.
	if oldIP != newIP {
		r.decIPChildLocked(oldIP)
		r.incIPChildLocked(newIP)
	}
	ipCount := r.ipChildren[newIP]
	// A genuine heartbeat contradicts a decommission mark: revive (honest
	// revival — reinstall without --purge, or a false mark from a leaked
	// credential, which this makes visible).
	revived := child.Decommissioned
	child.Decommissioned = false
	child.DecommissionedAt = time.Time{}
	if revived {
		r.saveTombstonesLocked()
	}
	// A heartbeat is a material inventory change only on enrollment, revival,
	// a version change, or a new update attempt — not every 60s tick. This is
	// what keeps the upward delta stream O(changes) rather than O(fleet).
	changed := !known || revived ||
		primaryVersion(heartbeat) != prevVersion ||
		attemptChanged(prevAttempt, heartbeat.LastUpdateAttempt)
	var changedReport platformtypes.ChildReport
	if changed {
		changedReport = childReport(heartbeat, "online", child.LastSeen, newIP)
	}
	childDelta := heartbeat.Delta
	r.mu.Unlock()
	r.guard.noteAuthSuccess(req.RemoteAddr)
	r.guard.setChildren(newIP, ipCount)

	// Delta bookkeeping runs off the relay lock (the tracker holds its own).
	// Record the direct child's change, then fold in the child's forwarded
	// envelope so a whole subtree's changes propagate one hop further. We ack
	// the child's cursor because ingest has durably taken ownership.
	ackCursor := uint64(0)
	if r.delta != nil {
		if changed {
			r.delta.recordNode(changedReport)
		}
		if childDelta != nil {
			r.delta.ingest(childDelta)
			ackCursor = childDelta.Cursor
		}
	}

	if issuedToken != "" {
		r.logger.Info("child enrolled at relay",
			"instance_id", heartbeat.InstanceID,
			"tier", heartbeat.ProductTier,
			"customer_id", heartbeat.CustomerID,
		)
	}
	if revived {
		r.logger.Warn("decommissioned child revived by heartbeat",
			"instance_id", heartbeat.InstanceID, "remote", req.RemoteAddr)
	}

	resp := map[string]interface{}{
		"status":      "ok",
		"updates":     []interface{}{},
		"relay_token": issuedToken,
		// Identity adoption (contract 1.11.0 Item A): the relay attests what
		// it knows so a bootstrap needs only the relay host. Static values;
		// clients adopt once and never mutate on later responses.
		"identity": r.identityObject(),
	}
	// Acknowledge the child's forwarded delta so it can prune its queue, and
	// advertise the interval hint when the operator configured one.
	if ackCursor > 0 {
		resp["ack_cursor"] = ackCursor
	}
	if hint := r.config.Relay.ChildHeartbeatInterval.Duration; hint > 0 {
		resp["heartbeat_interval_seconds"] = int(hint.Seconds())
	}
	relayJSON(w, http.StatusOK, resp)
}

// primaryVersion returns the version of a heartbeat's first product, the field
// the inventory delta keys "did this node change" on. Empty when unknown.
func primaryVersion(hb platformtypes.Heartbeat) string {
	if len(hb.Products) == 0 {
		return ""
	}
	return hb.Products[0].Version
}

// attemptChanged reports whether the last update attempt differs materially
// (a new attempt at a different version, or a success/failure flip).
func attemptChanged(prev, next *platformtypes.UpdateAttempt) bool {
	if prev == nil || next == nil {
		return prev != next
	}
	return prev.TargetVersion != next.TargetVersion ||
		prev.Success != next.Success ||
		!prev.Timestamp.Equal(next.Timestamp)
}

// childReport projects a heartbeat into a single ChildReport for the inventory
// delta stream. It mirrors the shape ChildrenReport produces for one node.
func childReport(hb platformtypes.Heartbeat, status string, lastSeen time.Time, sourceIP string) platformtypes.ChildReport {
	system := hb.System
	return platformtypes.ChildReport{
		InstanceID:       hb.InstanceID,
		InstanceType:     hb.InstanceType,
		ProductTier:      hb.ProductTier,
		ParentInstanceID: hb.ParentInstanceID,
		CustomerID:       hb.CustomerID,
		CustomerName:     hb.CustomerName,
		// Forward the child's requested enrolment ring so the server can honor
		// it when it first creates the child's row (first-create only upstream).
		RequestedUpdateGroup: hb.RequestedUpdateGroup,
		Hostname:             hb.Hostname,
		UpdaterVersion:       hb.UpdaterVersion,
		Products:             hb.Products,
		System:               &system,
		Status:               status,
		LastSeen:             lastSeen,
		LastUpdateAttempt:    hb.LastUpdateAttempt,
		SourceIP:             sourceIP,
	}
}

// identityObject builds the relay-attested identity for enrollment responses:
// always the relay's own instance id as the parent, plus the customer
// identity when configured. Unknown fields are omitted, never empty strings.
func (r *Relay) identityObject() map[string]string {
	identity := map[string]string{
		"parent_instance_id": strings.TrimSpace(r.config.Instance.ID),
	}
	if c := strings.TrimSpace(r.config.Instance.CustomerID); c != "" {
		identity["customer_id"] = c
	}
	if n := strings.TrimSpace(r.config.Instance.CustomerName); n != "" {
		identity["customer_name"] = n
	}
	return identity
}

// handleChildDecommission marks a child as cleanly removed (contract 1.11.0
// Item B). Idempotent by design: repeat calls, already-decommissioned and
// unknown instance ids all ack — a goodbye is never worth retrying into a
// ban. The mark reaches the updates server as a child status in the next
// rollup and is cleared by any subsequent genuine heartbeat.
func (r *Relay) handleChildDecommission(w http.ResponseWriter, req *http.Request) {
	var body struct {
		InstanceID string `json:"instance_id"`
	}
	if err := json.NewDecoder(io.LimitReader(req.Body, 1<<20)).Decode(&body); err != nil {
		relayError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	instanceID := strings.TrimSpace(body.InstanceID)
	if instanceID == "" {
		relayError(w, http.StatusBadRequest, "instance_id is required")
		return
	}
	if !r.authorizeChild(w, req, instanceID) {
		return
	}

	now := time.Now()
	r.mu.Lock()
	child, known := r.children[instanceID]
	if !known {
		// Tombstone: the relay may have restarted and forgotten the child;
		// the mark must still roll up. Bounded like enrollment — on a full
		// relay the call still acks (best-effort goodbye), it just cannot
		// be recorded.
		if len(r.children) >= r.maxChildren {
			r.mu.Unlock()
			r.logger.Warn("relay at children capacity; decommission mark dropped",
				"instance_id", instanceID)
			relayJSON(w, http.StatusOK, map[string]string{"status": "decommissioned"})
			return
		}
		child = &childState{
			Heartbeat: platformtypes.Heartbeat{InstanceID: instanceID},
			LastSeen:  now,
		}
		r.children[instanceID] = child
	}
	already := child.Decommissioned
	child.Decommissioned = true
	if child.DecommissionedAt.IsZero() {
		child.DecommissionedAt = now
	}
	r.saveTombstonesLocked()
	r.mu.Unlock()

	if !already {
		r.logger.Info("child decommissioned",
			"instance_id", instanceID, "remote", req.RemoteAddr)
	}
	relayJSON(w, http.StatusOK, map[string]string{"status": "decommissioned"})
}

// tombstonePath is the persisted set of decommission marks: a relay restart
// must not lose a mark before the rollup has delivered it.
func (r *Relay) tombstonePath() string {
	return filepath.Join(r.config.Relay.CacheDir, "decommissioned.json")
}

// saveTombstonesLocked persists current decommission marks; r.mu must be held.
func (r *Relay) saveTombstonesLocked() {
	snapshot := map[string]time.Time{}
	for id, child := range r.children {
		if child.Decommissioned {
			snapshot[id] = child.DecommissionedAt
		}
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return
	}
	if err := os.WriteFile(r.tombstonePath(), data, 0600); err != nil {
		r.logger.Warn("persist decommission tombstones", "error", err)
	}
}

// loadTombstones restores decommission marks at startup, dropping expired ones.
func (r *Relay) loadTombstones() {
	data, err := os.ReadFile(r.tombstonePath())
	if err != nil {
		return
	}
	var snapshot map[string]time.Time
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, at := range snapshot {
		if now.Sub(at) > decommissionRetention || len(r.children) >= r.maxChildren {
			continue
		}
		child, ok := r.children[id]
		if !ok {
			child = &childState{
				Heartbeat: platformtypes.Heartbeat{InstanceID: id},
				LastSeen:  at,
			}
			r.children[id] = child
		}
		child.Decommissioned = true
		child.DecommissionedAt = at
	}
}

// handleChildCheck forwards the child's update check upstream using the
// relay's own credential, then rewrites the download URL to point at this
// relay so the artifact is served from the verified cache.
func (r *Relay) handleChildCheck(w http.ResponseWriter, req *http.Request) {
	product := req.PathValue("product")
	if !productNamePattern.MatchString(product) {
		relayError(w, http.StatusBadRequest, "invalid product name")
		return
	}
	var checkReq UpdateCheckRequest
	if err := json.NewDecoder(io.LimitReader(req.Body, 1<<20)).Decode(&checkReq); err != nil {
		relayError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if !r.authorizeChild(w, req, checkReq.InstanceID) {
		return
	}
	// Backfill requested_update_group from the child's cached heartbeat when an
	// older child updater omitted it from the check payload, so a relayed child's
	// first check honors its enrolment ring before the first rollup lands.
	if checkReq.RequestedUpdateGroup == "" {
		r.mu.Lock()
		if child, ok := r.children[checkReq.InstanceID]; ok {
			checkReq.RequestedUpdateGroup = child.Heartbeat.RequestedUpdateGroup
		}
		r.mu.Unlock()
	}

	offer, upstreamFields, err := r.upstream.CheckUpdateRaw(req.Context(), product, checkReq)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			// A parent that rejects the relay's own credential is a cascade-wide
			// problem (expired/rotated license), distinct from a child's bad
			// request. Record it so it surfaces in the upward rollup.
			if apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden {
				r.noteParentCredentialRejected(apiErr.StatusCode)
			}
			relayError(w, apiErr.StatusCode, apiErr.Message)
			return
		}
		relayError(w, http.StatusBadGateway, "upstream check failed: "+err.Error())
		return
	}
	// The parent accepted the relay's credential on this forward.
	r.parentRejectedCred.Store(false)

	if !offer.UpdateAvailable {
		relayJSON(w, http.StatusOK, map[string]interface{}{
			"update_available": false,
			"current_version":  checkReq.CurrentVersion,
			"update_group":     offer.UpdateGroup,
		})
		return
	}

	// The child downloads from this relay, never directly upstream.
	localURL := fmt.Sprintf("/api/v1/releases/%s/%s/download", product, offer.LatestVersion)
	if offer.ProtocolVersion != "" && offer.SelectedArtifactKind != "" {
		if offer.SelectedArtifactKind != "bootstrap" && offer.SelectedArtifactKind != "update" {
			relayError(w, http.StatusBadGateway, "invalid artifact kind")
			return
		}
		localURL += "?artifact_kind=" + offer.SelectedArtifactKind
	}

	// Start from the upstream object verbatim so any additive field a future
	// server adds — one this relay build has no struct field for — is forwarded
	// to the child untouched (invariant 8: a new protocol field must survive an
	// old relay hop). We then override only what the relay is authoritative for.
	response := map[string]interface{}{}
	for k, v := range upstreamFields {
		response[k] = v
	}
	// The relay rewrites the download target to itself and re-asserts the
	// integrity-critical fields from the typed offer (normalized checksum,
	// verified signature), never trusting a stray upstream download URL.
	response["update_available"] = true
	response["latest_version"] = offer.LatestVersion
	response["download_url"] = localURL
	response["update_url"] = localURL
	response["sha256"] = offer.Checksum
	response["signature"] = offer.Signature
	response["update_group"] = offer.UpdateGroup
	if offer.ReleaseNotes != "" {
		response["release_notes"] = offer.ReleaseNotes
	}
	if offer.Channel != "" {
		response["channel"] = offer.Channel
	}
	if offer.ProtocolVersion != "" {
		response["protocol_version"] = offer.ProtocolVersion
		response["artifacts"] = offer.Artifacts
		response["selected_artifact_kind"] = offer.SelectedArtifactKind
		response["dependency_validation"] = offer.DependencyValidation
		response["required_dependencies"] = offer.RequiredDependencies
	}
	relayJSON(w, http.StatusOK, response)
}

// handleChildReport records the child's install result; it surfaces in the
// next rollup so failures are visible at every level up to the updates server.
func (r *Relay) handleChildReport(w http.ResponseWriter, req *http.Request) {
	product := req.PathValue("product")
	var report UpdateReportRequest
	if err := json.NewDecoder(io.LimitReader(req.Body, 1<<20)).Decode(&report); err != nil {
		relayError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if !r.authorizeChild(w, req, report.InstanceID) {
		return
	}

	r.mu.Lock()
	if child, ok := r.children[report.InstanceID]; ok {
		child.LastReport = &platformtypes.UpdateAttempt{
			FromVersion:           report.FromVersion,
			TargetVersion:         report.ToVersion,
			Success:               report.Success,
			Error:                 report.Error,
			Timestamp:             time.Now().UTC(),
			UnavailableSeconds:    report.UnavailableSeconds,
			AvailabilityViolation: report.AvailabilityViolation,
			SelectedArtifactKind:  report.SelectedArtifactKind,
			DependencyValidation:  report.DependencyValidation,
			ArtifactDigest:        report.ArtifactDigest,
		}
	}
	r.mu.Unlock()

	r.logger.Info("child update report",
		"instance_id", report.InstanceID,
		"product", product,
		"from", report.FromVersion,
		"to", report.ToVersion,
		"success", report.Success,
		"unavailable_seconds", report.UnavailableSeconds,
		"availability_violation", report.AvailabilityViolation,
	)
	relayJSON(w, http.StatusOK, map[string]interface{}{"status": "ok"})
}

// handleChildDownload serves an artifact from the verified pull-through cache,
// fetching and verifying it from the parent on first request.
func (r *Relay) handleChildDownload(w http.ResponseWriter, req *http.Request) {
	product := req.PathValue("product")
	version := req.PathValue("version")
	if !productNamePattern.MatchString(product) || strings.ContainsAny(version, "/\\") {
		relayError(w, http.StatusBadRequest, "invalid product or version")
		return
	}
	if strings.TrimSpace(req.Header.Get("X-License-Key")) == "" {
		relayError(w, http.StatusUnauthorized, "a child credential (X-License-Key) is required")
		return
	}

	meta, path, err := r.ensureCached(req.Context(), product, version, req.URL.Query().Get("artifact_kind"))
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			relayError(w, apiErr.StatusCode, apiErr.Message)
			return
		}
		r.logger.Error("relay pull-through failed", "product", product, "version", version, "error", err)
		relayError(w, http.StatusBadGateway, err.Error())
		return
	}

	file, err := os.Open(path)
	if err != nil {
		relayError(w, http.StatusInternalServerError, "cached artifact unavailable")
		return
	}
	defer file.Close()

	w.Header().Set("Content-Type", "application/octet-stream")
	if info, err := file.Stat(); err == nil {
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	}
	w.Header().Set("Content-Disposition", "attachment; filename="+filepath.Base(path))
	w.Header().Set("X-Checksum-SHA256", meta.Checksum)
	if meta.Signature != "" {
		w.Header().Set("X-Signature-Ed25519", meta.Signature)
	}
	io.Copy(w, file)
}

// handleChildReleaseMeta proxies release metadata (checksum, signature, size)
// from the parent, so a child that is itself a relay can verify artifacts
// before caching. Without this route the cascade breaks past one relay hop.
func (r *Relay) handleChildReleaseMeta(w http.ResponseWriter, req *http.Request) {
	product := req.PathValue("product")
	version := req.PathValue("version")
	if !productNamePattern.MatchString(product) || strings.ContainsAny(version, "/\\") {
		relayError(w, http.StatusBadRequest, "invalid product or version")
		return
	}
	if strings.TrimSpace(req.Header.Get("X-License-Key")) == "" {
		relayError(w, http.StatusUnauthorized, "a child credential (X-License-Key) is required")
		return
	}

	meta, err := r.upstream.GetReleaseMeta(req.Context(), product, version, req.URL.Query().Get("artifact_kind"))
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			relayError(w, apiErr.StatusCode, apiErr.Message)
			return
		}
		relayError(w, http.StatusBadGateway, "upstream metadata fetch failed: "+err.Error())
		return
	}
	relayJSON(w, http.StatusOK, releaseMetaBody(meta))
}

// releaseMetaBody renders release metadata for children as a superset of the
// upstream object: the guide's canonical flat keys (product, size) are
// guaranteed for leaf agents, while the upstream field names (product_name,
// artifact_size, checksum, signature, ...) remain for downstream relays that
// parse the Release struct. Both consumers stay satisfied by one payload.
func releaseMetaBody(meta *platformtypes.Release) map[string]interface{} {
	body := map[string]interface{}{}
	if raw, err := json.Marshal(meta); err == nil {
		_ = json.Unmarshal(raw, &body)
	}
	body["product"] = meta.ProductName
	body["size"] = meta.ArtifactSize
	if len(meta.Manifest.ArtifactVariants) > 0 {
		body["artifacts"] = meta.Manifest.ArtifactVariants
	}
	return body
}

// ensureCached returns release metadata and the local path of the verified
// artifact, downloading it from the parent if the cache misses. It waits for
// the shared cache fill (see pulls) until ctx ends.
func (r *Relay) ensureCached(
	ctx context.Context,
	product, version string,
	kinds ...string,
) (*platformtypes.Release, string, error) {
	meta, err := r.upstream.GetReleaseMeta(ctx, product, version, kinds...)
	if err != nil {
		return nil, "", fmt.Errorf("fetch release metadata: %w", err)
	}

	kind := ""
	if len(kinds) > 0 {
		kind = kinds[0]
	}
	if kind != "" {
		if err := artifactprotocol.ValidateArtifacts(product, version, meta.Manifest.ArtifactVariants); err != nil {
			return nil, "", err
		}
		found := false
		for _, a := range meta.Manifest.ArtifactVariants {
			if a.Kind == kind {
				if err := artifactprotocol.Verify(r.publicKey, a); err != nil {
					return nil, "", err
				}
				meta.Checksum = a.Checksum
				meta.Signature = a.Signature
				meta.ArtifactSize = a.Size
				found = true
			}
		}
		if !found {
			return nil, "", fmt.Errorf("unknown artifact variant")
		}
	}
	// The cascade's integrity guarantee: verify the origin signature before
	// serving anything downstream.
	if r.publicKey != nil {
		if err := signing.Verify(r.publicKey, product, version, meta.Checksum, meta.Signature); err != nil {
			return nil, "", fmt.Errorf("refusing to relay %s %s: %w", product, version, err)
		}
	} else if r.config.Signing.Require {
		return nil, "", fmt.Errorf("signing.require is set but no public key is configured")
	}

	fileName := fmt.Sprintf("%s-%s.artifact", product, version)
	if kind != "" {
		fileName = fmt.Sprintf("%s-%s-%s-%s.artifact", product, version, kind, meta.Checksum)
	}
	cachePath := filepath.Join(r.config.Relay.CacheDir, safeFileName(fileName))
	pull := r.startPull(cachePath, func(ctx context.Context) (string, error) {
		return r.fillCache(ctx, product, version, kind, fileName, cachePath, meta)
	})
	select {
	case <-pull.done:
		if pull.err != nil {
			return nil, "", pull.err
		}
		return meta, pull.path, nil
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}
}

// relayPull is one in-flight cache fill; path and err are set before done
// closes.
type relayPull struct {
	done chan struct{}
	path string
	err  error
}

// startPull returns the in-flight fill for key, starting fill if there is none.
// The fill runs under the same budget as a product phase, pushed back while
// the artifact downloads at a healthy speed, so a parent that never answers
// cannot hold the slot forever.
func (r *Relay) startPull(key string, fill func(context.Context) (string, error)) *relayPull {
	r.pullMu.Lock()
	defer r.pullMu.Unlock()
	if p, ok := r.pulls[key]; ok {
		return p
	}
	p := &relayPull{done: make(chan struct{})}
	r.pulls[key] = p
	go func() {
		ctx, cancel := withBudget(r.pullCtx, r.config.productTimeout())
		defer cancel()
		p.path, p.err = fill(ctx)
		r.pullMu.Lock()
		delete(r.pulls, key)
		r.pullMu.Unlock()
		close(p.done)
	}()
	return p
}

// fillCache returns cachePath when it already holds the verified artifact, and
// otherwise pulls it from the parent.
func (r *Relay) fillCache(
	ctx context.Context,
	product, version, kind, fileName, cachePath string,
	meta *platformtypes.Release,
) (string, error) {
	if info, err := os.Stat(cachePath); err == nil && info.Size() > 0 {
		if kind == "" {
			return cachePath, nil
		}
		f, err := os.Open(cachePath)
		if err == nil {
			h := sha256.New()
			_, copyErr := io.Copy(h, f)
			f.Close()
			if copyErr == nil && info.Size() == meta.ArtifactSize && hex.EncodeToString(h.Sum(nil)) == meta.Checksum {
				return cachePath, nil
			}
		}
		if err := os.Remove(cachePath); err != nil {
			return "", err
		}
	}

	downloadURL := fmt.Sprintf("/api/v1/releases/%s/%s/download", product, version)
	if kind != "" {
		downloadURL += "?artifact_kind=" + kind
	}
	result, err := r.upstream.DownloadArtifact(
		ctx,
		downloadURL,
		meta.Checksum,
		r.config.Relay.CacheDir,
		fileName,
		r.config.Relay.MaxArtifactBytes,
	)
	if err != nil {
		return "", fmt.Errorf("pull artifact from parent: %w", err)
	}
	r.logger.Info("artifact cached at relay",
		"product", product,
		"version", version,
		"bytes", result.Size,
		"sha256", result.Checksum,
	)
	return result.Path, nil
}

// authorizeChild enforces credential presence and, for known children, the
// relay token issued at enrollment.
func (r *Relay) authorizeChild(w http.ResponseWriter, req *http.Request, instanceID string) bool {
	if strings.TrimSpace(req.Header.Get("X-License-Key")) == "" {
		r.guard.noteAuthFailure(req.RemoteAddr)
		relayError(w, http.StatusUnauthorized, "a child credential (X-License-Key) is required")
		return false
	}
	presented := strings.TrimSpace(req.Header.Get("X-Relay-Token"))
	r.mu.Lock()
	if child, ok := r.children[instanceID]; ok && child.Token != "" && presented != child.Token {
		r.mu.Unlock()
		r.guard.noteAuthFailure(req.RemoteAddr)
		reason := "relay_token_mismatch"
		if presented == "" {
			reason = "relay_token_absent"
		}
		r.logger.Warn("relay rejected child request: token check failed",
			"instance_id", instanceID, "remote", req.RemoteAddr, "path", req.URL.Path, "reason", reason)
		relayErrorCode(w, http.StatusUnauthorized, reason, "relay token mismatch for this instance_id")
		return false
	}
	r.mu.Unlock()
	r.guard.noteAuthSuccess(req.RemoteAddr)
	return true
}

// GuardStats exposes the port-protection counters for the upward heartbeat.
func (r *Relay) GuardStats() *platformtypes.RelayGuardStats {
	return r.guard.Stats()
}

// noteParentCredentialRejected records that the parent rejected this relay's own
// credential while forwarding a child check. It is cascade-wide (an expired or
// rotated license), so it is surfaced in the upward heartbeat for operators.
func (r *Relay) noteParentCredentialRejected(status int) {
	if !r.parentRejectedCred.Swap(true) {
		r.logger.Warn("parent rejected this relay's credential forwarding a child check",
			"status", status)
	}
}

// ParentCredentialRejected reports whether the parent last rejected this relay's
// credential. Wired into the simulator's heartbeat via SetParentCredentialProbe.
func (r *Relay) ParentCredentialRejected() bool { return r.parentRejectedCred.Load() }

// ListenerHealthy probes the relay's own child-facing listener over a bounded
// TLS GET /health. A relay whose listener is wedged is a dead cascade: the
// systemd watchdog must be allowed to lapse so the process is restarted rather
// than kept alive. Wired into the simulator via SetRelayListenerProbe.
func (r *Relay) ListenerHealthy() bool {
	host, port, err := net.SplitHostPort(r.config.Relay.Listen)
	if err != nil || port == "" {
		return false
	}
	// Probe the host the listener is actually bound to. A wildcard or unspecified
	// bind (":18443", "0.0.0.0:18443", "[::]:18443") is reached via loopback of
	// the matching family; a specific bind host is dialed directly. Either way
	// the self-probe matches the loopback /health guard exemption for the common
	// wildcard case, and reaches a single-IP bind for the rare pinned case.
	target := net.JoinHostPort(selfProbeHost(host), port)
	resp, err := r.listenerProbeClient().Get("https://" + target + "/health")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	return resp.StatusCode == http.StatusOK
}

// listenerProbeClient returns the shared, keep-alive-disabled client used for
// the loopback self-probe. Built once and reused so repeated watchdog ticks do
// not leak idle connections or goroutines.
func (r *Relay) listenerProbeClient() *http.Client {
	r.probeOnce.Do(func() {
		r.probeClient = &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{
				// Self-probe of our own self-signed listener: we are not
				// authenticating the cert, only confirming the listener answers.
				TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // localhost self-probe
				DisableKeepAlives: true,
				MaxIdleConns:      1,
				IdleConnTimeout:   time.Second,
			},
		}
	})
	return r.probeClient
}

// selfProbeHost maps a listener bind host to the address to dial for a loopback
// self-probe. Unspecified/wildcard binds map to loopback of the right family;
// a specific host is returned unchanged.
func selfProbeHost(bindHost string) string {
	if bindHost == "" {
		return "127.0.0.1"
	}
	if ip := net.ParseIP(bindHost); ip != nil && ip.IsUnspecified() {
		if ip.To4() == nil {
			return "::1"
		}
		return "127.0.0.1"
	}
	return bindHost
}

// verifyCacheIntegrity scans the pull-through cache at startup and removes any
// artifact whose on-disk bytes no longer hash to the checksum encoded in its
// file name (product-version-kind-<sha256>.artifact). Those are the self-update
// and update artifacts the cascade serves; a silent bit-flip there would ship a
// corrupt binary to every child. Files without an embedded checksum are left
// alone (they are re-verified against upstream metadata on each cache hit).
func (r *Relay) verifyCacheIntegrity() {
	dir := r.config.Relay.CacheDir
	if dir == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			r.logger.Warn("relay cache integrity scan skipped", "dir", dir, "error", err)
		}
		return
	}
	checked, removed := 0, 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".artifact") {
			continue
		}
		want := checksumFromCacheName(entry.Name())
		if want == "" {
			continue // no embedded checksum to verify against
		}
		checked++
		path := filepath.Join(dir, entry.Name())
		ok, err := fileMatchesChecksum(path, want)
		if err != nil {
			r.logger.Warn("relay cache integrity read failed", "file", entry.Name(), "error", err)
			continue
		}
		if !ok {
			if rmErr := os.Remove(path); rmErr != nil {
				r.logger.Error("relay cache integrity: corrupt artifact could not be removed",
					"file", entry.Name(), "error", rmErr)
				continue
			}
			removed++
			r.logger.Warn("relay cache integrity: removed corrupt artifact", "file", entry.Name())
		}
	}
	if checked > 0 {
		r.logger.Info("relay cache integrity verified", "checked", checked, "removed", removed)
	}
}

// checksumFromCacheName extracts the 64-hex sha256 encoded as the last dash
// segment of a cache file name (product-version-kind-<sha256>.artifact), or ""
// when the name carries no embedded checksum.
func checksumFromCacheName(name string) string {
	base := strings.TrimSuffix(name, ".artifact")
	idx := strings.LastIndex(base, "-")
	if idx < 0 {
		return ""
	}
	candidate := base[idx+1:]
	if len(candidate) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(candidate); err != nil {
		return ""
	}
	return candidate
}

// fileMatchesChecksum streams a file through sha256 and compares to want.
func fileMatchesChecksum(path, want string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == want, nil
}

// DeltaEnvelope drains the next bounded, change-only batch for the relay's own
// upward heartbeat (Fleet Scalability 1.12). It first refreshes the relay's
// per-customer summary so an aggregate change (e.g. leaves crossing offline)
// rides the same acked stream, then returns the sequenced batch. It returns
// nil when nothing changed since the parent's last ack, so a steady-state
// cascade heartbeat carries no rollup at all.
func (r *Relay) DeltaEnvelope() *platformtypes.DeltaEnvelope {
	if r.delta == nil {
		return nil
	}
	r.refreshOwnSummary()
	return r.delta.envelope()
}

// AckUpstream prunes the relay's forwarding queue up to the cursor the parent
// acknowledged in its heartbeat response.
func (r *Relay) AckUpstream(cursor uint64) {
	if r.delta != nil {
		r.delta.ack(cursor)
	}
}

// refreshOwnSummary recomputes this relay's per-customer aggregate from its
// direct children and, when it changed since the last emit, queues it on the
// delta summary stream. Recomputation happens once per upward heartbeat cycle
// (not per child heartbeat), so it stays O(children) per cycle rather than
// O(children^2).
func (r *Relay) refreshOwnSummary() {
	offlineAfter := r.config.Relay.ChildOfflineAfter.Duration
	now := time.Now()
	summary := platformtypes.FleetSummary{
		CustomerID:   strings.TrimSpace(r.config.Instance.CustomerID),
		CustomerName: strings.TrimSpace(r.config.Instance.CustomerName),
		ReporterID:   strings.TrimSpace(r.config.Instance.ID),
		Versions:     map[string]int{},
	}
	r.mu.Lock()
	for _, child := range r.children {
		summary.Total++
		switch {
		case child.Decommissioned:
			summary.Decommissioned++
		case offlineAfter > 0 && now.Sub(child.LastSeen) > offlineAfter:
			summary.Offline++
		default:
			summary.Online++
		}
		if a := child.Heartbeat.LastUpdateAttempt; a != nil && !a.Success {
			summary.FailedUpdates++
		}
		for _, p := range child.Heartbeat.Products {
			if p.Version != "" {
				summary.Versions[p.Name+"@"+p.Version]++
			}
		}
	}
	changed := r.summaryChangedLocked(summary)
	if changed {
		snapshot := summary
		r.lastSummary = &snapshot
	}
	r.mu.Unlock()

	if changed {
		summary.StatusReportedAt = now
		r.delta.recordSummary(summary)
	}
}

// summaryChangedLocked compares a freshly computed summary to the last emitted
// one, ignoring the timestamp: only a real aggregate change re-queues it.
// r.mu must be held.
func (r *Relay) summaryChangedLocked(s platformtypes.FleetSummary) bool {
	prev := r.lastSummary
	if prev == nil {
		return true
	}
	if prev.Total != s.Total || prev.Online != s.Online || prev.Offline != s.Offline ||
		prev.Decommissioned != s.Decommissioned || prev.FailedUpdates != s.FailedUpdates ||
		len(prev.Versions) != len(s.Versions) {
		return true
	}
	for k, v := range s.Versions {
		if prev.Versions[k] != v {
			return true
		}
	}
	return false
}

func newRelayToken() string {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("rt_%d", time.Now().UnixNano())
	}
	return "rt_" + hex.EncodeToString(buf)
}

func relayJSON(w http.ResponseWriter, status int, body interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func relayError(w http.ResponseWriter, status int, message string) {
	relayJSON(w, status, map[string]string{"error": message})
}

// relayErrorCode is relayError plus a stable machine-readable "code" so a child
// client can branch on the reason (e.g. retry a first-contact race) without
// parsing the human message. Adding the field is backward-compatible: callers
// that only read "error" are unaffected.
func relayErrorCode(w http.ResponseWriter, status int, code, message string) {
	relayJSON(w, status, map[string]string{"error": message, "code": code})
}
