; Compile with Inno Setup 6.3+ using an assembled, self-contained Windows payload.
; ISCC.exe /DPayloadDir=C:\path\to\payload /DInstallerOutputDir=C:\path\to\output setup.iss
; Pass /DAppVersion=0.1.0-preview.1 to override the preview version.
#ifndef PayloadDir
  #define PayloadDir "payload"
#endif
#ifndef InstallerOutputDir
  #define InstallerOutputDir "..\..\dist\windows"
#endif
#ifndef AppVersion
  #define AppVersion "0.1.4-preview"
#endif

[Setup]
AppId={{A95F923E-4E51-426F-9A96-E55D916ABEF0}
AppName=Light Agent Evolver
AppVersion={#AppVersion}
AppPublisher=Agent Evolver
DefaultDirName={localappdata}\LightAgentEvolver
DefaultGroupName=Light Agent Evolver
DisableProgramGroupPage=yes
PrivilegesRequired=lowest
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
MinVersion=10.0
UsePreviousAppDir=yes
CloseApplications=no
RestartApplications=no
UninstallDisplayName=Light Agent Evolver (Preview)
UninstallDisplayIcon={app}\light-agent-logo.ico
SetupIconFile={#PayloadDir}\light-agent-logo.ico
OutputDir={#InstallerOutputDir}
OutputBaseFilename=Light-Agent-Evolver-Windows-x64-Setup
SetupLogging=yes
WizardStyle=modern
Compression=lzma2
SolidCompression=yes

[Languages]
Name: "english"; MessagesFile: "compiler:Default.isl"
#ifdef ChineseMessages
Name: "chinesesimplified"; MessagesFile: "{#ChineseMessages}"
#endif

[CustomMessages]
english.CreateDesktopShortcut=Create a desktop shortcut
english.LaunchEvolver=Launch Light Agent Evolver
english.ReservedDirectory=This folder contains a standalone Light Agent installation. Choose a different folder for Light Agent Evolver.
#ifdef ChineseMessages
chinesesimplified.CreateDesktopShortcut=创建桌面快捷方式
chinesesimplified.LaunchEvolver=启动 Light Agent Evolver
chinesesimplified.ReservedDirectory=这个文件夹中已有独立版 Light Agent。请选择另一文件夹安装 Light Agent Evolver。
#endif

[Tasks]
Name: "desktopicon"; Description: "{cm:CreateDesktopShortcut}"; Flags: unchecked

[Files]
Source: "{#PayloadDir}\light-agent-evolver.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#PayloadDir}\*"; Excludes: "\light-agent-evolver.exe,\*.pdb"; DestDir: "{app}"; Flags: ignoreversion recursesubdirs createallsubdirs

Source: "{#PayloadDir}\light-agent-logo.ico"; DestDir: "{app}"; DestName: "light-agent-{#AppVersion}.ico"; Flags: ignoreversion

[Icons]
Name: "{group}\验证并启用文件读取重试"; Filename: "{app}\light-agent-evolver.exe"; Parameters: "--verify-file-retry"; WorkingDir: "{app}"; IconFilename: "{app}\light-agent-{#AppVersion}.ico"
Name: "{group}\Light Agent Evolver (isolated)"; Filename: "{app}\light-agent-evolver.exe"; Parameters: "--isolated"; WorkingDir: "{app}"; IconFilename: "{app}\light-agent-{#AppVersion}.ico"
Name: "{group}\Light Agent Evolver"; Filename: "{app}\light-agent-evolver.exe"; WorkingDir: "{app}"; IconFilename: "{app}\light-agent-{#AppVersion}.ico"
Name: "{autodesktop}\Light Agent Evolver"; Filename: "{app}\light-agent-evolver.exe"; WorkingDir: "{app}"; IconFilename: "{app}\light-agent-{#AppVersion}.ico"; Tasks: desktopicon

[Run]
Filename: "{app}\light-agent-evolver.exe"; WorkingDir: "{app}"; Description: "{cm:LaunchEvolver}"; Flags: nowait postinstall skipifsilent

[Code]
function PrepareToInstall(var NeedsRestart: Boolean): String;
begin
  Result := '';
  if not FileExists(ExpandConstant('{app}\light-agent-evolver.exe')) and
    (FileExists(ExpandConstant('{app}\light-agent.exe')) or
     FileExists(ExpandConstant('{app}\light-agent-desktop.exe'))) then
    Result := CustomMessage('ReservedDirectory');
end;
