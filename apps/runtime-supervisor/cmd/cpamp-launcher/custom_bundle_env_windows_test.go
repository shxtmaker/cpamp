//go:build windows

package main

import (
	"strings"
	"testing"
	"time"
)

func TestWindowsLauncherPassesThroughCustomBundleAndExtensionEnvVars(t *testing.T) {
	cfg := windowsSupervisorConfig{
		Paths: nativePathsAndAddrs{
			HomeDir:            `C:\cpamp`,
			DataDir:            `C:\cpamp\data`,
			RunDir:             `C:\cpamp\run`,
			TokenFile:          `C:\cpamp\run\runtime.token`,
			JournalPath:        `C:\cpamp\data\runtime\supervisor\operations.sqlite`,
			RuntimeAddr:        DefaultRuntimeAddr,
			RuntimeCPAAddr:     DefaultRuntimeCPAAddr,
			ManagerAddr:        DefaultManagerAddr,
			IngressPublicAddr:  DefaultIngressPublicAddr,
			IngressControlAddr: DefaultIngressAdminAddr,
		},
		Bins: windowsNativeBinaries{
			CPA:         `C:\cpamp\bin\cli-proxy-api.exe`,
			CPAManifest: `C:\cpamp\share\cpamp\runtime\cpa-artifact.json`,
		},
		RuntimeToken: strings.Repeat("c", 64),
		EnvMap: map[string]string{
			"SystemRoot":                `C:\Windows`,
			"CPAMP_BUNDLE_FLAVOR":       "full-custom",
			"CPAMP_EXT_WRITE_MODE":      "observe",
			"CPAMP_EXT_ENABLED_ACTIONS": "quota_auto",
		},
		Timings: TimingConfig{DrainTimeout: 10 * time.Second},
	}

	supEnv := envSliceToMapForTest(buildWindowsSupervisorEnv(cfg))
	if supEnv["CPAMP_BUNDLE_FLAVOR"] != "full-custom" {
		t.Fatalf("windows supervisor env CPAMP_BUNDLE_FLAVOR = %q, want full-custom", supEnv["CPAMP_BUNDLE_FLAVOR"])
	}
	if supEnv["CPAMP_CPA_ARTIFACT_MANIFEST"] != cfg.Bins.CPAManifest {
		t.Fatalf("windows supervisor env CPAMP_CPA_ARTIFACT_MANIFEST = %q, want %q", supEnv["CPAMP_CPA_ARTIFACT_MANIFEST"], cfg.Bins.CPAManifest)
	}

	mgrEnv := envSliceToMapForTest(buildWindowsManagerEnv(cfg))
	for key, want := range map[string]string{
		"CPAMP_BUNDLE_FLAVOR":         "full-custom",
		"CPAMP_CPA_ARTIFACT_MANIFEST": cfg.Bins.CPAManifest,
		"CPAMP_EXT_WRITE_MODE":        "observe",
		"CPAMP_EXT_ENABLED_ACTIONS":   "quota_auto",
	} {
		if got := mgrEnv[key]; got != want {
			t.Fatalf("windows manager env %s = %q, want %q", key, got, want)
		}
	}
}
