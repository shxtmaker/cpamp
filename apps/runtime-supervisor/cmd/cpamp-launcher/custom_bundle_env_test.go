//go:build unix

package main

import (
	"context"
	"strings"
	"testing"
)

func TestPrepareAcceptsCustomPinnedManifestAndEnforcesV8Bootstrap(t *testing.T) {
	sys := newFakeSystem(t)
	customManifest := `{"schemaVersion":1,"engine":"cpa","version":"8.1.29-custom.eee60bb774b6","artifactId":"sha256:e48c85c75a19adae186cbee590f6e6143fd8085417d8066b545e8533877175f7","sourceType":"custom-pinned","sourceRepo":"https://github.com/shxtmaker/CLIProxyAPI","sourceCommit":"eee60bb774b69958a2d3c0aa85ee7980350849fa","requiredCapabilities":["lease_guard_v1","diagnostic_binding_v1","group_binding_guard_v1"]}`
	sys.mustSeedFile(t, DefaultCPAArtifactManifestPath, []byte(customManifest), 0, 0, 0o0644)

	prepared, err := prepare(PrepareConfig{BundleFlavor: "full-custom"}, sys)
	if err != nil {
		t.Fatalf("prepare(custom-pinned manifest) failed: %v", err)
	}
	sys.assertNode(t, "/data/runtime/.cpamp-v8-bootstrap", 0, 0, 0o0444, false)
	if prepared.BundleFlavor != "full-custom" {
		t.Fatalf("prepared.BundleFlavor = %q, want full-custom", prepared.BundleFlavor)
	}
	supEnv := environSliceToMap(prepared.SupervisorEnv())
	if supEnv["CPAMP_BUNDLE_FLAVOR"] != "full-custom" {
		t.Fatalf("SupervisorEnv CPAMP_BUNDLE_FLAVOR = %q, want full-custom", supEnv["CPAMP_BUNDLE_FLAVOR"])
	}
	if supEnv["CPAMP_CPA_ARTIFACT_MANIFEST"] != DefaultCPAArtifactManifestPath {
		t.Fatalf("SupervisorEnv CPAMP_CPA_ARTIFACT_MANIFEST = %q", supEnv["CPAMP_CPA_ARTIFACT_MANIFEST"])
	}

	// Custom v8 manifest must still enforce v8 bootstrap guard on tampered empty config.
	sys.mustSeedFile(t, "/data/runtime/gateway/config.yaml", nil, CPAUID, CPAGID, GatewayConfigMode)
	if _, err := prepare(PrepareConfig{BundleFlavor: "full-custom"}, sys); err == nil || !strings.Contains(err.Error(), "invalid bootstrap config size") {
		t.Fatalf("expected custom v8 manifest to enforce bootstrap guard, got: %v", err)
	}
}

func TestLauncherPassesThroughCustomBundleAndExtensionEnvVars(t *testing.T) {
	t.Setenv("CPAMP_BUNDLE_FLAVOR", "full-custom")
	t.Setenv("CPAMP_CPA_ARTIFACT_MANIFEST", "/usr/local/share/cpamp/runtime/cpa-artifact.json")
	cfgFromEnv := PrepareConfigFromEnv()
	if cfgFromEnv.BundleFlavor != "full-custom" {
		t.Fatalf("PrepareConfigFromEnv().BundleFlavor = %q, want full-custom", cfgFromEnv.BundleFlavor)
	}

	prepared := &PreparedRuntime{
		DataDir:                 "/data",
		RuntimeRoot:             "/data/runtime",
		JournalPath:             "/data/runtime/supervisor/operations.sqlite",
		GatewayDir:              "/data/runtime/gateway",
		TokenFile:               "/data/runtime-secret/token",
		RuntimeToken:            strings.Repeat("a", 64),
		CPAUID:                  10001,
		CPAGID:                  10001,
		ManagerUID:              10002,
		ManagerGID:              10002,
		IngressUID:              10003,
		IngressGID:              10003,
		RuntimeAddr:             "127.0.0.1:9081",
		RuntimeIdentity:         "embedded-default",
		CPAExecutablePath:       "/usr/local/bin/cli-proxy-api",
		CPAArtifactManifestPath: "/usr/local/share/cpamp/runtime/cpa-artifact.json",
		BundleFlavor:            "full-custom",
		RuntimeCPAAddr:          "127.0.0.1:8317",
	}
	containerEnv := map[string]string{
		"PATH":                      "/usr/local/bin:/usr/bin:/bin",
		"CPAMP_BUNDLE_FLAVOR":       "full-custom",
		"CPAMP_EXT_WRITE_MODE":      "observe",
		"CPAMP_EXT_ENABLED_ACTIONS": "quota_auto,group_write",
	}

	supEnv := parseEnvironMap(BuildSupervisorChildEnv(prepared, containerEnv))
	if supEnv["CPAMP_BUNDLE_FLAVOR"] != "full-custom" {
		t.Fatalf("supervisor env CPAMP_BUNDLE_FLAVOR = %q, want full-custom", supEnv["CPAMP_BUNDLE_FLAVOR"])
	}
	if supEnv["CPAMP_CPA_ARTIFACT_MANIFEST"] != "/usr/local/share/cpamp/runtime/cpa-artifact.json" {
		t.Fatalf("supervisor env CPAMP_CPA_ARTIFACT_MANIFEST = %q", supEnv["CPAMP_CPA_ARTIFACT_MANIFEST"])
	}

	mgrEnv := parseEnvironMap(BuildManagerChildEnv(prepared, containerEnv))
	for key, want := range map[string]string{
		"CPAMP_BUNDLE_FLAVOR":         "full-custom",
		"CPAMP_CPA_ARTIFACT_MANIFEST": "/usr/local/share/cpamp/runtime/cpa-artifact.json",
		"CPAMP_EXT_WRITE_MODE":        "observe",
		"CPAMP_EXT_ENABLED_ACTIONS":   "quota_auto,group_write",
	} {
		if got := mgrEnv[key]; got != want {
			t.Fatalf("manager env %s = %q, want %q", key, got, want)
		}
	}

	// Empty CPAMP_EXT_ENABLED_ACTIONS must still be preserved cleanly for Manager.
	emptyActionsEnv := parseEnvironMap(BuildManagerChildEnv(prepared, map[string]string{
		"PATH":                      "/usr/bin",
		"CPAMP_BUNDLE_FLAVOR":       "full-custom",
		"CPAMP_EXT_WRITE_MODE":      "observe",
		"CPAMP_EXT_ENABLED_ACTIONS": "",
	}))
	if val, ok := emptyActionsEnv["CPAMP_EXT_ENABLED_ACTIONS"]; !ok || val != "" {
		t.Fatalf("manager env CPAMP_EXT_ENABLED_ACTIONS = (%q, %v), want (\"\", true)", val, ok)
	}

	// Supervisor re-preparation on restart preserves CPAMP_BUNDLE_FLAVOR and manifest path.
	sys := newFakeSystem(t)
	rePrepared, err := prepare(PrepareConfig{BundleFlavor: "full-custom"}, sys)
	if err != nil {
		t.Fatalf("prepare() error = %v", err)
	}
	prepHook := supervisorPreparationWithReaper(rePrepared, containerEnv, func() {}, sys)
	refreshedSpec, err := prepHook(context.Background(), ChildSpec{})
	if err != nil {
		t.Fatalf("supervisorPreparationWithReaper() error = %v", err)
	}
	reSupEnv := parseEnvironMap(refreshedSpec.Env)
	if reSupEnv["CPAMP_BUNDLE_FLAVOR"] != "full-custom" ||
		reSupEnv["CPAMP_CPA_ARTIFACT_MANIFEST"] != DefaultCPAArtifactManifestPath {
		t.Fatalf("restarted supervisor env missing custom bundle vars: %+v", reSupEnv)
	}

	// User-external manager env also passes through custom bundle & extension policy vars.
	userMgrEnv := parseEnvironMap(buildUserManagerEnv(
		userExternalInstanceConfig{
			ManagerAddr:        defaultUserManagerAddr,
			DataDir:            "/tmp/data",
			IngressControlAddr: defaultUserIngressControlAddr,
			PublicOrigin:       "http://127.0.0.1:18317",
		},
		"/tmp/token",
		0,
		map[string]string{
			"PATH":                        "/usr/bin",
			"CPAMP_BUNDLE_FLAVOR":         "full-custom",
			"CPAMP_CPA_ARTIFACT_MANIFEST": "/opt/cpamp/cpa-artifact.json",
			"CPAMP_EXT_WRITE_MODE":        "observe",
			"CPAMP_EXT_ENABLED_ACTIONS":   "",
		},
	))
	if userMgrEnv["CPAMP_BUNDLE_FLAVOR"] != "full-custom" ||
		userMgrEnv["CPAMP_CPA_ARTIFACT_MANIFEST"] != "/opt/cpamp/cpa-artifact.json" ||
		userMgrEnv["CPAMP_EXT_WRITE_MODE"] != "observe" {
		t.Fatalf("user-external manager env missing custom bundle vars: %+v", userMgrEnv)
	}
	if val, ok := userMgrEnv["CPAMP_EXT_ENABLED_ACTIONS"]; !ok || val != "" {
		t.Fatalf("user-external manager env CPAMP_EXT_ENABLED_ACTIONS = (%q, %v), want (\"\", true)", val, ok)
	}
}
