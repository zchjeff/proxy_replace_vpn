param(
    [string]$Version = "",
    [int]$Build = 0,
    [string]$Server = "",
    [string]$Pin = "",
    [string]$UpdateUrl = "",
    [string]$UpdateRepo = "",
    [string]$UpdateMirror = "",
    [switch]$ExeOnly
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

# 本脚本位于 scripts/packaging/windows/，仓库根在上溯三级。
$Root = (Resolve-Path (Join-Path $PSScriptRoot "..\..\..")).Path
$SrcDir = Join-Path $Root "cmd\zz-gui"
$DistDir = Join-Path $Root "dist"
Set-Location $Root
$env:CGO_ENABLED = "1"

if (-not (Test-Path (Join-Path $SrcDir "main.go"))) {
    throw "未找到 $SrcDir\main.go（仓库根识别错误）"
}

# fyne 生成 Windows 版本资源时要求纯数字点分版本（如 1.2.3）；预发布/研发版号取数字前缀。
$FyneVersion = ($Version -split '[-+]')[0]
if ($FyneVersion -notmatch '^\d+(\.\d+){0,3}$') { $FyneVersion = '0.0.0' }

New-Item -ItemType Directory -Force -Path $DistDir | Out-Null

# 先装打包工具（此时 GOFLAGS 必须干净，否则 -ldflags 会作用到工具自身）。
# 固定 v1.7.5：v1.7.4 及更早的 Windows 打包在“写入资源后重新 go build”前会 os.Unsetenv("GOFLAGS")，
# 导致第二次构建丢掉 -X 版本注入（exe 停在上一次的 flags）；v1.7.5 改为复制 env，才两轮都保留。
Write-Host "installing fyne packaging tool..."
$env:GOFLAGS = ""
& go install fyne.io/tools/cmd/fyne@v1.7.5
if ($LASTEXITCODE -ne 0) { throw "fyne 工具安装失败" }
$gobin = & go env GOBIN
if ([string]::IsNullOrWhiteSpace($gobin)) { $gobin = Join-Path (& go env GOPATH) "bin" }
$fyne = Join-Path $gobin "fyne.exe"
if (-not (Test-Path $fyne)) { throw "未找到 $fyne" }

# `fyne package -os windows` 会自己 go build（把图标/清单编译进 fyne.syso），
# 所以 -X 注入只能通过 GOFLAGS 传下去；fyne 解析 GOFLAGS 时按空格切分，
# 这里一律用 `-X=` 形式避免值被切开。
$goflags = @(
    "-ldflags=-s",
    "-ldflags=-w",
    "-ldflags=-X=zz/internal/buildinfo.Version=$Version",
    "-ldflags=-X=zz/internal/clientconfig.DefaultServerAddr=$Server",
    "-ldflags=-X=zz/internal/clientconfig.DefaultServerPin=$Pin",
    "-ldflags=-X=zz/internal/clientconfig.DefaultUpdateURL=$UpdateUrl",
    "-ldflags=-X=zz/internal/clientconfig.DefaultUpdateGitHubRepo=$UpdateRepo",
    "-ldflags=-X=zz/internal/clientconfig.DefaultUpdateMirror=$UpdateMirror"
)
$env:GOFLAGS = $goflags -join " "

# fyne 会在 -src 目录里重新构建并输出成 <name>.exe（成品图标/清单已编进 fyne.syso）。
$AppName = "ZZ 客户端"
Write-Host "building GUI executable..."
# fyne 打包结束会把 FyneApp.toml 的 Build+1 并重写（丢注释），这里按字节备份/还原，避免污染工作区。
$fyneToml = Join-Path $SrcDir "FyneApp.toml"
$fyneTomlBytes = $null
if (Test-Path $fyneToml) { $fyneTomlBytes = [IO.File]::ReadAllBytes($fyneToml) }
try {
    & $fyne package `
        -src $SrcDir `
        -name $AppName `
        -appVersion $FyneVersion `
        -appBuild $Build `
        -appID "io.zz.desktop" `
        -os windows
    if ($LASTEXITCODE -ne 0) { throw "fyne package 失败" }
} finally {
    if ($null -ne $fyneTomlBytes) { [IO.File]::WriteAllBytes($fyneToml, $fyneTomlBytes) }
}

$packaged = Join-Path $SrcDir "$AppName.exe"
if (-not (Test-Path $packaged)) {
    $found = (Get-ChildItem -Path $SrcDir -Filter "*.exe" -File -ErrorAction SilentlyContinue |
        ForEach-Object Name) -join ", "
    throw "fyne package 未生成 $packaged；$SrcDir 现有 exe: [$found]"
}

$appExe = Join-Path $DistDir "zz-gui.exe"
Move-Item -Force -Path $packaged -Destination $appExe
Write-Host "GUI executable: $appExe"

# fyne 打包时会重新 go build，-X 只能靠 GOFLAGS 下发。
# 二进制里记录的 -ldflags 能证明注入生效（版本号字符串本身在 fyne 元数据里也有，不能作为依据）。
$buildInfo = & go version -m $appExe
if ($LASTEXITCODE -ne 0) { throw "go version -m 读取 $appExe 失败" }
if (-not (($buildInfo -join "`n") -like "*zz/internal/buildinfo.Version=$Version*")) {
    throw "zz-gui.exe 未记录版本注入（期望 -X zz/internal/buildinfo.Version=$Version）：`n$($buildInfo -join "`n")"
}

# -ExeOnly 供 `make build-gui` 使用：只要单文件 exe，不出安装包。
if ($ExeOnly) { return }

$isccCandidates = @()
foreach ($base in @(${env:ProgramFiles(x86)}, $env:ProgramFiles)) {
    if (-not [string]::IsNullOrWhiteSpace($base)) {
        $isccCandidates += (Join-Path $base "Inno Setup 6\ISCC.exe")
    }
}
$iscc = $isccCandidates | Where-Object { Test-Path $_ } | Select-Object -First 1
if (-not $iscc) {
    throw "未找到 Inno Setup 6 的 ISCC.exe，请先安装 Inno Setup 6"
}

Write-Host "building installer with $iscc"
& $iscc "/DAppVersion=$Version" (Join-Path $Root "scripts\packaging\windows\zz-gui.iss")
if ($LASTEXITCODE -ne 0) { throw "Inno Setup 编译失败" }

$setup = Join-Path $DistDir "zz-setup-$Version.exe"
if (-not (Test-Path $setup)) { throw "未找到 $setup" }

Write-Host "built: $setup"