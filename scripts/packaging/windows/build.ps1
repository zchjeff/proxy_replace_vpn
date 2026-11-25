param(
    [string]$Version = "0.1.0"
)

$ErrorActionPreference = "Stop"

if ($Version -notmatch '^\d+\.\d+\.\d+([.-][0-9A-Za-z.-]+)?$') {
    throw "Version 必须是语义化版本（如 0.1.0），当前: $Version"
}

$Root = (Resolve-Path (Join-Path $PSScriptRoot "..\..")).Path
Set-Location $Root
$env:CGO_ENABLED = "1"

New-Item -ItemType Directory -Force -Path (Join-Path $Root "dist") | Out-Null

$ldflags = "-s -w -H=windowsgui -X zz/internal/buildinfo.Version=$Version"
Write-Host "building GUI executable..."
& go build -trimpath -ldflags $ldflags -o (Join-Path $Root "dist\zz-gui-src.exe") ./cmd/zz-gui
if ($LASTEXITCODE -ne 0) { throw "go build 失败" }

Write-Host "embedding Windows icon/manifest..."
Push-Location (Join-Path $Root "dist")
try {
    & go run fyne.io/tools/cmd/fyne@latest package `
        --executable (Join-Path $Root "dist\zz-gui-src.exe") `
        -src (Join-Path $Root "cmd\zz-gui") `
        -name zz-gui `
        -appVersion $Version `
        -os windows
    if ($LASTEXITCODE -ne 0) { throw "fyne package 失败" }
} finally {
    Pop-Location
}

$appExe = Join-Path $Root "dist\zz-gui.exe"
if (-not (Test-Path $appExe)) {
    throw "未找到 $appExe（fyne package 输出名可能变化）"
}

$isccCandidates = @(
    (Join-Path ${env:ProgramFiles(x86)} "Inno Setup 6\ISCC.exe"),
    (Join-Path $env:ProgramFiles "Inno Setup 6\ISCC.exe")
)
$iscc = $isccCandidates | Where-Object { Test-Path $_ } | Select-Object -First 1
if (-not $iscc) {
    throw "未找到 Inno Setup 6 的 ISCC.exe，请先安装 Inno Setup 6"
}

Write-Host "building installer with $iscc"
& $iscc "/DAppVersion=$Version" (Join-Path $Root "scripts\packaging\windows\zz-gui.iss")
if ($LASTEXITCODE -ne 0) { throw "Inno Setup 编译失败" }

$setup = Join-Path $Root "dist\zz-setup-$Version.exe"
if (-not (Test-Path $setup)) { throw "未找到 $setup" }

Remove-Item (Join-Path $Root "dist\zz-gui-src.exe") -Force -ErrorAction SilentlyContinue
Write-Host "built: $setup"