param(
    [string]$CPARepo = "",
    [string]$CPAMPRepo = ""
)

$ErrorActionPreference = "Stop"

if ([string]::IsNullOrWhiteSpace($CPAMPRepo)) {
    $CPAMPRepo = (Resolve-Path (Join-Path $PSScriptRoot "..\..")).Path
}
if ([string]::IsNullOrWhiteSpace($CPARepo)) {
    $CPARepo = Join-Path (Split-Path $CPAMPRepo -Parent) "CLIProxyAPI"
}

Write-Host "=== 1. Building Stage 3 CPA binary into isolated temp dir ==="
$tmpDir = Join-Path ([System.IO.Path]::GetTempPath()) ("cpa-contract-" + [guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Path $tmpDir | Out-Null
try {
    $cpaBin = Join-Path $tmpDir "cli-proxy-api.exe"
    if (-not $IsWindows) {
        $cpaBin = Join-Path $tmpDir "cli-proxy-api"
    }
    Push-Location $CPARepo
    try {
        & go build -o $cpaBin ./cmd/server
        if ($LASTEXITCODE -ne 0) { throw "CPA go build failed" }
    } finally {
        Pop-Location
    }

    Write-Host "=== 2. Running standalone cross-repo HTTP contract suite (live Stage 3 CPA) ==="
    $env:CPA_BINARY = $cpaBin
    Push-Location (Join-Path $CPAMPRepo "tests/cpa-extension-contract")
    try {
        & go test -v -count=1 ./...
        if ($LASTEXITCODE -ne 0) { throw "Standalone contract suite failed" }
    } finally {
        Remove-Item Env:CPA_BINARY -ErrorAction SilentlyContinue
        Pop-Location
    }

    Write-Host "=== 3. Running Stage 3 CPA contract & V31 redisqueue tests ==="
    Push-Location $CPARepo
    try {
        & go test -count=1 ./internal/extcontract/... ./internal/routingoverride/... ./internal/providergroup/... ./internal/extquota/... ./internal/redisqueue/...
        if ($LASTEXITCODE -ne 0) { throw "Stage 3 CPA package tests failed" }
        & go test -count=1 -run "TestWave1|TestDiagnostic|TestWave3OAuth|TestGetCoverage" ./internal/api/handlers/management/...
        if ($LASTEXITCODE -ne 0) { throw "Stage 3 CPA management handler tests failed" }
    } finally {
        Pop-Location
    }

    Write-Host "=== 4. Running Stage 4 Manager contract & V31 tests ==="
    Push-Location (Join-Path $CPAMPRepo "apps/manager-server")
    try {
        & go test -count=1 ./internal/service/cpaext/... ./internal/service/providerquota/... ./internal/service/codexprobe/... ./internal/service/codexactivation/... ./internal/repository/extcodex/... ./internal/repository/extquota/... ./internal/repository/freshstore/... ./internal/collector/...
        if ($LASTEXITCODE -ne 0) { throw "Stage 4 Manager package tests failed" }
        & go test -count=1 -run "TestHandleUsageEventsIgnoresActivationAndProbe429ZeroAutoDisable" ./internal/worker/...
        if ($LASTEXITCODE -ne 0) { throw "Stage 4 Manager V31 worker test failed" }
    } finally {
        Pop-Location
    }

    Write-Host "=== ALL DUAL-REPO EXTENSION CONTRACT CHECKS PASSED ==="
} finally {
    if (Test-Path $tmpDir) {
        Remove-Item -Recurse -Force $tmpDir -ErrorAction SilentlyContinue
    }
}
