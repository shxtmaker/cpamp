package extrouting

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

type generationAnchor struct {
	InstallationID  string
	ConnectionID    string
	ConnectionEpoch uint64
	ServerID        string
	BootID          string
}

type previewRecord struct {
	ID              string
	ClientSession   string
	PolicyDigest    string
	InstallationID  string
	ConnectionID    string
	ConnectionEpoch uint64
	ServerID        string
	BootID          string
	HighRisk        bool
	ExpiresAt       time.Time
}

// Service proxies group-routing target queries and group-policy mutations
// through cpaext.GatewayExtensionAuthority while enforcing A->B->A generation
// anchoring, 60s Trial Hold safety, static validation, and preview_id binding.
type Service struct {
	authority     cpaext.GatewayExtensionAuthority
	db            *sql.DB
	schemaReadyFn func(ctx context.Context) (bool, error)
	trialHoldFn   func() bool
	nowFn         func() time.Time
	previewTTL    time.Duration
	maxPreviews   int

	mu       sync.Mutex
	anchors  map[string]generationAnchor
	previews map[string]previewRecord
}

// New creates a new extrouting.Service backed by authority and optional opts.
func New(authority cpaext.GatewayExtensionAuthority, opts Options) *Service {
	ttl := opts.PreviewTTL
	if ttl <= 0 {
		ttl = defaultPreviewTTL
	} else if ttl > maxPreviewTTL {
		ttl = maxPreviewTTL
	}
	maxPrev := opts.MaxPreviews
	if maxPrev <= 0 {
		maxPrev = defaultMaxPreview
	}
	nowFn := opts.Clock
	if nowFn == nil {
		nowFn = time.Now
	}
	trialHoldFn := opts.TrialHoldActive
	if trialHoldFn == nil {
		trialHoldFn = func() bool {
			return middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive()
		}
	}
	return &Service{
		authority:     authority,
		db:            opts.DB,
		schemaReadyFn: opts.SchemaReady,
		trialHoldFn:   trialHoldFn,
		nowFn:         nowFn,
		previewTTL:    ttl,
		maxPreviews:   maxPrev,
		anchors:       make(map[string]generationAnchor),
		previews:      make(map[string]previewRecord),
	}
}

// GetTargets proxies GET /v8/management/routing/targets with Trial Hold safety,
// unsupported v8 degradation (HTTP 200 status="unsupported", never /v0), and
// full A->B->A generation validation.
func (s *Service) GetTargets(ctx context.Context) (RoutingTargetsResponse, error) {
	ready, err := s.isSchemaReady(ctx)
	if err != nil {
		return RoutingTargetsResponse{}, newServiceError(err, http.StatusInternalServerError, "schema_probe_failed", "failed to probe extension schema readiness")
	}
	if !ready {
		return RoutingTargetsResponse{
			Status:  StatusTrialHoldUninitialized,
			Targets: []cpaext.RoutingTargetDTO{},
		}, nil
	}
	if s.authority == nil {
		return RoutingTargetsResponse{}, newServiceError(ErrUpstreamUnavailable, http.StatusBadGateway, "authority_unavailable", "gateway extension authority is not configured")
	}

	beforeSnap, err := s.snapshotAndVerify(ctx)
	if err != nil {
		return RoutingTargetsResponse{}, err
	}
	if !supportsGroupRouting(beforeSnap) {
		return RoutingTargetsResponse{
			Status:   StatusUnsupported,
			ServerID: beforeSnap.ServerID,
			BootID:   beforeSnap.BootID,
			Targets:  []cpaext.RoutingTargetDTO{},
		}, nil
	}

	dto, supported, err := s.fetchTargetsFromCPA(ctx, beforeSnap)
	if err != nil {
		return RoutingTargetsResponse{}, err
	}
	if !supported {
		return RoutingTargetsResponse{
			Status:   StatusUnsupported,
			ServerID: beforeSnap.ServerID,
			BootID:   beforeSnap.BootID,
			Targets:  []cpaext.RoutingTargetDTO{},
		}, nil
	}
	if err := s.verifyAfterSnapshot(ctx, beforeSnap); err != nil {
		return RoutingTargetsResponse{}, err
	}
	if dto.Targets == nil {
		dto.Targets = []cpaext.RoutingTargetDTO{}
	}
	return RoutingTargetsResponse{
		Status:     StatusOK,
		ServerID:   firstNonEmpty(dto.ServerID, beforeSnap.ServerID),
		BootID:     firstNonEmpty(dto.BootID, beforeSnap.BootID),
		AppliedRev: dto.AppliedRev,
		Targets:    dto.Targets,
	}, nil
}

// GetGroupPolicy proxies GET /v8/management/routing/group-policy with Trial Hold
// safety, unsupported v8 degradation, and full A->B->A generation validation.
func (s *Service) GetGroupPolicy(ctx context.Context) (GroupPolicyResponse, error) {
	ready, err := s.isSchemaReady(ctx)
	if err != nil {
		return GroupPolicyResponse{}, newServiceError(err, http.StatusInternalServerError, "schema_probe_failed", "failed to probe extension schema readiness")
	}
	if !ready {
		return GroupPolicyResponse{
			Status:         StatusTrialHoldUninitialized,
			ProviderGroups: []cpaext.ProviderGroupDTO{},
		}, nil
	}
	if s.authority == nil {
		return GroupPolicyResponse{}, newServiceError(ErrUpstreamUnavailable, http.StatusBadGateway, "authority_unavailable", "gateway extension authority is not configured")
	}

	beforeSnap, err := s.snapshotAndVerify(ctx)
	if err != nil {
		return GroupPolicyResponse{}, err
	}
	if !supportsGroupRouting(beforeSnap) {
		return GroupPolicyResponse{
			Status:         StatusUnsupported,
			ServerID:       beforeSnap.ServerID,
			BootID:         beforeSnap.BootID,
			ProviderGroups: []cpaext.ProviderGroupDTO{},
		}, nil
	}

	dto, supported, err := s.fetchPolicyFromCPA(ctx, beforeSnap)
	if err != nil {
		return GroupPolicyResponse{}, err
	}
	if !supported {
		return GroupPolicyResponse{
			Status:         StatusUnsupported,
			ServerID:       beforeSnap.ServerID,
			BootID:         beforeSnap.BootID,
			ProviderGroups: []cpaext.ProviderGroupDTO{},
		}, nil
	}
	if err := s.verifyAfterSnapshot(ctx, beforeSnap); err != nil {
		return GroupPolicyResponse{}, err
	}
	if dto.ProviderGroups == nil {
		dto.ProviderGroups = []cpaext.ProviderGroupDTO{}
	}
	return GroupPolicyResponse{
		Status:         StatusOK,
		ServerID:       firstNonEmpty(dto.ServerID, beforeSnap.ServerID),
		BootID:         firstNonEmpty(dto.BootID, beforeSnap.BootID),
		AppliedRev:     dto.AppliedRev,
		ETag:           dto.ETag,
		ProviderGroups: dto.ProviderGroups,
		GroupRouting:   dto.GroupRouting,
	}, nil
}

// Preview runs full static validation, calculates routing chain and affected
// clients, warns on high-risk transitions (default -> deny), and issues a
// short-lived preview_id bound to clientSession, policy digest, and generation.
// It never writes to SQLite or CPA.
func (s *Service) Preview(ctx context.Context, clientSession string, req RoutingPreviewRequest) (RoutingPreviewResponse, error) {
	ready, err := s.isSchemaReady(ctx)
	if err != nil {
		return RoutingPreviewResponse{}, newServiceError(err, http.StatusInternalServerError, "schema_probe_failed", "failed to probe extension schema readiness")
	}
	if !ready {
		return RoutingPreviewResponse{
			Status:   StatusTrialHoldUninitialized,
			Valid:    false,
			Warnings: []string{"CPAMP is in post-upgrade trial hold verification; preview will be available once initialization finishes"},
			Errors:   []string{},
		}, nil
	}
	if s.authority == nil {
		return RoutingPreviewResponse{}, newServiceError(ErrUpstreamUnavailable, http.StatusBadGateway, "authority_unavailable", "gateway extension authority is not configured")
	}

	beforeSnap, err := s.snapshotAndVerify(ctx)
	if err != nil {
		return RoutingPreviewResponse{}, err
	}
	if !supportsGroupRouting(beforeSnap) {
		return RoutingPreviewResponse{
			Status:   StatusUnsupported,
			Valid:    false,
			Warnings: []string{},
			Errors:   []string{"connected CPA gateway does not support v8 group routing"},
		}, nil
	}

	targetsDTO, targetsSupported, err := s.fetchTargetsFromCPA(ctx, beforeSnap)
	if err != nil {
		return RoutingPreviewResponse{}, err
	}
	if !targetsSupported {
		return RoutingPreviewResponse{
			Status:   StatusUnsupported,
			Valid:    false,
			Warnings: []string{},
			Errors:   []string{"connected CPA gateway does not support v8 routing targets"},
		}, nil
	}

	policyDTO, policySupported, err := s.fetchPolicyFromCPA(ctx, beforeSnap)
	if err != nil {
		return RoutingPreviewResponse{}, err
	}
	if !policySupported {
		return RoutingPreviewResponse{
			Status:   StatusUnsupported,
			Valid:    false,
			Warnings: []string{},
			Errors:   []string{"connected CPA gateway does not support v8 group policy"},
		}, nil
	}
	if err := s.verifyAfterSnapshot(ctx, beforeSnap); err != nil {
		return RoutingPreviewResponse{}, err
	}

	analysis := ValidateAndAnalyze(
		&policyDTO,
		req.ProviderGroups,
		req.GroupRouting,
		targetsDTO.Targets,
		true,
		req.ProviderBindings,
		req.SampleModel,
		req.SampleClientID,
	)

	resp := RoutingPreviewResponse{
		Status:          StatusOK,
		Valid:           analysis.Valid,
		PreviewRequired: analysis.HighRiskSwitch,
		Warnings:        analysis.Warnings,
		Errors:          analysis.Errors,
		AffectedClients: analysis.AffectedClients,
		ResolvedChain:   analysis.ResolvedChain,
	}

	if analysis.Valid {
		digest, err := CanonicalPolicyDigest(req.ProviderGroups, req.GroupRouting)
		if err != nil {
			return RoutingPreviewResponse{}, newServiceError(err, http.StatusInternalServerError, "digest_failed", "failed to compute canonical policy digest")
		}
		previewID, err := s.issuePreview(beforeSnap, strings.TrimSpace(clientSession), digest, analysis.HighRiskSwitch)
		if err != nil {
			return RoutingPreviewResponse{}, newServiceError(err, http.StatusInternalServerError, "preview_issue_failed", "failed to issue preview token")
		}
		resp.PreviewID = previewID
	}
	return resp, nil
}

// SaveGroupPolicy proxies PUT /v8/management/routing/group-policy with Trial
// Hold write blocking, identity persistence enforcement, A->B->A generation
// checks, strong If-Match + expected_applied_rev forwarding, static validation,
// and high-risk preview_id verification.
func (s *Service) SaveGroupPolicy(ctx context.Context, clientSession string, ifMatchHeader string, req GroupPolicySaveRequest) (GroupPolicyResponse, error) {
	if s.trialHoldFn() {
		return GroupPolicyResponse{}, newServiceError(
			ErrTrialHold,
			http.StatusServiceUnavailable,
			middleware.TrialHoldErrorCode,
			middleware.TrialHoldErrorMessage,
		)
	}
	ready, err := s.isSchemaReady(ctx)
	if err != nil {
		return GroupPolicyResponse{}, newServiceError(err, http.StatusInternalServerError, "schema_probe_failed", "failed to probe extension schema readiness")
	}
	if !ready {
		return GroupPolicyResponse{}, newServiceError(
			ErrTrialHold,
			http.StatusServiceUnavailable,
			middleware.TrialHoldErrorCode,
			middleware.TrialHoldErrorMessage,
		)
	}
	if s.authority == nil {
		return GroupPolicyResponse{}, newServiceError(ErrUpstreamUnavailable, http.StatusBadGateway, "authority_unavailable", "gateway extension authority is not configured")
	}

	strongETag, err := resolveStrongETag(ifMatchHeader, req.ETag)
	if err != nil {
		return GroupPolicyResponse{}, err
	}

	beforeSnap, err := s.snapshotAndVerify(ctx)
	if err != nil {
		return GroupPolicyResponse{}, err
	}
	if !supportsGroupRouting(beforeSnap) {
		return GroupPolicyResponse{}, newServiceError(ErrUnsupported, http.StatusNotImplemented, "extension_unsupported", "connected CPA gateway does not support v8 group routing")
	}
	if !beforeSnap.IdentityPersisted || !beforeSnap.Capabilities.IdentityPersisted {
		return GroupPolicyResponse{}, newServiceError(ErrIdentityNotPersisted, http.StatusConflict, "identity_not_persisted", "gateway server_id is not persisted; group policy writes are blocked")
	}
	if beforeSnap.ServerID == "" || beforeSnap.BootID == "" {
		return GroupPolicyResponse{}, newServiceError(ErrGenerationMismatch, http.StatusConflict, "generation_mismatch", "gateway identity metadata (server_id/boot_id) is incomplete")
	}
	writable, reason := s.authority.WriteAllowed(ctx)
	if !writable || !beforeSnap.Writable {
		msg := firstNonEmpty(reason, beforeSnap.ReadOnlyReason, "gateway extension writes are currently disabled")
		return GroupPolicyResponse{}, newServiceError(ErrReadOnly, http.StatusForbidden, "read_only", msg)
	}

	if err := verifyCallerGenerationExpectations(beforeSnap, req); err != nil {
		return GroupPolicyResponse{}, err
	}

	writeSpec := cpaext.WriteGuardSpec{
		Action:                  cpaext.ActionGroupWrite,
		RequiredCapabilities:    []string{cpaext.CapGroupRoutingV1},
		InstallationID:          beforeSnap.InstallationID,
		ConnectionID:            beforeSnap.ConnectionID,
		ExpectedServerID:        beforeSnap.ServerID,
		ExpectedBootID:          beforeSnap.BootID,
		ExpectedConnectionEpoch: cpaext.Uint64Ptr(beforeSnap.ConnectionEpoch),
		RequirePersisted:        true,
	}
	if _, err := cpaext.GuardWrite(ctx, s.authority, writeSpec); err != nil {
		return GroupPolicyResponse{}, mapAuthorityError(err)
	}

	// Read current targets and policy for pre-write validation and high-risk detection.
	targetsDTO, targetsSupported, err := s.fetchTargetsFromCPA(ctx, beforeSnap)
	if err != nil {
		return GroupPolicyResponse{}, err
	}
	if !targetsSupported {
		return GroupPolicyResponse{}, newServiceError(ErrUnsupported, http.StatusNotImplemented, "extension_unsupported", "connected CPA gateway does not support v8 routing targets")
	}
	currentPolicy, policySupported, err := s.fetchPolicyFromCPA(ctx, beforeSnap)
	if err != nil {
		return GroupPolicyResponse{}, err
	}
	if !policySupported {
		return GroupPolicyResponse{}, newServiceError(ErrUnsupported, http.StatusNotImplemented, "extension_unsupported", "connected CPA gateway does not support v8 group policy")
	}

	// Run full static policy validation before issuing CPA PUT.
	analysis := ValidateAndAnalyze(
		&currentPolicy,
		req.ProviderGroups,
		req.GroupRouting,
		targetsDTO.Targets,
		true,
		req.ProviderBindings,
		"",
		"",
	)
	if !analysis.Valid {
		return GroupPolicyResponse{}, newServiceError(
			ErrValidationFailed,
			http.StatusUnprocessableEntity,
			"invalid_group_policy",
			"group policy failed validation",
			analysis.Errors...,
		)
	}

	// Validate preview_id when required (high-risk switch) or explicitly provided.
	trimmedPreviewID := strings.TrimSpace(req.PreviewID)
	trimmedSession := strings.TrimSpace(clientSession)
	if analysis.HighRiskSwitch || trimmedPreviewID != "" {
		digest, err := CanonicalPolicyDigest(req.ProviderGroups, req.GroupRouting)
		if err != nil {
			return GroupPolicyResponse{}, newServiceError(err, http.StatusInternalServerError, "digest_failed", "failed to compute canonical policy digest")
		}
		if err := s.verifyPreview(beforeSnap, trimmedSession, trimmedPreviewID, digest, analysis.HighRiskSwitch); err != nil {
			return GroupPolicyResponse{}, err
		}
	}

	if req.ExpectedAppliedRev != nil && *req.ExpectedAppliedRev != currentPolicy.AppliedRev {
		return GroupPolicyResponse{}, newServiceError(
			ErrPreconditionFailed,
			http.StatusPreconditionFailed,
			"precondition_failed",
			"expected_applied_rev does not match current gateway applied_rev",
		)
	}
	if !etagsEquivalent(currentPolicy.ETag, strongETag) {
		return GroupPolicyResponse{}, newServiceError(
			ErrPreconditionFailed,
			http.StatusPreconditionFailed,
			"precondition_failed",
			"group policy ETag is stale; reload and retry",
		)
	}

	// Build CPA PUT payload with strong If-Match and expected_applied_rev.
	expectedRev := req.ExpectedAppliedRev
	if expectedRev == nil {
		rev := currentPolicy.AppliedRev
		expectedRev = &rev
	}
	putPayload := cpaext.GroupPolicyPutRequestDTO{
		ExpectedAppliedRev: expectedRev,
		ProviderGroups:     nonNilGroups(req.ProviderGroups),
		GroupRouting:       req.GroupRouting,
		ProviderBindings:   req.ProviderBindings,
	}
	bodyBytes, err := json.Marshal(putPayload)
	if err != nil {
		return GroupPolicyResponse{}, newServiceError(err, http.StatusInternalServerError, "marshal_failed", "failed to encode group policy request")
	}

	headers := http.Header{}
	headers.Set("Content-Type", "application/json")
	headers.Set("If-Match", strongETag)
	if beforeSnap.ServerID != "" {
		headers.Set(headerCPAServerID, beforeSnap.ServerID)
	}
	if beforeSnap.BootID != "" {
		headers.Set(headerCPABootID, beforeSnap.BootID)
	}
	if trimmedSession != "" {
		headers.Set(cpaext.HeaderClientSession, trimmedSession)
	}

	resp, err := cpaext.DoGuardedWrite(ctx, s.authority, writeSpec, cpaext.ManagementRequest{
		Method:  http.MethodPut,
		Path:    cpaPathRoutingGroupPolicy,
		Headers: headers,
		Body:    bodyBytes,
	})
	if err != nil {
		return GroupPolicyResponse{}, mapAuthorityError(err)
	}
	if err := verifyResponseEnvelope(beforeSnap, resp); err != nil {
		return GroupPolicyResponse{}, err
	}

	switch resp.StatusCode {
	case http.StatusOK:
		var updated cpaext.GroupPolicyDTO
		if err := json.Unmarshal(resp.Body, &updated); err != nil {
			return GroupPolicyResponse{}, newServiceError(ErrUpstreamUnavailable, http.StatusBadGateway, "invalid_upstream_response", "failed to decode CPA group policy response")
		}
		if updated.ETag == "" {
			updated.ETag = strings.TrimSpace(resp.Headers.Get("ETag"))
		}
		if err := verifyPayloadGeneration(beforeSnap, updated.ServerID, updated.BootID); err != nil {
			return GroupPolicyResponse{}, err
		}
		if err := s.verifyAfterSnapshot(ctx, beforeSnap); err != nil {
			return GroupPolicyResponse{}, err
		}
		if trimmedPreviewID != "" {
			s.consumePreview(trimmedPreviewID)
		}
		s.recordAuditBestEffort(ctx, beforeSnap.ServerID, trimmedSession, updated.AppliedRev, analysis.HighRiskSwitch)
		if updated.ProviderGroups == nil {
			updated.ProviderGroups = []cpaext.ProviderGroupDTO{}
		}
		return GroupPolicyResponse{
			Status:         StatusOK,
			ServerID:       firstNonEmpty(updated.ServerID, beforeSnap.ServerID),
			BootID:         firstNonEmpty(updated.BootID, beforeSnap.BootID),
			AppliedRev:     updated.AppliedRev,
			ETag:           updated.ETag,
			ProviderGroups: updated.ProviderGroups,
			GroupRouting:   updated.GroupRouting,
		}, nil
	case http.StatusPreconditionFailed:
		return GroupPolicyResponse{}, newServiceError(ErrPreconditionFailed, http.StatusPreconditionFailed, "precondition_failed", extractUpstreamMessage(resp.Body, "group policy was modified concurrently; reload and retry"))
	case http.StatusPreconditionRequired:
		return GroupPolicyResponse{}, newServiceError(ErrPreconditionRequired, http.StatusPreconditionRequired, "precondition_required", extractUpstreamMessage(resp.Body, "strong If-Match precondition is required"))
	case http.StatusUnprocessableEntity:
		return GroupPolicyResponse{}, newServiceError(ErrValidationFailed, http.StatusUnprocessableEntity, "invalid_group_policy", extractUpstreamMessage(resp.Body, "gateway rejected group policy"))
	case http.StatusNotFound:
		return GroupPolicyResponse{}, newServiceError(ErrUnsupported, http.StatusNotImplemented, "extension_unsupported", "connected CPA gateway does not implement v8 group policy")
	case http.StatusConflict:
		return GroupPolicyResponse{}, newServiceError(ErrConflict, http.StatusConflict, "conflict", extractUpstreamMessage(resp.Body, "gateway reported a routing policy conflict"))
	case http.StatusUnauthorized, http.StatusForbidden:
		return GroupPolicyResponse{}, newServiceError(ErrGatewayAuthFailed, http.StatusBadGateway, "gateway_auth_failed", "gateway rejected management credentials")
	default:
		return GroupPolicyResponse{}, newServiceError(ErrUpstreamUnavailable, http.StatusBadGateway, "upstream_error", fmt.Sprintf("gateway returned unexpected status %d", resp.StatusCode))
	}
}

func (s *Service) isSchemaReady(ctx context.Context) (bool, error) {
	if s.schemaReadyFn != nil {
		return s.schemaReadyFn(ctx)
	}
	if s.db == nil {
		return true, nil
	}
	return sqlite.IsExtCPASchemaReady(ctx, s.db)
}

func (s *Service) snapshotAndVerify(ctx context.Context) (cpaext.AuthoritySnapshot, error) {
	snap, err := s.authority.Snapshot(ctx)
	if err != nil {
		return cpaext.AuthoritySnapshot{}, mapAuthorityError(err)
	}
	if snap.ServerID != "" && snap.Capabilities.ServerID != "" && snap.ServerID != snap.Capabilities.ServerID {
		return cpaext.AuthoritySnapshot{}, newServiceError(ErrGenerationMismatch, http.StatusConflict, "generation_mismatch", "authority snapshot server_id disagrees with capabilities server_id")
	}
	if snap.BootID != "" && snap.Capabilities.BootID != "" && snap.BootID != snap.Capabilities.BootID {
		return cpaext.AuthoritySnapshot{}, newServiceError(ErrGenerationMismatch, http.StatusConflict, "generation_mismatch", "authority snapshot boot_id disagrees with capabilities boot_id")
	}
	if err := s.checkAndAdvanceAnchor(ctx, snap); err != nil {
		return cpaext.AuthoritySnapshot{}, err
	}
	return snap, nil
}

func (s *Service) verifyAfterSnapshot(ctx context.Context, before cpaext.AuthoritySnapshot) error {
	after, err := s.authority.Snapshot(ctx)
	if err != nil {
		return mapAuthorityError(err)
	}
	if after.InstallationID != before.InstallationID ||
		after.ConnectionID != before.ConnectionID ||
		after.ConnectionEpoch != before.ConnectionEpoch ||
		after.ServerID != before.ServerID ||
		after.BootID != before.BootID {
		return newServiceError(ErrGenerationMismatch, http.StatusConflict, "generation_mismatch", "gateway generation changed during request (A->B->A or restart detected)")
	}
	return nil
}

func (s *Service) checkAndAdvanceAnchor(ctx context.Context, snap cpaext.AuthoritySnapshot) error {
	key := snap.InstallationID + "\x00" + snap.ConnectionID
	if err := s.checkControlEpochDB(ctx, snap); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if prev, ok := s.anchors[key]; ok {
		if snap.ConnectionEpoch < prev.ConnectionEpoch {
			return newServiceError(ErrGenerationMismatch, http.StatusConflict, "generation_mismatch", "connection_epoch regressed")
		}
		if snap.ConnectionEpoch == prev.ConnectionEpoch && prev.ServerID != "" && snap.ServerID != "" && prev.ServerID != snap.ServerID {
			return newServiceError(ErrGenerationMismatch, http.StatusConflict, "generation_mismatch", "server_id changed without advancing connection_epoch")
		}
	}
	s.anchors[key] = generationAnchor{
		InstallationID:  snap.InstallationID,
		ConnectionID:    snap.ConnectionID,
		ConnectionEpoch: snap.ConnectionEpoch,
		ServerID:        snap.ServerID,
		BootID:          snap.BootID,
	}
	return nil
}

func (s *Service) checkControlEpochDB(ctx context.Context, snap cpaext.AuthoritySnapshot) error {
	if s.db == nil || snap.InstallationID == "" || snap.ConnectionID == "" {
		return nil
	}
	ready, err := s.isSchemaReady(ctx)
	if err != nil || !ready {
		return nil
	}
	var dbEpoch uint64
	var dbServerID string
	err = s.db.QueryRowContext(
		ctx,
		`SELECT connection_epoch, server_id FROM ext_cpa_control_epochs WHERE installation_id = ? AND connection_id = ?`,
		snap.InstallationID,
		snap.ConnectionID,
	).Scan(&dbEpoch, &dbServerID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return nil
	}
	if snap.ConnectionEpoch < dbEpoch {
		return newServiceError(ErrGenerationMismatch, http.StatusConflict, "generation_mismatch", "connection_epoch regressed behind persisted control epoch")
	}
	if snap.ConnectionEpoch == dbEpoch && dbServerID != "" && snap.ServerID != "" && dbServerID != snap.ServerID {
		return newServiceError(ErrGenerationMismatch, http.StatusConflict, "generation_mismatch", "server_id conflicts with persisted control epoch")
	}
	return nil
}

func (s *Service) fetchTargetsFromCPA(ctx context.Context, snap cpaext.AuthoritySnapshot) (cpaext.RoutingTargetsDTO, bool, error) {
	headers := http.Header{}
	if snap.ServerID != "" {
		headers.Set(headerCPAServerID, snap.ServerID)
	}
	if snap.BootID != "" {
		headers.Set(headerCPABootID, snap.BootID)
	}
	resp, err := s.authority.Do(ctx, cpaext.ManagementRequest{
		Method:  http.MethodGet,
		Path:    cpaPathRoutingTargets,
		Headers: headers,
	})
	if err != nil {
		return cpaext.RoutingTargetsDTO{}, false, mapAuthorityError(err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return cpaext.RoutingTargetsDTO{}, false, nil
	}
	if err := verifyResponseEnvelope(snap, resp); err != nil {
		return cpaext.RoutingTargetsDTO{}, false, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return cpaext.RoutingTargetsDTO{}, false, newServiceError(ErrGatewayAuthFailed, http.StatusBadGateway, "gateway_auth_failed", "gateway rejected management credentials")
	}
	if resp.StatusCode != http.StatusOK {
		return cpaext.RoutingTargetsDTO{}, false, newServiceError(ErrUpstreamUnavailable, http.StatusBadGateway, "upstream_error", fmt.Sprintf("gateway targets endpoint returned status %d", resp.StatusCode))
	}
	var dto cpaext.RoutingTargetsDTO
	if err := json.Unmarshal(resp.Body, &dto); err != nil {
		return cpaext.RoutingTargetsDTO{}, false, newServiceError(ErrUpstreamUnavailable, http.StatusBadGateway, "invalid_upstream_response", "failed to decode CPA routing targets")
	}
	if err := verifyPayloadGeneration(snap, dto.ServerID, dto.BootID); err != nil {
		return cpaext.RoutingTargetsDTO{}, false, err
	}
	return dto, true, nil
}

func (s *Service) fetchPolicyFromCPA(ctx context.Context, snap cpaext.AuthoritySnapshot) (cpaext.GroupPolicyDTO, bool, error) {
	headers := http.Header{}
	if snap.ServerID != "" {
		headers.Set(headerCPAServerID, snap.ServerID)
	}
	if snap.BootID != "" {
		headers.Set(headerCPABootID, snap.BootID)
	}
	resp, err := s.authority.Do(ctx, cpaext.ManagementRequest{
		Method:  http.MethodGet,
		Path:    cpaPathRoutingGroupPolicy,
		Headers: headers,
	})
	if err != nil {
		return cpaext.GroupPolicyDTO{}, false, mapAuthorityError(err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return cpaext.GroupPolicyDTO{}, false, nil
	}
	if err := verifyResponseEnvelope(snap, resp); err != nil {
		return cpaext.GroupPolicyDTO{}, false, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return cpaext.GroupPolicyDTO{}, false, newServiceError(ErrGatewayAuthFailed, http.StatusBadGateway, "gateway_auth_failed", "gateway rejected management credentials")
	}
	if resp.StatusCode != http.StatusOK {
		return cpaext.GroupPolicyDTO{}, false, newServiceError(ErrUpstreamUnavailable, http.StatusBadGateway, "upstream_error", fmt.Sprintf("gateway group-policy endpoint returned status %d", resp.StatusCode))
	}
	var dto cpaext.GroupPolicyDTO
	if err := json.Unmarshal(resp.Body, &dto); err != nil {
		return cpaext.GroupPolicyDTO{}, false, newServiceError(ErrUpstreamUnavailable, http.StatusBadGateway, "invalid_upstream_response", "failed to decode CPA group policy")
	}
	if dto.ETag == "" {
		dto.ETag = strings.TrimSpace(resp.Headers.Get("ETag"))
	}
	if err := verifyPayloadGeneration(snap, dto.ServerID, dto.BootID); err != nil {
		return cpaext.GroupPolicyDTO{}, false, err
	}
	return dto, true, nil
}

func (s *Service) issuePreview(snap cpaext.AuthoritySnapshot, clientSession, policyDigest string, highRisk bool) (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	id := "prv_" + hex.EncodeToString(raw[:])
	now := s.nowFn().UTC()

	s.mu.Lock()
	defer s.mu.Unlock()

	for k, rec := range s.previews {
		if !now.Before(rec.ExpiresAt) {
			delete(s.previews, k)
		}
	}
	for len(s.previews) >= s.maxPreviews {
		var oldestKey string
		var oldestTime time.Time
		for k, rec := range s.previews {
			if oldestKey == "" || rec.ExpiresAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = rec.ExpiresAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(s.previews, oldestKey)
	}

	s.previews[id] = previewRecord{
		ID:              id,
		ClientSession:   clientSession,
		PolicyDigest:    policyDigest,
		InstallationID:  snap.InstallationID,
		ConnectionID:    snap.ConnectionID,
		ConnectionEpoch: snap.ConnectionEpoch,
		ServerID:        snap.ServerID,
		BootID:          snap.BootID,
		HighRisk:        highRisk,
		ExpiresAt:       now.Add(s.previewTTL),
	}
	return id, nil
}

func (s *Service) verifyPreview(snap cpaext.AuthoritySnapshot, clientSession, previewID, policyDigest string, highRisk bool) error {
	if previewID == "" {
		if highRisk {
			return newPreviewServiceError(
				ErrPreviewRequired,
				http.StatusPreconditionRequired,
				"preview_confirmation_required",
				"high-risk routing transition requires preview confirmation",
				true,
			)
		}
		return nil
	}
	if highRisk && clientSession == "" {
		return newPreviewServiceError(
			ErrClientSessionRequired,
			http.StatusBadRequest,
			"client_session_required",
			"X-CPAMP-Client-Session header is required for high-risk routing confirmation",
			true,
		)
	}
	now := s.nowFn().UTC()

	s.mu.Lock()
	rec, exists := s.previews[previewID]
	if exists && !now.Before(rec.ExpiresAt) {
		delete(s.previews, previewID)
		s.mu.Unlock()
		return newPreviewServiceError(
			ErrPreviewExpired,
			http.StatusConflict,
			"preview_expired",
			"routing preview_id has expired; run preview again",
			highRisk,
		)
	}
	s.mu.Unlock()

	if !exists {
		return newPreviewServiceError(
			ErrPreviewInvalid,
			http.StatusConflict,
			"preview_invalid",
			"routing preview_id is invalid or already consumed",
			highRisk,
		)
	}
	if rec.InstallationID != snap.InstallationID ||
		rec.ConnectionID != snap.ConnectionID ||
		rec.ConnectionEpoch != snap.ConnectionEpoch ||
		rec.ServerID != snap.ServerID ||
		rec.BootID != snap.BootID {
		return newPreviewServiceError(
			ErrGenerationMismatch,
			http.StatusConflict,
			"generation_mismatch",
			"gateway generation changed since preview_id was issued",
			highRisk,
		)
	}
	if rec.ClientSession != clientSession {
		return newPreviewServiceError(
			ErrPreviewSessionMismatch,
			http.StatusConflict,
			"preview_session_mismatch",
			"routing preview_id belongs to a different browser session",
			highRisk,
		)
	}
	if rec.PolicyDigest != policyDigest {
		return newPreviewServiceError(
			ErrPreviewDigestMismatch,
			http.StatusConflict,
			"preview_digest_mismatch",
			"routing policy differs from the previewed payload",
			highRisk,
		)
	}
	if highRisk && !rec.HighRisk {
		return newPreviewServiceError(
			ErrPreviewRequired,
			http.StatusPreconditionRequired,
			"preview_confirmation_required",
			"high-risk routing transition requires preview confirmation",
			true,
		)
	}
	return nil
}

func (s *Service) consumePreview(previewID string) {
	s.mu.Lock()
	delete(s.previews, previewID)
	s.mu.Unlock()
}

func (s *Service) recordAuditBestEffort(ctx context.Context, serverID, actorSession string, appliedRev uint64, highRisk bool) {
	if s.db == nil || s.trialHoldFn() {
		return
	}
	ready, err := s.isSchemaReady(ctx)
	if err != nil || !ready {
		return
	}
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return
	}
	eventID := "evt_" + hex.EncodeToString(raw[:])
	detail, _ := json.Marshal(map[string]any{
		"applied_rev": appliedRev,
		"high_risk":   highRisk,
	})
	_, _ = s.db.ExecContext(
		ctx,
		`INSERT INTO ext_cpa_audit_events (event_id, server_id, category, action, actor_session, target_id, detail_json, created_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		eventID,
		serverID,
		"routing",
		"group_policy_put",
		actorSession,
		"group-policy",
		string(detail),
		s.nowFn().UTC().UnixMilli(),
	)
}

func supportsGroupRouting(snap cpaext.AuthoritySnapshot) bool {
	return snap.Supported && snap.Capabilities.HasCapability(cpaext.CapGroupRoutingV1)
}

func verifyResponseEnvelope(snap cpaext.AuthoritySnapshot, resp cpaext.ManagementResponse) error {
	if (resp.HasConnectionEpoch || (snap.ConnectionEpoch > 0 && resp.ConnectionEpoch > 0)) && resp.ConnectionEpoch != snap.ConnectionEpoch {
		return newServiceError(ErrGenerationMismatch, http.StatusConflict, "generation_mismatch", "response connection_epoch differs from authority snapshot")
	}
	if snap.ServerID != "" {
		if resp.ServerID != "" && resp.ServerID != snap.ServerID {
			return newServiceError(ErrGenerationMismatch, http.StatusConflict, "generation_mismatch", "response server_id differs from authority snapshot")
		}
		if hdrID := strings.TrimSpace(resp.Headers.Get(headerCPAServerID)); hdrID != "" && hdrID != snap.ServerID {
			return newServiceError(ErrGenerationMismatch, http.StatusConflict, "generation_mismatch", "response X-CPA-SERVER-ID differs from authority snapshot")
		}
	}
	if snap.BootID != "" {
		if hdrBoot := strings.TrimSpace(resp.Headers.Get(headerCPABootID)); hdrBoot != "" && hdrBoot != snap.BootID {
			return newServiceError(ErrGenerationMismatch, http.StatusConflict, "generation_mismatch", "response X-CPA-Boot-ID differs from authority snapshot")
		}
	}
	return nil
}

func verifyPayloadGeneration(snap cpaext.AuthoritySnapshot, serverID, bootID string) error {
	if snap.ServerID != "" && serverID != "" && serverID != snap.ServerID {
		return newServiceError(ErrGenerationMismatch, http.StatusConflict, "generation_mismatch", "payload server_id differs from authority snapshot")
	}
	if snap.BootID != "" && bootID != "" && bootID != snap.BootID {
		return newServiceError(ErrGenerationMismatch, http.StatusConflict, "generation_mismatch", "payload boot_id differs from authority snapshot")
	}
	return nil
}

func verifyCallerGenerationExpectations(snap cpaext.AuthoritySnapshot, req GroupPolicySaveRequest) error {
	if req.ExpectedServerID != "" && req.ExpectedServerID != snap.ServerID {
		return newServiceError(ErrGenerationMismatch, http.StatusConflict, "generation_mismatch", "expected_server_id does not match active gateway")
	}
	if req.ExpectedBootID != "" && req.ExpectedBootID != snap.BootID {
		return newServiceError(ErrGenerationMismatch, http.StatusConflict, "generation_mismatch", "expected_boot_id does not match active gateway")
	}
	if req.ExpectedConnectionEpoch != nil && *req.ExpectedConnectionEpoch != snap.ConnectionEpoch {
		return newServiceError(ErrGenerationMismatch, http.StatusConflict, "generation_mismatch", "expected_connection_epoch does not match active gateway")
	}
	return nil
}

func resolveStrongETag(ifMatchHeader, bodyETag string) (string, error) {
	hdr := strings.TrimSpace(ifMatchHeader)
	body := strings.TrimSpace(bodyETag)
	if hdr == "" && body == "" {
		return "", newServiceError(ErrPreconditionRequired, http.StatusPreconditionRequired, "precondition_required", "strong If-Match ETag is required")
	}
	if hdr != "" && isWeakOrWildcardETag(hdr) {
		return "", newServiceError(ErrPreconditionFailed, http.StatusPreconditionFailed, "weak_etag_rejected", "weak or wildcard If-Match ETag is not permitted")
	}
	if body != "" && isWeakOrWildcardETag(body) {
		return "", newServiceError(ErrPreconditionFailed, http.StatusPreconditionFailed, "weak_etag_rejected", "weak or wildcard ETag is not permitted")
	}
	if hdr != "" && body != "" && !etagsEquivalent(hdr, body) {
		return "", newServiceError(ErrInvalidRequest, http.StatusBadRequest, "etag_mismatch", "If-Match header does not match body etag")
	}
	if hdr != "" {
		return hdr, nil
	}
	return body, nil
}

func isWeakOrWildcardETag(etag string) bool {
	if etag == "*" || strings.HasPrefix(etag, "W/") || strings.HasPrefix(etag, "w/") {
		return true
	}
	return strings.ContainsAny(etag, "\r\n")
}

func etagsEquivalent(a, b string) bool {
	na := strings.Trim(strings.TrimSpace(a), "\"")
	nb := strings.Trim(strings.TrimSpace(b), "\"")
	return na != "" && na == nb
}

func mapAuthorityError(err error) error {
	var se *ServiceError
	if errors.As(err, &se) {
		return se
	}
	if errors.Is(err, cpaext.ErrWriteFrozen) {
		return newServiceError(ErrTrialHold, http.StatusServiceUnavailable, middleware.TrialHoldErrorCode, middleware.TrialHoldErrorMessage)
	}
	if errors.Is(err, cpaext.ErrWriteModeObserve) {
		return newServiceError(ErrReadOnly, http.StatusForbidden, cpaext.ReasonWriteModeObserve, err.Error())
	}
	if errors.Is(err, cpaext.ErrActionNotEnabled) {
		return newServiceError(ErrReadOnly, http.StatusForbidden, cpaext.ReasonActionNotEnabled, err.Error())
	}
	if errors.Is(err, cpaext.ErrWriteBlockedByPolicy) {
		return newServiceError(ErrReadOnly, http.StatusForbidden, "read_only", err.Error())
	}
	if errors.Is(err, cpaext.ErrGenerationMismatch) {
		return newServiceError(ErrGenerationMismatch, http.StatusConflict, "generation_mismatch", err.Error())
	}
	if errors.Is(err, cpaext.ErrIdentityNotPersisted) {
		return newServiceError(ErrIdentityNotPersisted, http.StatusConflict, "identity_not_persisted", err.Error())
	}
	if errors.Is(err, cpaext.ErrRequiredCapability) {
		return newServiceError(ErrUnsupported, http.StatusNotImplemented, "extension_unsupported", err.Error())
	}
	return newServiceError(ErrUpstreamUnavailable, http.StatusBadGateway, "upstream_unavailable", err.Error())
}

func extractUpstreamMessage(body []byte, fallback string) string {
	var parsed struct {
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if json.Unmarshal(body, &parsed) == nil {
		if msg := strings.TrimSpace(parsed.Message); msg != "" {
			return msg
		}
		if msg := strings.TrimSpace(parsed.Error); msg != "" {
			return msg
		}
	}
	return fallback
}

func nonNilGroups(groups []cpaext.ProviderGroupDTO) []cpaext.ProviderGroupDTO {
	if groups == nil {
		return []cpaext.ProviderGroupDTO{}
	}
	return groups
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
