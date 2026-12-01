param(
    [string]$Version = "",
    [int]$Build = 0
)

$ErrorActionPreference = "Stop"

if ([string]::IsNullOrWhiteSpace($Version)) {
    throw "必须传入 -Version(来自 git tag,如 1.2.3)"
}
if ($Version -notmatch '^\d+\.\d+\.\d+([.-][0-9A-Za-z.-]+)?$') {
    throw "Version 必须是语义化版本（如 1.2.3），当前: $Version"
}
if ($Build -le 0) {
    try { $Build = [int](git rev-list --count HEAD 2>$null) } catch { $Build = 0 }
    if ($Build -le 0) { $Build = 1 }
}

$Root = (Resolve-Path (Join-Path $PSScriptRoot "..\..")).Path
Set-Location $Root
$env:CGO_ENABLED = "1"

# fyne 生成 Windows 版本资源时要求纯数字点分版本（如 1.2.3）；预发布/研发版号取数字前缀。
$FyneVersion = ($Version -split '[-+]')[0]
if ($FyneVersion -notmatch '^\d+(\.\d+){0,3}$') { $FyneVersion = '0.0.0' }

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
        -appVersion $FyneVersion `
        -appBuild $Build `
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