#!/usr/bin/env pwsh
<#
.SYNOPSIS
Reproducible P3-06 / V3-06 local multi-task ADE development-phase acceptance runner (D145-D148, D158).

.DESCRIPTION
Runs build, static checks, P3-01..P3-06 multi-task ADE verification suites, and
(when -Full is passed) full-repository Go regression tests in isolated temp directories.
Uses only protocol-shaped mock ACP drivers, temporary Git repositories, and replayable faults
(real ACP login, real desktop close/reopen, and real hardware concurrency remain marked 待实测 per D158).

.EXAMPLE
./scripts/verify-p306.ps1
./scripts/verify-p306.ps1 -Full
#>
param(
    [switch]$Full
)

$ErrorActionPreference = "Stop"

Write-Host "==> [1/4] Go toolchain & Git revision"
go version
git rev-parse HEAD

Write-Host "==> [2/4] Building all packages & running go vet"
go build ./...
go vet ./...

Write-Host "==> [3/4] Running P3-06 / V3-06 integrated acceptance tests (Core + UI Kanban)"
go test -v -count=1 -run "TestP306" ./internal/core/... ./internal/ui/...

Write-Host "==> [4/4] Running P3-01..P3-05 regression suites"
go test -count=1 -run "TestP30[1-5]" ./internal/core/... ./internal/ui/...

if ($Full) {
    Write-Host "==> [Full] Running full repository test suite (all packages)"
    go test -count=1 ./...
}

Write-Host "==> P3-06 development-phase verification completed cleanly (real ACP / desktop / hardware checks remain 待实测 per D158)."
