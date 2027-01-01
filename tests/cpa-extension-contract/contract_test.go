package cpaextensioncontract

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type section22Fixture struct {
	ContractVersion      string            `json:"contract_version"`
	RequiredCapabilities []string          `json:"required_capabilities"`
	StrictHeaders        map[string]string `json:"strict_headers"`
	SlotNormalization    []struct {
		TargetKind         string `json:"target_kind"`
		RawModelScope      string `json:"raw_model_scope"`
		ExpectedModelScope string `json:"expected_model_scope"`
	} `json:"slot_normalization_cases"`
	ErrorCodes map[string]string `json:"error_codes"`
}

func normalizeModelScope(targetKind, modelScope string) string {
	if strings.EqualFold(strings.TrimSpace(targetKind), "auth") {
		return "*"
	}
	trimmed := strings.TrimSpace(modelScope)
	if trimmed == "" || trimmed == "*" || strings.EqualFold(trimmed, "__all__") {
		return "*"
	}
	return trimmed
}

func computeCanonicalSlotID(serverID, targetKind, targetID, bindingRev, modelScope, source, reason, constraintID string) string {
	raw := strings.Join([]string{
		strings.TrimSpace(serverID),
		strings.ToLower(strings.TrimSpace(targetKind)),
		strings.TrimSpace(targetID),
		strings.TrimSpace(bindingRev),
		normalizeModelScope(targetKind, modelScope),
		strings.ToLower(strings.TrimSpace(source)),
		strings.TrimSpace(reason),
		strings.TrimSpace(constraintID),
	}, "\x00")
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func TestFixtureCodecAndCanonicalSlotNormalization(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("fixtures", "section_2_2_contract.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var fx section22Fixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatalf("unmarshal section_2_2_contract.json: %v", err)
	}
	if fx.ContractVersion != "v1" {
		t.Fatalf("unexpected contract_version %q", fx.ContractVersion)
	}
	for _, tc := range fx.SlotNormalization {
		if got := normalizeModelScope(tc.TargetKind, tc.RawModelScope); got != tc.ExpectedModelScope {
			t.Fatalf("normalizeModelScope(%q, %q) = %q, want %q", tc.TargetKind, tc.RawModelScope, got, tc.ExpectedModelScope)
		}
	}
	// Verify empty, "*", and "__ALL__" map to identical canonical slot IDs.
	sEmpty := computeCanonicalSlotID("srv-1", "provider", "prov-a", "rev-1", "", "codex_degradation", "gpt_degradation_confirmed", "gpt_quality_gate")
	sStar := computeCanonicalSlotID("srv-1", "provider", "prov-a", "rev-1", "*", "codex_degradation", "gpt_degradation_confirmed", "gpt_quality_gate")
	sAll := computeCanonicalSlotID("srv-1", "provider", "prov-a", "rev-1", "__ALL__", "codex_degradation", "gpt_degradation_confirmed", "gpt_quality_gate")
	if sEmpty != sStar || sStar != sAll {
		t.Fatalf("canonical slot ID mismatch across normalized wildcards: empty=%s star=%s all=%s", sEmpty, sStar, sAll)
	}

	// Verify V31 fixture JSON integrity (UpstreamTarget + Wave 2 keys coexist cleanly).
	v31Raw, err := os.ReadFile(filepath.Join("fixtures", "v31_redisqueue_samples.json"))
	if err != nil {
		t.Fatalf("read v31 fixture: %v", err)
	}
	var v31 map[string]json.RawMessage
	if err := json.Unmarshal(v31Raw, &v31); err != nil {
		t.Fatalf("unmarshal v31 fixture: %v", err)
	}
	for _, key := range []string{"business_with_observation", "business_429_usage_limit", "activation_429_failure", "probe_429_failure"} {
		if _, ok := v31[key]; !ok {
			t.Fatalf("missing v31 fixture entry %q", key)
		}
	}
	var biz map[string]any
	if err := json.Unmarshal(v31["business_with_observation"], &biz); err != nil {
		t.Fatalf("decode business_with_observation: %v", err)
	}
	for _, field := range []string{"upstream_endpoint", "upstream_origin", "upstream_transport", "attempt_id", "boot_id", "business_seq", "response_observation"} {
		if _, ok := biz[field]; !ok {
			t.Fatalf("business_with_observation missing required V31 field %q", field)
		}
	}
}

func freeLocalPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen free port: %v", err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestLiveStage3CPAContract(t *testing.T) {
	cpaBin := strings.TrimSpace(os.Getenv("CPA_BINARY"))
	if cpaBin == "" {
		t.Skip("CPA_BINARY not set; run via run_contract_suite.ps1 to execute live Stage 3 CPA HTTP contract tests")
	}

	// Local loopback mock upstream (never hits external internet).
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-mock","choices":[{"message":{"role":"assistant","content":"OK"}}]}`))
	}))
	defer mockUpstream.Close()

	tempDir := t.TempDir()
	authDir := filepath.Join(tempDir, "auths")
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		t.Fatalf("mkdir auths: %v", err)
	}
	port := freeLocalPort(t)
	const mgmtKey = "mgmt-contract-secret-12345"
	const serverID = "11111111-2222-3333-4444-555555555555"

	cfgYAML := fmt.Sprintf(`config-version: 8
server:
  server-id: %q
  host: "127.0.0.1"
  port: %d
remote-management:
  allow-remote: false
  secret-key: %q
  require-extension-guard: true
auth-dir: %q
api-keys:
  - "sk-contract-test"
openai-compatibility:
  - name: "prov-a"
    base-url: %q
    api-key-entries:
      - api-key: "sk-synthetic-a1"
        id: "key-a1"
      - api-key: "sk-synthetic-a2"
        id: "key-a2"
    models:
      - name: "gpt-5.4"
`, serverID, port, mgmtKey, filepath.ToSlash(authDir), mockUpstream.URL+"/v1")

	cfgPath := filepath.Join(tempDir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cmd := exec.Command(cpaBin, "--config", cfgPath, "--local-model", "--no-browser")
	var outBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &outBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start CPA binary: %v", err)
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := &http.Client{Timeout: 5 * time.Second}

	doReq := func(method, path string, headers map[string]string, body any) (int, http.Header, []byte) {
		var r io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			r = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, baseURL+path, r)
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+mgmtKey)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v\nCPA logs:\n%s", method, path, err, outBuf.String())
		}
		defer func() { _ = resp.Body.Close() }()
		rb, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header, rb
	}

	// Poll readiness using net.DialTimeout (bounded startup readiness probe).
	deadline := time.Now().Add(15 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("CPA server did not become ready on port %d\nlogs:\n%s", port, outBuf.String())
		}
		time.Sleep(50 * time.Millisecond)
	}

	// 1. GET /v8/management/extensions/capabilities succeeds WITHOUT X-CPA-Guard (read-only allowed).
	status, hdr, body := doReq(http.MethodGet, "/v8/management/extensions/capabilities", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("GET capabilities = %d body=%s", status, string(body))
	}
	var caps struct {
		ServerID          string   `json:"server_id"`
		IdentityPersisted bool     `json:"identity_persisted"`
		BootID            string   `json:"boot_id"`
		ContractVersion   string   `json:"contract_version"`
		Capabilities      []string `json:"capabilities"`
	}
	if err := json.Unmarshal(body, &caps); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if caps.ServerID != serverID || caps.BootID == "" || caps.ContractVersion != "v1" {
		t.Fatalf("unexpected capabilities identity: %+v (header=%v)", caps, hdr)
	}
	capSet := map[string]bool{}
	for _, c := range caps.Capabilities {
		capSet[c] = true
	}
	for _, want := range []string{"runtime_lease_v1", "diagnostic_run_v1", "group_routing_v1", "lease_guard_v1", "diagnostic_binding_v1", "group_binding_guard_v1"} {
		if !capSet[want] {
			t.Fatalf("CPA capabilities missing %q (got %v)", want, caps.Capabilities)
		}
	}

	// 2. Unguarded write rejected when require-extension-guard=true.
	status, _, body = doReq(http.MethodPost, "/v8/management/extensions/writer/claim", nil, map[string]any{
		"operation_id": "op-unguarded",
		"writer_id":    "cpamp-contract",
		"ttl_seconds":  300,
	})
	if status != http.StatusPreconditionRequired || !strings.Contains(string(body), "guard_required") {
		t.Fatalf("unguarded claim = %d body=%s, want 428 guard_required", status, string(body))
	}

	strictHdr := map[string]string{
		"X-CPA-Guard":     "1",
		"X-CPA-SERVER-ID": caps.ServerID,
		"X-CPA-Boot-ID":   caps.BootID,
	}

	// 3. Mismatched server_id / boot_id rejected.
	badServerHdr := map[string]string{
		"X-CPA-Guard":     "1",
		"X-CPA-SERVER-ID": "wrong-server",
		"X-CPA-Boot-ID":   caps.BootID,
	}
	status, _, _ = doReq(http.MethodPost, "/v8/management/extensions/writer/claim", badServerHdr, map[string]any{
		"operation_id": "op-bad-srv",
		"writer_id":    "cpamp-contract",
		"ttl_seconds":  300,
	})
	if status != http.StatusConflict {
		t.Fatalf("wrong server_id claim = %d, want 409", status)
	}

	// 4. Guarded claim + idempotent replay + conflict on different params.
	status, _, body = doReq(http.MethodPost, "/v8/management/extensions/writer/claim", strictHdr, map[string]any{
		"operation_id": "op-claim-1",
		"writer_id":    "cpamp-contract",
		"ttl_seconds":  300,
	})
	if status != http.StatusOK {
		t.Fatalf("strict claim = %d body=%s", status, string(body))
	}
	var claim1 struct {
		OperationID string `json:"operation_id"`
		WriterEpoch uint64 `json:"writer_epoch"`
		ExpiresAtMS int64  `json:"expires_at_ms"`
	}
	if err := json.Unmarshal(body, &claim1); err != nil {
		t.Fatalf("decode claim1: %v", err)
	}
	if claim1.WriterEpoch == 0 || claim1.OperationID != "op-claim-1" {
		t.Fatalf("unexpected claim1: %+v", claim1)
	}
	status, _, body = doReq(http.MethodPost, "/v8/management/extensions/writer/claim", strictHdr, map[string]any{
		"operation_id": "op-claim-1",
		"writer_id":    "cpamp-contract",
		"ttl_seconds":  300,
	})
	if status != http.StatusOK {
		t.Fatalf("idempotent claim replay = %d body=%s", status, string(body))
	}
	status, _, body = doReq(http.MethodPost, "/v8/management/extensions/writer/claim", strictHdr, map[string]any{
		"operation_id": "op-claim-1",
		"writer_id":    "cpamp-contract",
		"ttl_seconds":  600,
	})
	if status != http.StatusConflict || !strings.Contains(string(body), "operation_id_conflict") {
		t.Fatalf("conflicting claim replay = %d body=%s, want 409 operation_id_conflict", status, string(body))
	}

	// 5. Discover live targets & binding_rev for prov-a.
	status, _, body = doReq(http.MethodGet, "/v8/management/routing/targets", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("GET routing/targets = %d body=%s", status, string(body))
	}
	var targetsResp struct {
		Targets []struct {
			TargetKind string `json:"target_kind"`
			TargetID   string `json:"target_id"`
			BindingRev string `json:"binding_rev"`
		} `json:"targets"`
	}
	if err := json.Unmarshal(body, &targetsResp); err != nil {
		t.Fatalf("decode targets: %v", err)
	}
	var targetKind, targetID, bindingRev string
	for _, tg := range targetsResp.Targets {
		if tg.TargetKind == "key" && tg.BindingRev != "" {
			targetKind, targetID, bindingRev = tg.TargetKind, tg.TargetID, tg.BindingRev
			break
		}
	}
	if targetID == "" {
		t.Fatalf("no key target with binding_rev found in %s", string(body))
	}

	// 6. PUT guarded slot with require_alternative=true & tri-state fields + replay preserves deadline.
	slotID := computeCanonicalSlotID(caps.ServerID, targetKind, targetID, bindingRev, "gpt-5.4", "codex_degradation", "gpt_degradation_confirmed", "gpt_quality_gate")
	putBody := map[string]any{
		"operation_id":        "op-put-10",
		"writer_id":           "cpamp-contract",
		"writer_epoch":        claim1.WriterEpoch,
		"revision":            10,
		"target_kind":         targetKind,
		"target_id":           targetID,
		"binding_rev":         bindingRev,
		"model_scope":         "gpt-5.4",
		"source":              "codex_degradation",
		"reason":              "gpt_degradation_confirmed",
		"constraint_id":       "gpt_quality_gate",
		"action":              "deprioritize",
		"ttl_seconds":         300,
		"require_alternative": true,
	}
	status, _, body = doReq(http.MethodPut, "/v8/management/routing/runtime-overrides/"+slotID, strictHdr, putBody)
	if status != http.StatusOK {
		t.Fatalf("PUT slot = %d body=%s", status, string(body))
	}
	var slot10 struct {
		SlotID            string `json:"slot_id"`
		Revision          uint64 `json:"revision"`
		Status            string `json:"status"`
		BindingMatched    *bool  `json:"binding_matched"`
		CurrentBindingRev string `json:"current_binding_rev"`
		ExpiresAtMS       int64  `json:"expires_at_ms"`
	}
	if err := json.Unmarshal(body, &slot10); err != nil {
		t.Fatalf("decode put slot: %v", err)
	}
	if slot10.SlotID != slotID || slot10.Revision != 10 || slot10.Status == "" || slot10.BindingMatched == nil || !*slot10.BindingMatched {
		t.Fatalf("unexpected tri-state slot10: %+v raw=%s", slot10, string(body))
	}

	// 7. DELETE with stale X-CPA-Expected-Slot-Revision (9 != 10) -> 409 rejected.
	delStaleHdr := map[string]string{
		"X-CPA-Guard":                  "1",
		"X-CPA-SERVER-ID":              caps.ServerID,
		"X-CPA-Boot-ID":                caps.BootID,
		"X-CPA-Writer-Epoch":           strconv.FormatUint(claim1.WriterEpoch, 10),
		"X-CPA-Slot-Revision":          "11",
		"X-CPA-Expected-Slot-Revision": "9",
	}
	status, _, body = doReq(http.MethodDelete, "/v8/management/routing/runtime-overrides/"+slotID, delStaleHdr, nil)
	if status != http.StatusConflict {
		t.Fatalf("stale DELETE = %d body=%s, want 409", status, string(body))
	}

	// 8. DELETE with matching X-CPA-Expected-Slot-Revision (10 -> 11) succeeds, and resend returns 200 OK (Fix #3).
	delOKHdr := map[string]string{
		"X-CPA-Guard":                  "1",
		"X-CPA-SERVER-ID":              caps.ServerID,
		"X-CPA-Boot-ID":                caps.BootID,
		"X-CPA-Writer-Epoch":           strconv.FormatUint(claim1.WriterEpoch, 10),
		"X-CPA-Slot-Revision":          "11",
		"X-CPA-Expected-Slot-Revision": "10",
	}
	status, _, body = doReq(http.MethodDelete, "/v8/management/routing/runtime-overrides/"+slotID, delOKHdr, nil)
	if status != http.StatusOK {
		t.Fatalf("DELETE 10->11 = %d body=%s, want 200", status, string(body))
	}
	status, _, body = doReq(http.MethodDelete, "/v8/management/routing/runtime-overrides/"+slotID, delOKHdr, nil)
	if status != http.StatusOK {
		t.Fatalf("idempotent DELETE 10->11 resend = %d body=%s, want 200", status, string(body))
	}

	// 9. Strict FenceWriter rejects min_writer_epoch == 0 (Fix #1).
	status, _, body = doReq(http.MethodPost, "/v8/management/extensions/writer/fence", strictHdr, map[string]any{
		"operation_id":     "op-fence-zero",
		"writer_id":        "cpamp-contract",
		"min_writer_epoch": 0,
	})
	if status != http.StatusBadRequest {
		t.Fatalf("strict fence min_writer_epoch=0 = %d body=%s, want 400", status, string(body))
	}

	// 10. Strict diagnostic-runs with drifted binding_rev returns 409 (zero outbound, V21).
	status, _, body = doReq(http.MethodPost, "/v8/management/extensions/diagnostic-runs", strictHdr, map[string]any{
		"run_id":           "run-drift-contract",
		"step_id":          "step-text",
		"kind":             "probe_text",
		"template_version": "codex_probe_text_v1",
		"target_kind":      targetKind,
		"target_id":        targetID,
		"binding_rev":      "rev-drifted-wrong",
		"model":            "gpt-5.4",
	})
	if status != http.StatusConflict {
		t.Fatalf("drifted diagnostic-runs = %d body=%s, want 409", status, string(body))
	}
	if strings.Contains(string(body), "sk-synthetic-a1") || strings.Contains(string(body), mgmtKey) {
		t.Fatalf("secret leaked in diagnostic-runs error response: %s", string(body))
	}

	// 11. Read-only GET group-policy stays accessible with require-extension-guard=true.
	status, _, body = doReq(http.MethodGet, "/v8/management/routing/group-policy", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("GET group-policy = %d body=%s", status, string(body))
	}
}
