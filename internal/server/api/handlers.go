package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/cyfox-labs/updates-mysoc-ai/internal/server/catalog"
	"github.com/cyfox-labs/updates-mysoc-ai/internal/server/licensing"
	"github.com/cyfox-labs/updates-mysoc-ai/internal/server/releases"
	"github.com/cyfox-labs/updates-mysoc-ai/internal/server/storage"
	"github.com/cyfox-labs/updates-mysoc-ai/pkg/artifactprotocol"
	"github.com/cyfox-labs/updates-mysoc-ai/pkg/types"
)

// getClientIP extracts client IP from request, respecting proxy headers
// NOTE: X-Forwarded-For is only trusted if you control the proxy chain
func getClientIP(r *http.Request) string {
	// Prefer X-Real-IP (typically set by nginx/proxy you control)
	if xri := r.Header.Get("X-Real-IP"); xri != "" {
		return xri
	}
	// X-Forwarded-For - take first IP (client), but be aware this is spoofable
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		return strings.TrimSpace(parts[0])
	}
	// Fall back to direct connection
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr // Return as-is if SplitHostPort fails
	}
	return ip
}

// Version and GitCommit identify the running server build, injected from the
// main package at startup (populated via -ldflags).
var (
	Version   = "dev"
	GitCommit = "unknown"
)

// requireLicense enforces a valid, active, unexpired X-License-Key on the
// agent data plane (heartbeat, update check/report, artifact download). On
// failure it writes the 401 response and returns nil.
func (s *Server) requireLicense(w http.ResponseWriter, r *http.Request) *types.License {
	licenseKey := strings.TrimSpace(r.Header.Get("X-License-Key"))
	if licenseKey == "" {
		writeError(w, http.StatusUnauthorized, "a valid X-License-Key is required")
		return nil
	}
	licenseSvc := licensing.NewService(s.db)
	license, err := licenseSvc.ValidateLicense(r.Context(), licenseKey)
	if err != nil || license == nil {
		writeError(w, http.StatusUnauthorized, "invalid license key")
		return nil
	}
	if !license.IsActive {
		writeError(w, http.StatusUnauthorized, "license is deactivated")
		return nil
	}
	if !license.ExpiresAt.IsZero() && license.ExpiresAt.Before(time.Now()) {
		writeError(w, http.StatusUnauthorized, "license has expired")
		return nil
	}
	return license
}

// licenseAuthorizesTier checks a claimed tier against the license. Only
// new-style keys (license.Product set) constrain the claim; legacy keys keep
// their pre-1.8.0 behavior.
func licenseAuthorizesTier(license *types.License, tier string) bool {
	if license == nil || license.Product == "" || tier == "" {
		return true
	}
	for _, p := range license.Products {
		if p == tier {
			return true
		}
	}
	return false
}

// Health check response
type HealthResponse struct {
	Status  string `json:"status"`
	Version string `json:"version"`
	Commit  string `json:"commit"`
	// Backend kinds for the dashboard's settings page. Labels only — never
	// paths, hosts or credentials. Omitted when unknown.
	Database string `json:"database,omitempty"`
	Storage  string `json:"storage,omitempty"`
}

// storageKind names the artifact storage backend actually in use.
func storageKind(st storage.Storage) string {
	switch st.(type) {
	case *storage.LocalStorage:
		return "local"
	case nil:
		return ""
	default:
		return "other"
	}
}

// handleHealth returns server health status
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	resp := HealthResponse{
		Status:  "ok",
		Version: Version,
		Commit:  GitCommit,
		Storage: storageKind(s.storage),
	}
	if s.db != nil && s.db.Pool != nil {
		resp.Database = "postgresql"
	}
	writeJSON(w, http.StatusOK, resp)
}

// License handlers

func (s *Server) handleLicenseActivate(w http.ResponseWriter, r *http.Request) {
	var req types.LicenseActivationRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.LicenseKey == "" {
		writeError(w, http.StatusBadRequest, "license_key is required")
		return
	}

	svc := licensing.NewService(s.db)
	resp, err := svc.ActivateLicense(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if !resp.Success {
		writeJSON(w, http.StatusBadRequest, resp)
		return
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleLicenseValidate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LicenseKey string `json:"license_key"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	svc := licensing.NewService(s.db)
	license, err := svc.ValidateLicense(r.Context(), req.LicenseKey)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if license == nil {
		writeJSON(w, http.StatusNotFound, map[string]interface{}{
			"valid": false,
			"error": "license not found",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"valid":      license.IsActive,
		"license":    license,
		"expires_at": license.ExpiresAt,
	})
}

// Release handlers

func (s *Server) handleListReleases(w http.ResponseWriter, r *http.Request) {
	svc := s.releaseService()
	releaseList, err := svc.ListReleases(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, releaseList)
}

func (s *Server) handleUploadRelease(w http.ResponseWriter, r *http.Request) {
	// Check admin auth via middleware already

	// No fixed size cap: an upload is bounded by the free disk it lands on
	// (the ParseMultipartForm memory limit alone does not cap request bytes).
	transfer, limit, ok := s.receiveArtifact(w, r, true)
	if !ok {
		return
	}
	// Spill large uploads to temporary disk.
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		if !writeUploadTooLarge(w, err, limit) {
			writeError(w, http.StatusBadRequest, "failed to parse form")
		}
		return
	}
	transfer.respondWithin(s.config.Server.UploadTimeout)

	defer r.MultipartForm.RemoveAll()
	productName := r.FormValue("product")
	version := r.FormValue("version")
	channel := r.FormValue("channel")
	if channel == "" {
		channel = "stable"
	}
	releaseNotes := r.FormValue("release_notes")
	artifactKind := r.FormValue("artifact_kind")
	if artifactKind != "" && artifactKind != "bootstrap" && artifactKind != "update" {
		writeError(w, http.StatusBadRequest, "artifact_kind must be bootstrap or update")
		return
	}

	// Parse target groups (comma-separated or multiple form values)
	var targetGroups []string
	rawTargetGroups := r.FormValue("target_groups")
	if rawTargetGroups != "" {
		// Support comma-separated values: "alpha,beta,stable,production"
		for _, g := range strings.Split(rawTargetGroups, ",") {
			g = strings.TrimSpace(g)
			if g != "" {
				targetGroups = append(targetGroups, g)
			}
		}
	}
	// Also support multiple form values: target_groups[]=alpha&target_groups[]=beta
	if tgs := r.Form["target_groups[]"]; len(tgs) > 0 {
		targetGroups = append(targetGroups, tgs...)
	}

	// Validate target group names: any explicit list must be a duplicate-free,
	// cumulative prefix starting at alpha (matching the edit endpoints). When
	// omitted, CreateRelease defaults to alpha only.
	if len(targetGroups) > 0 {
		if err := validateCumulativeGroups(targetGroups); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("%s (raw form value: %q)", err.Error(), rawTargetGroups))
			return
		}
	}

	// Log parsed groups for debugging
	fmt.Printf("[upload-release] product=%s version=%s raw_target_groups=%q parsed_groups=%v\n", productName, version, rawTargetGroups, targetGroups)

	if productName == "" || version == "" {
		writeError(w, http.StatusBadRequest, "product and version are required")
		return
	}

	// Independent publication uses one file and its signed identity/dependency metadata.
	if metadata := r.FormValue("artifact_metadata"); metadata != "" {
		if !s.config.Server.DualArtifactAlpha {
			writeError(w, 409, "artifact publication is not enabled")
			return
		}
		if prefix := s.config.Server.DualArtifactChannelPrefix; prefix != "" && channel != prefix+productName {
			writeError(w, 400, "artifact qualification requires channel "+prefix+productName)
			return
		}
		if len(targetGroups) != 1 || targetGroups[0] != "alpha" {
			writeError(w, 400, "artifact qualification requires alpha only")
			return
		}
		var a types.Artifact
		dec := json.NewDecoder(strings.NewReader(metadata))
		dec.DisallowUnknownFields()
		if dec.Decode(&a) != nil || dec.Decode(new(any)) != io.EOF {
			writeError(w, 400, "invalid artifact_metadata")
			return
		}
		if a.Kind != artifactKind || (artifactKind != "bootstrap" && artifactKind != "update") {
			writeError(w, 400, "artifact kind mismatch")
			return
		}
		if err := artifactprotocol.ValidateArtifacts(productName, version, []types.Artifact{a}); err != nil {
			writeError(w, 400, err.Error())
			return
		}
		f, h, err := r.FormFile("artifact")
		if err != nil {
			writeError(w, 400, "artifact file required")
			return
		}
		defer f.Close()
		if h.Filename != a.Name || h.Size != a.Size {
			writeError(w, 400, "artifact filename/size mismatch")
			return
		}
		release, err := s.releaseService().CreateDualRelease(r.Context(), releases.CreateReleaseRequest{ProductName: productName, Version: version, Channel: channel, TargetGroups: targetGroups, ReleaseNotes: releaseNotes, ArtifactKind: artifactKind}, []releases.VariantUpload{{Artifact: a, File: f}})
		if errors.Is(err, releases.ErrReleaseExists) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil {
			writeError(w, 400, err.Error())
			return
		}
		writeJSON(w, 201, release)
		return
	}

	if metadata := r.FormValue("artifact_variants"); metadata != "" {
		if !s.config.Server.DualArtifactAlpha {
			writeError(w, http.StatusConflict, "dual artifacts are not enabled")
			return
		}
		if prefix := s.config.Server.DualArtifactChannelPrefix; prefix != "" && channel != prefix+productName {
			writeError(w, http.StatusBadRequest, "dual artifact qualification requires channel "+prefix+productName)
			return
		}
		var variants []types.Artifact
		decoder := json.NewDecoder(strings.NewReader(metadata))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&variants); err != nil {
			writeError(w, http.StatusBadRequest, "invalid artifact_variants metadata")
			return
		}
		if decoder.Decode(new(any)) != io.EOF {
			writeError(w, http.StatusBadRequest, "trailing artifact metadata")
			return
		}
		if len(targetGroups) != 1 || targetGroups[0] != "alpha" {
			writeError(w, http.StatusBadRequest, "dual artifact publication currently requires alpha only")
			return
		}
		if err := artifactprotocol.ValidatePair(productName, version, variants); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		uploads := make([]releases.VariantUpload, 0, 2)
		for _, variant := range variants {
			f, h, err := r.FormFile(variant.Kind)
			if err != nil {
				writeError(w, http.StatusBadRequest, "both bootstrap and update files required")
				return
			}
			defer f.Close()
			if h.Filename != variant.Name || h.Size != variant.Size {
				writeError(w, http.StatusBadRequest, "variant filename/size mismatch")
				return
			}
			uploads = append(uploads, releases.VariantUpload{Artifact: variant, File: f})
		}
		release, err := s.releaseService().CreateDualRelease(r.Context(), releases.CreateReleaseRequest{ProductName: productName, Version: version, Channel: channel, ReleaseNotes: releaseNotes, TargetGroups: targetGroups}, uploads)
		if errors.Is(err, releases.ErrReleaseExists) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, release)
		return
	}
	// Get uploaded file
	file, header, err := r.FormFile("artifact")
	if err != nil {
		writeError(w, http.StatusBadRequest, "artifact file is required")
		return
	}
	defer file.Close()

	svc := s.releaseService()
	release, err := svc.CreateRelease(r.Context(), releases.CreateReleaseRequest{
		ProductName:  productName,
		Version:      version,
		Channel:      channel,
		ReleaseNotes: releaseNotes,
		TargetGroups: targetGroups,
		Filename:     header.Filename,
		FileSize:     header.Size,
		File:         file,
		ArtifactKind: artifactKind,

		IssuerSignature: r.FormValue("issuer_signature"),
		IssuerKeyID:     r.FormValue("issuer_key_id"),
	})
	if errors.Is(err, releases.ErrReleaseExists) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, releases.ErrStampedVersionMismatch) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusCreated, release)
}

func (s *Server) handleListProductReleases(w http.ResponseWriter, r *http.Request) {
	product := chi.URLParam(r, "product")

	svc := s.releaseService()
	releaseList, err := svc.ListProductReleases(r.Context(), product)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, releaseList)
}

func (s *Server) handleGetLatestRelease(w http.ResponseWriter, r *http.Request) {
	product := chi.URLParam(r, "product")
	channel := r.URL.Query().Get("channel")
	if channel == "" {
		channel = "stable"
	}
	currentVersion := r.URL.Query().Get("current_version")

	svc := s.releaseService()
	releaseInfo, err := svc.GetLatestRelease(r.Context(), product, channel, currentVersion)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if releaseInfo == nil {
		writeError(w, http.StatusNotFound, "no releases found for product")
		return
	}

	writeJSON(w, http.StatusOK, releaseInfo)
}

func (s *Server) handleGetRelease(w http.ResponseWriter, r *http.Request) {
	product := chi.URLParam(r, "product")
	version := chi.URLParam(r, "version")

	svc := s.releaseService()
	release, err := svc.GetRelease(r.Context(), product, version, r.URL.Query().Get("artifact_kind"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if release == nil {
		writeError(w, http.StatusNotFound, "release not found")
		return
	}

	// Serve a superset of the release object: the child-facing guide contract
	// guarantees flat "product" and "size" keys at every hop of the cascade
	// (relays add the same aliases), while the original field names remain for
	// consumers that parse the Release struct.
	body := map[string]interface{}{}
	if raw, err := json.Marshal(release); err == nil {
		_ = json.Unmarshal(raw, &body)
	}
	body["product"] = release.ProductName
	body["size"] = release.ArtifactSize
	if len(release.Manifest.ArtifactVariants) > 0 {
		body["artifacts"] = release.Manifest.ArtifactVariants
	}

	writeJSON(w, http.StatusOK, body)
}

func (s *Server) handleDownloadRelease(w http.ResponseWriter, r *http.Request) {
	// Artifact download has no instance identity, so it is gated by the global
	// allowlist entries only.
	if !s.enforceIPAllowed(w, r, "") {
		return
	}

	// Artifacts are not world-downloadable: a valid license is required (1.8.0).
	if s.requireLicense(w, r) == nil {
		return
	}

	product := chi.URLParam(r, "product")
	version := chi.URLParam(r, "version")

	svc := s.releaseService()
	release, err := svc.GetRelease(r.Context(), product, version, r.URL.Query().Get("artifact_kind"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if release == nil {
		writeError(w, http.StatusNotFound, "release not found")
		return
	}

	if kind := r.URL.Query().Get("artifact_kind"); kind != "" {
		found := false
		for _, a := range release.Manifest.ArtifactVariants {
			if a.Kind == kind {
				release.ArtifactPath = a.Name
				release.ArtifactSize = a.Size
				release.Checksum = a.Checksum
				release.Signature = a.Signature
				found = true
				break
			}
		}
		if !found {
			writeError(w, http.StatusNotFound, "artifact variant not found")
			return
		}
	}
	// Get the artifact file
	reader, err := s.storage.Get(product, version, filepath.Base(release.ArtifactPath))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get artifact")
		return
	}
	defer reader.Close()

	// Set headers for download
	filename := filepath.Base(release.ArtifactPath)
	w.Header().Set("Content-Disposition", "attachment; filename="+filename)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(release.ArtifactSize, 10))
	w.Header().Set("X-Checksum-SHA256", release.Checksum)
	if release.Signature != "" {
		w.Header().Set("X-Signature-Ed25519", release.Signature)
	}
	if r.URL.Query().Get("artifact_kind") == "" && release.SealStatus == releases.SealSealed {
		w.Header().Set("X-Issuer-Signature", release.IssuerSignature)
		w.Header().Set("X-Issuer-Key-Id", release.IssuerKeyID)
	}

	serveArtifact(w, reader)
}

// handleUploadBinary handles uploading a specific binary file
// PUT /api/v1/releases/{product}/{version}/{filename}
// This allows uploading multiple architecture-specific binaries for a single
// release. An existing file is never replaced (409).
func (s *Server) handleUploadBinary(w http.ResponseWriter, r *http.Request) {
	product := chi.URLParam(r, "product")
	version := chi.URLParam(r, "version")
	filename := chi.URLParam(r, "filename")

	// Read the binary from request body
	defer r.Body.Close()
	transfer, limit, ok := s.receiveArtifact(w, r, false)
	if !ok {
		return
	}

	path, err := s.storage.SaveNew(product, version, filename, r.Body)
	if errors.Is(err, storage.ErrExists) {
		writeError(w, http.StatusConflict, "binary already exists; published artifacts are immutable")
		return
	}
	if err != nil {
		if !writeUploadTooLarge(w, err, limit) {
			writeError(w, http.StatusInternalServerError, "failed to save binary: "+err.Error())
		}
		return
	}
	transfer.respondWithin(s.config.Server.UploadTimeout)

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":       "uploaded",
		"product":      product,
		"version":      version,
		"filename":     filename,
		"path":         path,
		"download_url": "/" + product + "/" + version + "/" + filename,
	})
}

// UpdateReleaseTargetGroupsRequest is the request to update release target groups
type UpdateReleaseTargetGroupsRequest struct {
	TargetGroups []string `json:"target_groups"` // alpha, beta, stable, production
}

// UpdateReleaseRequest is the request to update a release (notes and/or groups)
type UpdateReleaseRequest struct {
	ReleaseNotes *string  `json:"release_notes,omitempty"`
	TargetGroups []string `json:"target_groups,omitempty"`
}

// handleUpdateRelease updates release notes and/or target groups
// PUT /api/v1/releases/{product}/{version}
func (s *Server) handleUpdateRelease(w http.ResponseWriter, r *http.Request) {
	product := chi.URLParam(r, "product")
	version := chi.URLParam(r, "version")

	var req UpdateReleaseRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Validate groups if provided
	if len(req.TargetGroups) > 0 {
		if err := validateCumulativeGroups(req.TargetGroups); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	svc := s.releaseService()

	// Get the release first
	release, err := svc.GetRelease(r.Context(), product, version, r.URL.Query().Get("artifact_kind"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if release == nil {
		writeError(w, http.StatusNotFound, "release not found")
		return
	}

	// A group change here is gated exactly as the dedicated target-groups
	// endpoint is, so widening past alpha can never slip through the notes PUT.
	if len(req.TargetGroups) > 0 {
		if code, msg := s.checkPromotionGate(r.Context(), product, version, release.TargetGroups, req.TargetGroups, strings.TrimSpace(r.URL.Query().Get("override"))); code != 0 {
			writeError(w, code, msg)
			return
		}
	}

	// Update the release
	if err := svc.UpdateRelease(r.Context(), release.ID, req.ReleaseNotes, req.TargetGroups); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Return updated info
	response := map[string]interface{}{
		"status":  "updated",
		"product": product,
		"version": version,
	}
	if req.ReleaseNotes != nil {
		response["release_notes"] = *req.ReleaseNotes
	}
	if len(req.TargetGroups) > 0 {
		response["target_groups"] = req.TargetGroups
	}

	writeJSON(w, http.StatusOK, response)
}

// handleUpdateReleaseTargetGroups updates which groups can receive a release
// PUT /api/v1/releases/{product}/{version}/target-groups
func (s *Server) handleUpdateReleaseTargetGroups(w http.ResponseWriter, r *http.Request) {
	product := chi.URLParam(r, "product")
	version := chi.URLParam(r, "version")

	var req UpdateReleaseTargetGroupsRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Validate groups: an explicit empty list withdraws the release from every
	// ring (the documented way to pull a bad release while keeping its record);
	// anything else must be known rings, cumulative from alpha. A body without
	// target_groups is refused so a malformed request cannot withdraw by accident.
	if req.TargetGroups == nil {
		writeError(w, http.StatusBadRequest, "target_groups is required (an empty list withdraws the release)")
		return
	}
	if len(req.TargetGroups) > 0 {
		if err := validateCumulativeGroups(req.TargetGroups); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	svc := s.releaseService()

	// Get the release first
	release, err := svc.GetRelease(r.Context(), product, version, r.URL.Query().Get("artifact_kind"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if release == nil {
		writeError(w, http.StatusNotFound, "release not found")
		return
	}

	// Invariant 7 promotion gate: refuse to widen a release past alpha when any
	// alpha-ring node reported that applying it exceeded the restart-window
	// budget. An operator may override with ?override=<reason>, which is audited.
	if code, msg := s.checkPromotionGate(r.Context(), product, version, release.TargetGroups, req.TargetGroups, strings.TrimSpace(r.URL.Query().Get("override"))); code != 0 {
		writeError(w, code, msg)
		return
	}

	// Update target groups
	if err := svc.UpdateReleaseTargetGroups(r.Context(), release.ID, req.TargetGroups); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":        "updated",
		"product":       product,
		"version":       version,
		"target_groups": req.TargetGroups,
	})
}

// ringOrder is the cumulative promotion order. A release's target groups must
// be a prefix of this list.
var ringOrder = []string{"alpha", "beta", "stable", "production"}

// validateCumulativeGroups rejects an empty list, an unknown ring, a duplicate,
// or a set that skips a ring (for example {production} or {alpha,stable}).
// Rings are cumulative: a higher ring must never be offered a release that a
// lower ring was never offered, or a node demoted to the lower ring is stranded
// above its own ring's head. This is the gap that once left stable with no
// mySOC release.
func validateCumulativeGroups(groups []string) error {
	if len(groups) == 0 {
		return fmt.Errorf("at least one target group is required")
	}
	have := map[string]bool{}
	for _, g := range groups {
		valid := false
		for _, r := range ringOrder {
			if g == r {
				valid = true
				break
			}
		}
		if !valid {
			return fmt.Errorf("invalid target group: %q (must be alpha, beta, stable, or production)", g)
		}
		if have[g] {
			return fmt.Errorf("duplicate target group: %q", g)
		}
		have[g] = true
	}
	seenGap := false
	for _, r := range ringOrder {
		if have[r] {
			if seenGap {
				return fmt.Errorf("target groups must be cumulative from alpha (got %v); rings cannot be skipped", groups)
			}
		} else {
			seenGap = true
		}
	}
	return nil
}

// checkPromotionGate enforces the invariant 7 availability gate when a target-
// group change widens a release past alpha. It returns an HTTP status and
// message to write, or (0, "") when the change is allowed. A non-empty override
// (from ?override=) bypasses the refusal but is audited. Shared by both edit
// handlers so the gate cannot be skipped through the notes+groups PUT.
func (s *Server) checkPromotionGate(ctx context.Context, product, version string, current, requested []string, override string) (int, string) {
	if !wideningBeyondAlpha(current, requested) {
		return 0, ""
	}
	violations, err := licensing.NewInstanceRepository(s.db).CountAvailabilityViolations(ctx, product, version)
	if err != nil {
		return http.StatusInternalServerError, "failed to check availability violations: " + err.Error()
	}
	if violations > 0 {
		if override == "" {
			return http.StatusConflict, fmt.Sprintf(
				"refusing to widen %s %s beyond alpha: %d alpha-ring node(s) reported an availability_violation (restart window exceeded max_unavailable_seconds). Fix the release or retry with ?override=<reason> to proceed with an audited override.",
				product, version, violations)
		}
		fmt.Printf("[promotion-override] product=%s version=%s violations=%d groups=%v reason=%q\n",
			product, version, violations, requested, override)
	}
	return 0, ""
}

// wideningBeyondAlpha reports whether the requested target groups add any ring
// beyond alpha that the release does not already have. Narrowing, re-asserting
// the same groups, or staying alpha-only is never gated.
func wideningBeyondAlpha(current, requested []string) bool {
	beyondAlpha := map[string]bool{"beta": true, "stable": true, "production": true}
	have := map[string]bool{}
	for _, g := range current {
		have[g] = true
	}
	for _, g := range requested {
		if beyondAlpha[g] && !have[g] {
			return true
		}
	}
	return false
}

// handleDeleteRelease deletes a release
// DELETE /api/v1/releases/{product}/{version}
func (s *Server) handleDeleteRelease(w http.ResponseWriter, r *http.Request) {
	product := chi.URLParam(r, "product")
	version := chi.URLParam(r, "version")

	svc := s.releaseService()

	// Get the release first to find its ID
	release, err := svc.GetRelease(r.Context(), product, version, r.URL.Query().Get("artifact_kind"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if release == nil {
		writeError(w, http.StatusNotFound, "release not found")
		return
	}

	// Delete the release
	if err := svc.DeleteRelease(r.Context(), release.ID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":  "deleted",
		"product": product,
		"version": version,
	})
}

// handleDirectDownload serves binaries directly at /{product}/{version}/{filename}
// This supports the Siemcore installer format:
// GET /siemcore/v1.5.0/siemcore-linux-amd64
// GET /siemcore/v1.5.0/siemcore-linux-arm64
func (s *Server) handleDirectDownload(w http.ResponseWriter, r *http.Request) {
	product := chi.URLParam(r, "product")
	version := chi.URLParam(r, "version")
	filename := chi.URLParam(r, "filename")

	// Skip if this looks like an API route
	if product == "api" || product == "health" {
		http.NotFound(w, r)
		return
	}

	// Direct download has no instance identity, so it is gated by the global
	// allowlist entries only.
	if !s.enforceIPAllowed(w, r, "") {
		return
	}

	// Artifacts are not world-downloadable: a valid license is required (1.8.0).
	if s.requireLicense(w, r) == nil {
		return
	}

	// Check if file exists in storage
	if !s.storage.Exists(product, version, filename) {
		writeError(w, http.StatusNotFound, "artifact not found")
		return
	}

	// Get the artifact file
	reader, err := s.storage.Get(product, version, filename)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get artifact")
		return
	}
	defer reader.Close()

	// Try to get release info for checksum
	svc := s.releaseService()
	release, _ := svc.GetRelease(r.Context(), product, version, r.URL.Query().Get("artifact_kind"))

	// Set headers for download
	w.Header().Set("Content-Disposition", "attachment; filename="+filename)
	w.Header().Set("Content-Type", "application/octet-stream")

	// Add checksum if available from release record
	if release != nil && release.Checksum != "" {
		w.Header().Set("X-Checksum-SHA256", release.Checksum)
	}

	serveArtifact(w, reader)
}

// Heartbeat handler

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	var heartbeat types.Heartbeat
	if err := decodeJSON(r, &heartbeat); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if heartbeat.InstanceID == "" {
		writeError(w, http.StatusBadRequest, "instance_id is required")
		return
	}

	// Enforce the allowlist-only IP control before touching any state.
	if !s.enforceIPAllowed(w, r, heartbeat.InstanceID) {
		return
	}

	// A valid license is mandatory on the agent plane (1.8.0).
	license := s.requireLicense(w, r)
	if license == nil {
		return
	}
	licenseID := license.ID

	// Normalize and validate the self-reported product hierarchy.
	heartbeat.ProductTier = catalog.Normalize(heartbeat.ProductTier)
	heartbeat.ParentInstanceID = strings.TrimSpace(heartbeat.ParentInstanceID)
	heartbeat.CustomerID = strings.TrimSpace(heartbeat.CustomerID)
	heartbeat.CustomerName = strings.TrimSpace(heartbeat.CustomerName)
	if heartbeat.ProductTier == "" && license.Product != "" {
		heartbeat.ProductTier = license.Product
	}
	if !licenseAuthorizesTier(license, heartbeat.ProductTier) {
		writeError(w, http.StatusForbidden, fmt.Sprintf("license does not authorize product tier %q", heartbeat.ProductTier))
		return
	}
	if msg, ok := s.validateHierarchy(r.Context(), heartbeat.ProductTier, heartbeat.ParentInstanceID); !ok {
		writeError(w, http.StatusBadRequest, msg)
		return
	}

	// Upsert instance (create if not exists, update if exists)
	instanceRepo := licensing.NewInstanceRepository(s.db)
	clientIP := getClientIP(r)
	if err := instanceRepo.UpsertFromHeartbeat(r.Context(), heartbeat.InstanceID, &heartbeat, licenseID, clientIP); err != nil {
		// Log error but continue - don't fail the heartbeat
		// fmt.Printf("Warning: failed to upsert instance: %v\n", err)
	}

	// Ingest the cascaded fleet rollup (relays report their whole subtree).
	reportedNodes := 0
	if len(heartbeat.Children) > 0 {
		n, truncated, err := instanceRepo.UpsertReportedChildren(r.Context(), heartbeat.InstanceID, licenseID, heartbeat.Children)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid fleet rollup: %v", err))
			return
		}
		reportedNodes = n
		if truncated {
			// A truncated rollup is ingested (partial fleet view beats a
			// rejected one); surface it so an oversized subtree is visible.
			log.Printf("rollup from %s truncated at %d nodes", heartbeat.InstanceID, reportedNodes)
		}
	}

	// Ingest the change-only delta stream (Fleet Scalability 1.12). A relay
	// sends deltas OR the full rollup above, never both, so this is additive
	// and cannot double-count. The ack cursor tells the relay it may prune the
	// acknowledged entries from its forwarding queue.
	var ackCursor uint64
	if heartbeat.Delta != nil {
		n, err := instanceRepo.IngestDelta(r.Context(), heartbeat.InstanceID, licenseID, heartbeat.Delta)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid fleet delta: %v", err))
			return
		}
		reportedNodes += n
		ackCursor = heartbeat.Delta.Cursor
	}

	// Check for available updates
	var updates []types.ReleaseInfo
	releaseSvc := s.releaseService()

	for _, product := range heartbeat.Products {
		info, err := releaseSvc.GetLatestRelease(r.Context(), product.Name, product.Channel, product.Version)
		if err == nil && info != nil && info.UpdateAvailable {
			updates = append(updates, *info)
		}
	}

	resp := map[string]interface{}{
		"status":         "ok",
		"updates":        updates,
		"reported_nodes": reportedNodes,
	}
	if ackCursor > 0 {
		resp["ack_cursor"] = ackCursor
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleDecommission lets a directly-connected node announce its own clean
// removal (contract 1.11.0 Item B). Authenticated exactly like a heartbeat
// (license required); idempotent by design — repeat calls and unknown
// instance ids all ack, because an uninstall's goodbye must never fail.
// Cascaded children use the same endpoint on their relay instead; their mark
// arrives here through the rollup.
func (s *Server) handleDecommission(w http.ResponseWriter, r *http.Request) {
	var req struct {
		InstanceID string `json:"instance_id"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.InstanceID = strings.TrimSpace(req.InstanceID)
	if req.InstanceID == "" {
		writeError(w, http.StatusBadRequest, "instance_id is required")
		return
	}
	if !s.enforceIPAllowed(w, r, req.InstanceID) {
		return
	}
	if s.requireLicense(w, r) == nil {
		return
	}

	instanceRepo := licensing.NewInstanceRepository(s.db)
	if err := instanceRepo.MarkDecommissioned(r.Context(), req.InstanceID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to record decommission")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "decommissioned"})
}

// Update check handler (siemcore-updater format)
// Accepts the format sent by siemcore-updater and creates/updates instances

type UpdateCheckRequest struct {
	InstanceID           string             `json:"instance_id"`
	CurrentVersion       string             `json:"current_version"`
	UpdaterVersion       string             `json:"updater_version"`
	OS                   string             `json:"os"`
	Arch                 string             `json:"arch"`
	Hostname             string             `json:"hostname"`
	Channel              string             `json:"channel"`
	ProductTier          string             `json:"product_tier,omitempty"`           // canonical tier (defaults to {product} when it is a tier)
	ParentInstanceID     string             `json:"parent_instance_id,omitempty"`     // parent node's instance_id
	RequestedUpdateGroup string             `json:"requested_update_group,omitempty"` // enrolment ring hint, honored on first create only
	Lifecycle            string             `json:"lifecycle,omitempty"`
	InstalledVersion     string             `json:"installed_version,omitempty"`
	CachedDependencies   []types.Dependency `json:"cached_dependencies,omitempty"`
	ProtocolVersion      string             `json:"protocol_version,omitempty"`
	Capabilities         []string           `json:"capabilities,omitempty"`
}

func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	product := chi.URLParam(r, "product")
	if product == "" {
		writeError(w, http.StatusBadRequest, "product is required")
		return
	}

	var req UpdateCheckRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.InstanceID == "" {
		writeError(w, http.StatusBadRequest, "instance_id is required")
		return
	}

	// Enforce the allowlist-only IP control before touching any state.
	if !s.enforceIPAllowed(w, r, req.InstanceID) {
		return
	}

	// Resolve the product tier: prefer the explicit field, else fall back to the
	// {product} path segment when it names a canonical tier.
	productTier := catalog.Normalize(req.ProductTier)
	if productTier == "" && catalog.IsValidTier(catalog.Normalize(product)) {
		productTier = catalog.Normalize(product)
	}
	parentInstanceID := strings.TrimSpace(req.ParentInstanceID)
	if msg, ok := s.validateHierarchy(r.Context(), productTier, parentInstanceID); !ok {
		writeError(w, http.StatusBadRequest, msg)
		return
	}

	// A valid license is mandatory on the agent plane (1.8.0).
	license := s.requireLicense(w, r)
	if license == nil {
		return
	}
	licenseID := license.ID
	if !licenseAuthorizesTier(license, productTier) {
		writeError(w, http.StatusForbidden, fmt.Sprintf("license does not authorize product tier %q", productTier))
		return
	}

	// Convert to heartbeat format for upsert
	heartbeat := &types.Heartbeat{
		InstanceID:           req.InstanceID,
		InstanceType:         product,
		ProductTier:          productTier,
		ParentInstanceID:     parentInstanceID,
		RequestedUpdateGroup: req.RequestedUpdateGroup,
		Hostname:             req.Hostname,
		UpdaterVersion:       req.UpdaterVersion,
		Products: []types.ProductStatus{
			{
				Name:    product,
				Version: req.CurrentVersion,
				Channel: req.Channel,
			},
		},
	}

	// Record the check-in without impersonating a direct heartbeat: relays
	// forward child checks upstream, so this must not clobber rollup state.
	// At fleet scale the write is throttled to one per instance per interval
	// (unless the reported version changed) — checks in between touch nothing.
	instanceRepo := licensing.NewInstanceRepository(s.db)
	clientIP := getClientIP(r)
	if s.checkThrottle.shouldWrite(req.InstanceID, req.CurrentVersion) {
		if err := instanceRepo.TouchFromCheck(r.Context(), req.InstanceID, heartbeat, licenseID, clientIP); err != nil {
			// Log but don't fail
		}
	}

	// The auto-update toggle gates PRODUCT updates only. The updater's own
	// binary ("updater-<os>-<arch>" products) is fleet infrastructure and must
	// stay current even on nodes whose product installs are an explicit
	// opt-in, so self-update checks bypass the gate.
	selfUpdateProduct := strings.HasPrefix(product, "updater-")
	instance, _ := instanceRepo.GetByInstanceID(r.Context(), req.InstanceID)
	if instance != nil && !instance.AutoUpdateEnabled && !selfUpdateProduct {
		// Auto-update disabled - don't notify of updates
		response := map[string]interface{}{
			"update_available": false,
			"current_version":  req.CurrentVersion,
			"auto_update":      false,
		}
		writeJSON(w, http.StatusOK, response)
		return
	}

	// Check for available updates
	channel := req.Channel
	if channel == "" {
		channel = "stable"
	}

	// Determine update group (default to stable if not set)
	updateGroup := "stable"
	if instance != nil && instance.UpdateGroup != "" {
		updateGroup = instance.UpdateGroup
	}

	// Memoize the release lookup per (product, channel, group) so a burst of
	// identical checks costs one DB query, not one each. The version compare
	// stays per-request.
	releaseSvc := s.releaseService()
	cacheKey := product + "|" + channel + "|" + updateGroup
	release, err := s.releaseCache.getOrLoad(cacheKey, func() (*types.Release, error) {
		return releaseSvc.HighestReleaseForGroup(r.Context(), product, channel, updateGroup)
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to check for updates")
		return
	}
	info := releaseSvc.ReleaseInfoFor(release, req.CurrentVersion)
	dualSelected := false
	if s.config.Server.DualArtifactAlpha && updateGroup == "alpha" && artifactprotocol.Advertised(req.ProtocolVersion, req.Capabilities) {
		dualSelected = releaseSvc.DualOffer(release, info, req.OS+"/"+req.Arch, artifactprotocol.Evidence{Lifecycle: req.Lifecycle, InstalledVersion: req.InstalledVersion, Dependencies: req.CachedDependencies})
	}

	if s.config.Server.DualArtifactAlpha && updateGroup == "alpha" && artifactprotocol.Advertised(req.ProtocolVersion, req.Capabilities) && slices.Contains(req.Capabilities, artifactprotocol.IndependentCapability) {
		candidate, independent, e := releaseSvc.IndependentOffer(r.Context(), product, channel, updateGroup, req.CurrentVersion, req.OS+"/"+req.Arch, artifactprotocol.Evidence{Lifecycle: req.Lifecycle, InstalledVersion: req.InstalledVersion, Dependencies: req.CachedDependencies})
		if e != nil {
			if e == releases.ErrPrerequisites {
				writeError(w, http.StatusPreconditionFailed, e.Error())
			} else {
				writeError(w, 500, "failed to select artifact")
			}
			return
		}
		if independent != nil {
			release = candidate
			info = independent
			dualSelected = true
		}
	}

	if info != nil && info.UpdateAvailable {
		// Build absolute download URL
		scheme := r.Header.Get("X-Forwarded-Proto")
		if scheme == "" {
			if r.TLS != nil {
				scheme = "https"
			} else {
				scheme = "http"
			}
		}
		host := r.Host
		absoluteURL := fmt.Sprintf("%s://%s%s", scheme, host, info.DownloadURL)

		response := map[string]interface{}{
			"update_available": true,
			"latest_version":   info.LatestVersion,
			"download_url":     absoluteURL,
			"update_url":       absoluteURL, // Alias for compatibility with siemcore-updater
			"sha256":           info.Checksum,
			"signature":        info.Signature,
			"release_notes":    info.ReleaseNotes,
			"channel":          info.Channel,
			"update_group":     updateGroup,
		}
		if !dualSelected && release != nil && release.SealStatus == releases.SealSealed {
			response["seal_status"] = release.SealStatus
			response["issuer"] = release.Issuer
			response["issuer_key_id"] = release.IssuerKeyID
			response["issuer_signature"] = release.IssuerSignature
		}
		if dualSelected {
			response["protocol_version"] = artifactprotocol.Version
			response["artifacts"] = info.Artifacts
			response["selected_artifact_kind"] = info.SelectedArtifactKind
			response["dependency_validation"] = info.DependencyValidation
			response["required_dependencies"] = info.RequiredDependencies
		}
		writeJSON(w, http.StatusOK, response)
	} else {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"update_available": false,
			"current_version":  req.CurrentVersion,
			"update_group":     updateGroup,
		})
	}
}

// Update report handler - reports update success/failure
type UpdateReportRequest struct {
	SelectedArtifactKind string `json:"selected_artifact_kind,omitempty"`
	DependencyValidation string `json:"dependency_validation,omitempty"`
	ArtifactDigest       string `json:"artifact_digest,omitempty"`
	InstanceID           string `json:"instance_id"`
	FromVersion          string `json:"from_version"`
	ToVersion            string `json:"to_version"`
	Success              bool   `json:"success"`
	Error                string `json:"error,omitempty"`
	// Restart-window telemetry (invariant 7); advisory and additive. Older
	// updaters omit them (zero/false).
	UnavailableSeconds    int  `json:"unavailable_seconds,omitempty"`
	AvailabilityViolation bool `json:"availability_violation,omitempty"`
}

func (s *Server) handleUpdateReport(w http.ResponseWriter, r *http.Request) {
	product := chi.URLParam(r, "product")
	if product == "" {
		writeError(w, http.StatusBadRequest, "product is required")
		return
	}

	var req UpdateReportRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Enforce the allowlist-only IP control (report carries the instance_id).
	if !s.enforceIPAllowed(w, r, req.InstanceID) {
		return
	}

	// A valid license is mandatory on the agent plane (1.8.0).
	license := s.requireLicense(w, r)
	if license == nil {
		return
	}

	if req.SelectedArtifactKind != "" {
		digest, digestErr := hex.DecodeString(req.ArtifactDigest)
		if req.InstanceID == "" || (req.SelectedArtifactKind != "bootstrap" && req.SelectedArtifactKind != "update") || (req.DependencyValidation != "complete" && req.DependencyValidation != "missing" && req.DependencyValidation != "mismatch") || digestErr != nil || len(digest) != 32 {
			writeError(w, http.StatusBadRequest, "invalid artifact delivery report")
			return
		}
		recorded, err := licensing.NewInstanceRepository(s.db).RecordArtifactReport(r.Context(), req.InstanceID, license.ID, types.UpdateAttempt{FromVersion: req.FromVersion, TargetVersion: req.ToVersion, Success: req.Success, Error: req.Error, Timestamp: time.Now().UTC(), SelectedArtifactKind: req.SelectedArtifactKind, DependencyValidation: req.DependencyValidation, ArtifactDigest: req.ArtifactDigest, UnavailableSeconds: req.UnavailableSeconds, AvailabilityViolation: req.AvailabilityViolation})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to persist artifact report")
			return
		}
		if !recorded {
			writeError(w, http.StatusNotFound, "instance not found for this license")
			return
		}
	}
	// Legacy report acknowledgements retain their existing behavior.
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":  "ok",
		"message": "update report received",
	})
}

// Instance handlers (admin)

func (s *Server) handleListInstances(w http.ResponseWriter, r *http.Request) {
	repo := licensing.NewInstanceRepository(s.db)
	instances, err := repo.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, instances)
}

// parseIntQueryParam parses an integer query parameter with bounds checking
func parseIntQueryParam(r *http.Request, name string, defaultVal, minVal, maxVal int) int {
	valStr := r.URL.Query().Get(name)
	if valStr == "" {
		return defaultVal
	}
	val, err := strconv.Atoi(valStr)
	if err != nil {
		return defaultVal
	}
	if val < minVal {
		return minVal
	}
	if maxVal > 0 && val > maxVal {
		return maxVal
	}
	return val
}

// instanceFilterFromQuery reads the shared filter/search/sort query params.
func instanceFilterFromQuery(r *http.Request) licensing.InstanceListFilter {
	q := r.URL.Query()
	return licensing.InstanceListFilter{
		Status:   q.Get("status"),
		Tier:     q.Get("tier"),
		Customer: q.Get("customer"),
		Operator: q.Get("operator"),
		Parent:   q.Get("parent"),
		Search:   q.Get("search"),
		Failed:   q.Get("failed") == "true",
		Sort:     q.Get("sort"),
		SortDir:  q.Get("dir"),
	}
}

func (s *Server) handleListInstancesPaged(w http.ResponseWriter, r *http.Request) {
	limit := parseIntQueryParam(r, "limit", 50, 1, 200)
	offset := parseIntQueryParam(r, "offset", 0, 0, -1)

	repo := licensing.NewInstanceRepository(s.db)
	result, err := repo.ListPagedFiltered(r.Context(), instanceFilterFromQuery(r), limit, offset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, result)
}

// handleFleetStats returns SQL-aggregated fleet counts (same filters as the
// paged list). No per-node rows leave the database.
func (s *Server) handleFleetStats(w http.ResponseWriter, r *http.Request) {
	repo := licensing.NewInstanceRepository(s.db)
	stats, err := repo.FleetStatsSummary(r.Context(), instanceFilterFromQuery(r))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

// handleCustomerDirectory returns the SQL-aggregated, paged, exceptions-first
// customer directory that replaces the full fleet tree at scale.
func (s *Server) handleCustomerDirectory(w http.ResponseWriter, r *http.Request) {
	limit := parseIntQueryParam(r, "limit", 50, 1, 200)
	offset := parseIntQueryParam(r, "offset", 0, 0, -1)
	search := r.URL.Query().Get("search")
	sort := r.URL.Query().Get("sort")

	repo := licensing.NewInstanceRepository(s.db)
	items, total, err := repo.CustomerDirectory(r.Context(), search, sort, limit, offset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"items":  items,
		"limit":  limit,
		"offset": offset,
		"total":  total,
	})
}

// handleInstanceTreeChildren returns one lazily-loaded level of the fleet
// cascade: the direct children of the ?parent node (or the cascade roots when
// parent is empty), each with a SQL-computed rollup of its whole subtree. The
// tree view drills in one node at a time so the payload stays O(page).
func (s *Server) handleInstanceTreeChildren(w http.ResponseWriter, r *http.Request) {
	limit := parseIntQueryParam(r, "limit", 100, 1, 500)
	offset := parseIntQueryParam(r, "offset", 0, 0, -1)
	// Retired tombstones are hidden from the operational tree unless asked for.
	includeDecommissioned := r.URL.Query().Get("include_decommissioned") == "true"

	repo := licensing.NewInstanceRepository(s.db)
	items, total, err := repo.TreeChildren(r.Context(), instanceFilterFromQuery(r), includeDecommissioned, limit, offset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"items":  items,
		"limit":  limit,
		"offset": offset,
		"total":  total,
	})
}

// handleSecurityStats returns the SQL-aggregated fleet security posture.
func (s *Server) handleSecurityStats(w http.ResponseWriter, r *http.Request) {
	repo := licensing.NewInstanceRepository(s.db)
	stats, err := repo.SecurityStatsSummary(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

// handleSecurityPaged returns reporting nodes' security posture, paged and
// worst-score-first.
func (s *Server) handleSecurityPaged(w http.ResponseWriter, r *http.Request) {
	limit := parseIntQueryParam(r, "limit", 50, 1, 200)
	offset := parseIntQueryParam(r, "offset", 0, 0, -1)

	repo := licensing.NewInstanceRepository(s.db)
	rows, total, err := repo.ListSecurityPaged(r.Context(), limit, offset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"items":  rows,
		"limit":  limit,
		"offset": offset,
		"total":  total,
	})
}

// handleInstanceParents resolves a node's ancestor chain server-side.
func (s *Server) handleInstanceParents(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	repo := licensing.NewInstanceRepository(s.db)

	// The path uses the UUID id like the other detail routes; resolve it to
	// the instance_id the chain walk keys on.
	node, err := repo.GetByID(r.Context(), id)
	if errors.Is(err, licensing.ErrInstanceNotFound) {
		writeError(w, http.StatusNotFound, "instance not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	chain, err := repo.ParentChain(r.Context(), node.InstanceID)
	if err != nil && !errors.Is(err, licensing.ErrInstanceNotFound) {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"parents": chain})
}

func (s *Server) handleGetInstance(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	repo := licensing.NewInstanceRepository(s.db)
	instance, err := repo.GetByID(r.Context(), id)
	if errors.Is(err, licensing.ErrInstanceNotFound) {
		writeError(w, http.StatusNotFound, "instance not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, instance)
}

func (s *Server) handleDeleteInstance(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	repo := licensing.NewInstanceRepository(s.db)
	writeInstanceDeleteResult(w, repo.Delete(r.Context(), id))
}

func writeInstanceDeleteResult(w http.ResponseWriter, err error) {
	if err != nil && !errors.Is(err, licensing.ErrInstanceNotFound) {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// DELETE is idempotent: a stale page or retry has already reached its goal.
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// UpdateInstanceRequest is the request to update instance settings
type UpdateInstanceRequest struct {
	DisplayName *string `json:"display_name,omitempty"`
	AutoUpdate  *bool   `json:"auto_update_enabled,omitempty"`
	UpdateGroup *string `json:"update_group,omitempty"`
}

func (s *Server) handleUpdateInstance(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	var req UpdateInstanceRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	repo := licensing.NewInstanceRepository(s.db)

	// UpdateInstance now uses pk `id` directly, validates, and returns updated instance
	instance, err := repo.UpdateInstance(r.Context(), id, req.DisplayName, req.AutoUpdate, req.UpdateGroup)
	if errors.Is(err, licensing.ErrInstanceNotFound) {
		writeError(w, http.StatusNotFound, "instance not found")
		return
	}
	if errors.Is(err, licensing.ErrNoFieldsToUpdate) {
		writeError(w, http.StatusBadRequest, "no fields to update")
		return
	}
	if err != nil {
		// Validation errors from repo (e.g., invalid update_group) return here
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, instance)
}

// SetAutoUpdateRequest is the request to enable/disable auto-update
type SetAutoUpdateRequest struct {
	Enabled bool `json:"enabled"`
}

func (s *Server) handleSetAutoUpdate(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	var req SetAutoUpdateRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	repo := licensing.NewInstanceRepository(s.db)

	// SetAutoUpdate is now a thin wrapper around UpdateInstance
	if err := repo.SetAutoUpdate(r.Context(), id, req.Enabled); err != nil {
		if errors.Is(err, licensing.ErrInstanceNotFound) {
			writeError(w, http.StatusNotFound, "instance not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":              "updated",
		"auto_update_enabled": req.Enabled,
	})
}

// SetUpdateGroupRequest is the request to set an instance's update group
type SetUpdateGroupRequest struct {
	Group string `json:"group"` // alpha, beta, stable, production
}

func (s *Server) handleSetUpdateGroup(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	var req SetUpdateGroupRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	repo := licensing.NewInstanceRepository(s.db)

	// Tier-bound self-service: a managed key with a ProductTier binding (e.g.
	// SiemCore's update-group key) may only move instances of its own tier.
	// The static master key and admin JWTs carry no binding and are unrestricted.
	if key := apiKeyFromContext(r.Context()); key != nil && key.ProductTier != "" {
		inst, err := repo.GetByID(r.Context(), id)
		if err != nil {
			if errors.Is(err, licensing.ErrInstanceNotFound) {
				writeError(w, http.StatusNotFound, "instance not found")
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if inst == nil {
			writeError(w, http.StatusNotFound, "instance not found")
			return
		}
		if !strings.EqualFold(strings.TrimSpace(inst.ProductTier), key.ProductTier) {
			writeError(w, http.StatusForbidden, "api key is not authorized for this instance's product tier")
			return
		}
	}

	// SetUpdateGroup is now a thin wrapper around UpdateInstance (validation in repo)
	if err := repo.SetUpdateGroup(r.Context(), id, req.Group); err != nil {
		if errors.Is(err, licensing.ErrInstanceNotFound) {
			writeError(w, http.StatusNotFound, "instance not found")
			return
		}
		// Validation errors (invalid group) come back as regular errors
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":       "updated",
		"update_group": req.Group,
	})
}

// Admin license handlers

func (s *Server) handleListLicenses(w http.ResponseWriter, r *http.Request) {
	svc := licensing.NewService(s.db)
	licenses, err := svc.ListLicenses(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, licenses)
}

func (s *Server) handleCreateLicense(w http.ResponseWriter, r *http.Request) {
	var req licensing.CreateLicenseRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.CustomerID == "" || req.CustomerName == "" || req.Type == "" {
		writeError(w, http.StatusBadRequest, "customer_id, customer_name, and type are required")
		return
	}

	// Ownership metadata: platform (mysoc-cloud) licenses belong to the SOC
	// operator itself; customer licenses point at their operator.
	req.OperatorID = strings.TrimSpace(req.OperatorID)
	req.ResellerID = strings.TrimSpace(req.ResellerID)
	req.ResellerName = strings.TrimSpace(req.ResellerName)
	if req.Type == "mysoc-cloud" && req.OperatorID == "" {
		req.OperatorID = req.CustomerID
	}

	// Set prefix based on type
	if req.Prefix == "" {
		if req.Type == "mysoc-cloud" {
			req.Prefix = "MYSOC"
		} else {
			req.Prefix = "SIEM"
		}
	}

	svc := licensing.NewService(s.db)
	license, err := svc.CreateLicense(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusCreated, license)
}

func (s *Server) handleGetLicense(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	svc := licensing.NewService(s.db)
	license, err := svc.GetLicense(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if license == nil {
		writeError(w, http.StatusNotFound, "license not found")
		return
	}

	writeJSON(w, http.StatusOK, license)
}

func (s *Server) handleUpdateLicense(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	svc := licensing.NewService(s.db)
	license, err := svc.GetLicense(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if license == nil {
		writeError(w, http.StatusNotFound, "license not found")
		return
	}

	// Decode updates
	var updates map[string]interface{}
	if err := decodeJSON(r, &updates); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Apply updates
	if name, ok := updates["customer_name"].(string); ok {
		license.CustomerName = name
	}
	if active, ok := updates["is_active"].(bool); ok {
		license.IsActive = active
	}
	if op, ok := updates["operator_id"].(string); ok {
		license.OperatorID = strings.TrimSpace(op)
	}
	if rid, ok := updates["reseller_id"].(string); ok {
		license.ResellerID = strings.TrimSpace(rid)
	}
	if rname, ok := updates["reseller_name"].(string); ok {
		license.ResellerName = strings.TrimSpace(rname)
	}

	if err := svc.UpdateLicense(r.Context(), license); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, license)
}

func (s *Server) handleDeleteLicense(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	svc := licensing.NewService(s.db)
	if err := svc.DeleteLicense(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// Helper functions

func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func decodeJSON(r *http.Request, v interface{}) error {
	return json.NewDecoder(r.Body).Decode(v)
}
