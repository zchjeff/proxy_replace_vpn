; ZZ Windows 安装包（Inno Setup 6）
; 由 scripts/packaging/windows/build.ps1 调用：
;   ISCC.exe /DAppVersion=1.2.3 zz-gui.iss

#ifndef AppVersion
  #define AppVersion "0.0.0"
#endif

#define AppName "ZZ 客户端"
#define AppPublisher "ZZ"
#define AppExe "zz-gui.exe"
#define AppId "{{9F2F7F0C-6E2B-4C1A-9D3F-4B7A8C1D2E3F}"
; 本脚本在 scripts\packaging\windows\，仓库根在上溯三级（相对本 .iss 所在目录）。
#define RepoRoot "..\..\.."

[Setup]
AppId={#AppId}
AppName={#AppName}
AppVersion={#AppVersion}
AppVerName={#AppName} {#AppVersion}
AppPublisher={#AppPublisher}
DefaultDirName={autopf}\ZZ
DefaultGroupName={#AppName}
DisableProgramGroupPage=yes
OutputDir={#RepoRoot}\dist
OutputBaseFilename=zz-setup-{#AppVersion}
SetupIconFile={#RepoRoot}\cmd\zz-gui\Icon.ico
UninstallDisplayIcon={app}\{#AppExe}
UninstallDisplayName={#AppName}
Compression=lzma2
SolidCompression=yes
WizardStyle=modern
PrivilegesRequired=admin
ArchitecturesAllowed=x64
ArchitecturesInstallIn64BitMode=x64
MinVersion=10.0.17763
CloseApplications=yes
RestartApplications=no
SetupLogging=yes

[Languages]
Name: "english"; MessagesFile: "compiler:Default.isl"

[Tasks]
Name: "desktopicon"; Description: "创建桌面快捷方式"; GroupDescription: "附加任务:"; Flags: unchecked

[Files]
Source: "{#RepoRoot}\dist\zz-gui.exe"; DestDir: "{app}"; DestName: "{#AppExe}"; Flags: ignoreversion

[Icons]
Name: "{autoprograms}\{#AppName}"; Filename: "{app}\{#AppExe}"
Name: "{autodesktop}\{#AppName}"; Filename: "{app}\{#AppExe}"; Tasks: desktopicon

[Run]
Filename: "{app}\{#AppExe}"; Description: "启动 {#AppName}"; Flags: nowait postinstall skipifsilent