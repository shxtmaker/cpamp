# CPA Extension Contract Suite

Cross-repo HTTP codec and wire contract verification suite for CLIProxyAPI (Stage 3) and CPAMP Manager (Stage 4), covering Section 2.2 of the dual-repo repair plan and acceptance matrix cases V08–V29 and V31.

## Design Rules
- Standalone Go module using only the Go standard library: neither repository imports the other's Go `internal/` packages.
- Synthetic credentials only, isolated temp config/SQLite directories, local loopback listeners, deterministic assertions, zero fragile `time.Sleep`.
- When `CPA_BINARY` points at a compiled Stage 3 `cli-proxy-api` executable, `TestLiveStage3CPAContract` boots it in an isolated temp directory with `require-extension-guard: true` and verifies live HTTP wire behavior end-to-end.

## Usage
```powershell
pwsh ./tests/cpa-extension-contract/run_contract_suite.ps1
```
