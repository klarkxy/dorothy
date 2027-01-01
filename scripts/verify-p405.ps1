#!/usr/bin/env pwsh
<#
.SYNOPSIS
Reproducible P4-05 / V4-05 build, binary packaging smoke, and daily-use acceptance runner (D152, D158).

.DESCRIPTION
1. Builds all Go packages and runs `go vet ./...`.
2. Compiles real `dorothy-desktop` and `dorothy` binaries into an isolated temporary directory
   (never committing binaries into the repo), runs an empty-dir standalone Core + CLI +
   headless desktop attach-first & exit-boundary smoke test, and verifies `--render-tabs` PNG output.
3. Runs P4-05 Core & Desktop acceptance tests (`TestP405`).
4. Runs P4-01..P4-04 and P90 workbench regression suites.
5. When `-Full` is passed, runs the full repository `go test -count=1 ./...` suite.

All real-device OS packaging/install, real ACP login, native WebView/tray/browser control,
and next-day daily use remain marked 待实测 per D158.

.EXAMPLE
./scripts/verify-p405.ps1
./scripts/verify-p405.ps1 -Full
#>
param(
    [switch]$Full,
    [switch]$KeepArtifacts
)

$ErrorActionPreference = "Stop"

function Invoke-Checked {
    param(
        [Parameter(Mandatory = $true)][string]$Exe,
        [Parameter(Mandatory = $true)][string[]]$ArgumentList,
        [string]$Description = ""
    )
    $global:LASTEXITCODE = 0
    & $Exe @ArgumentList
    if ($LASTEXITCODE -ne 0) {
        $label = if ($Description) { $Description } else { "$Exe $($ArgumentList -join ' ')" }
        throw "Command failed with exit code ${LASTEXITCODE}: $label"
    }
}

function Wait-CoreStatus {
    param(
        [string]$DorothyCLIBin,
        [string]$DataDir,
        [int]$TimeoutSeconds = 10
    )
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    while ((Get-Date) -lt $deadline) {
        $prevEAP = $ErrorActionPreference
        $ErrorActionPreference = "Continue"
        $out = & $DorothyCLIBin --data-dir $DataDir status 2>$null
        $code = $LASTEXITCODE
        $ErrorActionPreference = $prevEAP
        if ($code -eq 0 -and $out) {
            return ($out | Out-String | ConvertFrom-Json)
        }
        Start-Sleep -Milliseconds 100
    }
    throw "Timed out waiting for standalone Core status in $DataDir"
}

Write-Host "==> [1/6] Go toolchain, OS/Arch & Git revision"
Invoke-Checked -Exe "go" -ArgumentList @("version") -Description "go version"
Invoke-Checked -Exe "go" -ArgumentList @("env", "GOOS", "GOARCH") -Description "go env GOOS GOARCH"
Invoke-Checked -Exe "git" -ArgumentList @("rev-parse", "HEAD") -Description "git rev-parse HEAD"

Write-Host "==> [2/6] Building all packages & running go vet"
Invoke-Checked -Exe "go" -ArgumentList @("build", "./...") -Description "go build ./..."
Invoke-Checked -Exe "go" -ArgumentList @("vet", "./...") -Description "go vet ./..."

Write-Host "==> [3/6] Local binary packaging smoke (empty-dir standalone Core + CLI + attach-first headless + render-tabs)"
$smokeRoot = Join-Path ([System.IO.Path]::GetTempPath()) ("dorothy-p405-smoke-" + [guid]::NewGuid().ToString("N"))
$binDir = Join-Path $smokeRoot "bin"
$dataDir = Join-Path $smokeRoot "empty-data"
$renderDir = Join-Path $smokeRoot "render-tabs"
New-Item -ItemType Directory -Force -Path $binDir, $dataDir, $renderDir | Out-Null

$exeSuffix = if ($IsWindows -or $env:OS -eq "Windows_NT") { ".exe" } else { "" }
$desktopBin = Join-Path $binDir ("dorothy-desktop" + $exeSuffix)
$cliBin = Join-Path $binDir ("dorothy" + $exeSuffix)
$serveProc = $null
$stderrTask = $null
$stdoutDrainTask = $null

try {
    $buildSw = [System.Diagnostics.Stopwatch]::StartNew()
    Invoke-Checked -Exe "go" -ArgumentList @("build", "-trimpath", "-o", $desktopBin, "./cmd/dorothy-desktop") -Description "go build ./cmd/dorothy-desktop"
    Invoke-Checked -Exe "go" -ArgumentList @("build", "-trimpath", "-o", $cliBin, "./cmd/dorothy") -Description "go build ./cmd/dorothy"
    $buildSw.Stop()

    $desktopSizeMB = [math]::Round((Get-Item $desktopBin).Length / 1MB, 2)
    $cliSizeMB = [math]::Round((Get-Item $cliBin).Length / 1MB, 2)
    Write-Host ("    Built binaries in {0} ms: dorothy-desktop={1} MB, dorothy={2} MB" -f $buildSw.ElapsedMilliseconds, $desktopSizeMB, $cliSizeMB)

    # Start standalone Core from completely empty dataDir using ProcessStartInfo.ArgumentList
    # so paths containing spaces are preserved verbatim without shell/string splitting.
    $psi = [System.Diagnostics.ProcessStartInfo]::new($cliBin)
    $psi.UseShellExecute = $false
    $psi.RedirectStandardOutput = $true
    $psi.RedirectStandardError = $true
    $psi.CreateNoWindow = $true
    [void]$psi.ArgumentList.Add("--data-dir")
    [void]$psi.ArgumentList.Add($dataDir)
    [void]$psi.ArgumentList.Add("serve")

    $serveProc = [System.Diagnostics.Process]::Start($psi)
    if ($null -eq $serveProc) {
        throw "Failed to launch standalone Core process: $cliBin"
    }
    $stdoutLineTask = $serveProc.StandardOutput.ReadLineAsync()
    $stderrTask = $serveProc.StandardError.ReadToEndAsync()

    $status1 = Wait-CoreStatus -DorothyCLIBin $cliBin -DataDir $dataDir -TimeoutSeconds 10
    $instanceID1 = if ($status1.status -and $status1.status.instance_id) { $status1.status.instance_id } else { $status1.instance_id }
    if (-not $instanceID1) {
        throw ("Standalone Core returned empty instance_id: " + ($status1 | ConvertTo-Json -Compress))
    }
    Write-Host "    Standalone Core ready: instance_id=$instanceID1"

    # Extract out-of-band DOROTHY_OWNER_TOKEN from serve stdout.
    if (-not $stdoutLineTask.Wait(5000)) {
        throw "Timed out reading DOROTHY_OWNER_TOKEN from dorothy serve stdout"
    }
    $firstLine = [string]$stdoutLineTask.Result
    $stdoutDrainTask = $serveProc.StandardOutput.ReadToEndAsync()
    $ownerToken = ""
    if ($firstLine -match '^DOROTHY_OWNER_TOKEN=(.+)$') {
        $ownerToken = $Matches[1].Trim()
    }
    if (-not $ownerToken) {
        throw "Failed to capture DOROTHY_OWNER_TOKEN from dorothy serve stdout (line: $firstLine)"
    }

    # Verify owner token format and confirm secret is NOT present in ipc.json.
    $ipcRaw = Get-Content (Join-Path $dataDir "ipc.json") -Raw
    $tokenParts = $ownerToken -split '\.'
    if ($tokenParts.Count -ne 2 -or -not $tokenParts[0] -or -not $tokenParts[1]) {
        throw "Unexpected DOROTHY_OWNER_TOKEN format (expected <port>.<secret>)"
    }
    $tokenSecret = $tokenParts[1]
    if ($ipcRaw -like "*$tokenSecret*") {
        throw "Security violation: DOROTHY_OWNER_TOKEN secret leaked into ipc.json"
    }

    # Model-free CLI operations: add reminder, send owner message, check history.
    $remOut = & $cliBin --data-dir $dataDir --client-id cli-p405-smoke --request-id req-p405-rem-1 reminder add --when "+2h" --text "P4-05 binary smoke reminder"
    if ($LASTEXITCODE -ne 0) { throw "dorothy reminder add failed: $remOut" }

    $prevOwner = $env:DOROTHY_OWNER_TOKEN
    try {
        $env:DOROTHY_OWNER_TOKEN = $ownerToken
        $msgOut = & $cliBin --data-dir $dataDir --client-id cli-p405-smoke --request-id req-p405-msg-1 message --text "P4-05 binary smoke note"
        if ($LASTEXITCODE -ne 0) { throw "dorothy message failed: $msgOut" }
        $setOut = & $cliBin --data-dir $dataDir settings
        if ($LASTEXITCODE -ne 0) { throw "dorothy settings failed: $setOut" }
    } finally {
        if ($null -eq $prevOwner) { Remove-Item Env:DOROTHY_OWNER_TOKEN -ErrorAction SilentlyContinue }
        else { $env:DOROTHY_OWNER_TOKEN = $prevOwner }
    }

    # Attach dorothy-desktop --headless to the EXACT SAME running Core, request snapshot, then exit cleanly.
    $headlessOut = '{"kind":"request_snapshot"}' | & $desktopBin --data-dir $dataDir --headless
    if ($LASTEXITCODE -ne 0) { throw "dorothy-desktop --headless attach failed (exit $LASTEXITCODE)" }
    $headlessJoined = ($headlessOut | Out-String)
    if ($headlessJoined -notlike "*P4-05 binary smoke reminder*" -or $headlessJoined -notlike "*P4-05 binary smoke note*") {
        throw "dorothy-desktop --headless snapshot did not reflect standalone Core reminder/message state"
    }

    # Exit boundary: after dorothy-desktop --headless exits, standalone Core MUST still be alive with the exact same InstanceID!
    $status2 = Wait-CoreStatus -DorothyCLIBin $cliBin -DataDir $dataDir -TimeoutSeconds 5
    $instanceID2 = if ($status2.status -and $status2.status.instance_id) { $status2.status.instance_id } else { $status2.instance_id }
    if ($instanceID2 -ne $instanceID1) {
        throw "Exit boundary violated: Core instance_id changed from $instanceID1 to $instanceID2"
    }
    Write-Host "    PASS: dorothy-desktop --headless attached to same Core ($instanceID1) and detached without stopping Core"

    # Also verify --render-tabs attaches to running Core and writes 5 non-empty PNGs.
    & $desktopBin --data-dir $dataDir --render-tabs $renderDir
    if ($LASTEXITCODE -ne 0) { throw "dorothy-desktop --render-tabs failed (exit $LASTEXITCODE)" }
    foreach ($tab in @("chat", "memory", "reminders", "settings", "agents")) {
        $pngPath = Join-Path $renderDir ($tab + ".png")
        if (-not (Test-Path $pngPath) -or (Get-Item $pngPath).Length -lt 1024) {
            throw "Expected valid non-empty PNG at $pngPath"
        }
    }
    Write-Host "    PASS: dorothy-desktop --render-tabs produced 5 valid PNGs while Core remained running"

    # Cleanly stop Core via owner capability and verify ipc.json is removed.
    $prevOwner = $env:DOROTHY_OWNER_TOKEN
    try {
        $env:DOROTHY_OWNER_TOKEN = $ownerToken
        $stopOut = & $cliBin --data-dir $dataDir stop
        if ($LASTEXITCODE -ne 0) { throw "dorothy stop failed: $stopOut" }
    } finally {
        if ($null -eq $prevOwner) { Remove-Item Env:DOROTHY_OWNER_TOKEN -ErrorAction SilentlyContinue }
        else { $env:DOROTHY_OWNER_TOKEN = $prevOwner }
    }
    if (-not $serveProc.WaitForExit(8000)) {
        throw "Standalone Core did not exit cleanly within 8s after dorothy stop"
    }
    if ($serveProc.ExitCode -ne 0) {
        $serveStderr = if ($stderrTask -and $stderrTask.Wait(2000)) { $stderrTask.Result } else { "" }
        throw "Standalone Core exited with non-zero code $($serveProc.ExitCode) after dorothy stop. stderr: $serveStderr"
    }
    if (Test-Path (Join-Path $dataDir "ipc.json")) {
        throw "ipc.json was not removed after clean Core stop"
    }
    Write-Host "    PASS: clean stop removed ipc.json and exited with code $($serveProc.ExitCode)"
} finally {
    if ($serveProc) {
        if (-not $serveProc.HasExited) {
            Stop-Process -Id $serveProc.Id -Force -ErrorAction SilentlyContinue
            $serveProc.WaitForExit(3000) | Out-Null
        }
        $serveProc.Dispose()
    }
    if (-not $KeepArtifacts -and (Test-Path $smokeRoot)) {
        Remove-Item -Recurse -Force $smokeRoot -ErrorAction SilentlyContinue
    } elseif ($KeepArtifacts) {
        Write-Host "    Kept smoke artifacts at: $smokeRoot"
    }
}

Write-Host "==> [4/6] Running P4-05 / V4-05 automated Core + Desktop acceptance suites"
Invoke-Checked -Exe "go" -ArgumentList @("test", "-v", "-count=1", "-run", "TestP405", "./internal/core/...", "./internal/ui/...") -Description "go test TestP405"

Write-Host "==> [5/6] Running P4-01..P4-04 & P90 desktop workbench regression suites"
Invoke-Checked -Exe "go" -ArgumentList @("test", "-count=1", "-run", "TestP40[1-4]|TestP90", "./internal/core/...", "./internal/browser/...", "./internal/ui/...") -Description "go test P4-01..04 & P90"

if ($Full) {
    Write-Host "==> [6/6] Running FULL repository test suite (all packages)"
    Invoke-Checked -Exe "go" -ArgumentList @("test", "-count=1", "./...") -Description "go test ./..."
} else {
    Write-Host "==> [6/6] Skipped full-repo suite (pass -Full to run go test -count=1 ./...)"
}

Write-Host "==> P4-05 development-phase verification completed cleanly (real OS install / ACP login / native WebView / tray / browser / next-day daily use remain 待实测 per D158)."
