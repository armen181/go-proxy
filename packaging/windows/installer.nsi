; GoProxy NSIS installer script.
; Used by build-windows.ps1 when `makensis` is available. Build with:
;   makensis /DRELEASEDIR=app\build\windows\x64\runner\Release installer.nsi
; Per ARCHITECTURE.md §10: Windows autostart is a HKCU Run key
; (launch_at_startup); we add an optional one here.

!define APP_NAME "GoProxy"
!define APP_EXE "goproxy_app.exe"
; Passed by build-windows.ps1 from the VERSION file (/DAPP_VERSION=...).
!ifndef APP_VERSION
  !define APP_VERSION "1.0.0"
!endif
!ifndef RELEASEDIR
  !define RELEASEDIR "..\..\app\build\windows\x64\runner\Release"
!endif

Name "${APP_NAME}"
OutFile "GoProxy-Setup-${APP_VERSION}.exe"
InstallDir "$LOCALAPPDATA\GoProxy"
RequestExecutionLevel user
Unicode true

; Pages
Page directory
Page instfiles
UninstPage uninstConfirm
UninstPage instfiles

; Sections
Section "Install"
  SetOutPath "$INSTDIR"
  File /r "${RELEASEDIR}\*.*"

  ; Start-menu shortcut
  CreateDirectory "$SMPROGRAMS\${APP_NAME}"
  CreateShortcut "$SMPROGRAMS\${APP_NAME}\${APP_NAME}.lnk" "$INSTDIR\${APP_EXE}"

  ; HKCU autostart (ARCHITECTURE.md §10)
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Run" \
    "${APP_NAME}" '"$INSTDIR\${APP_EXE}"'

  ; Uninstaller
  WriteUninstaller "$INSTDIR\Uninstall.exe"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\${APP_NAME}" \
    "DisplayName" "${APP_NAME}"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\${APP_NAME}" \
    "UninstallString" '"$INSTDIR\Uninstall.exe"'
SectionEnd

Section "Uninstall"
  DeleteRegKey HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\${APP_NAME}"
  DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "${APP_NAME}"
  Delete "$SMPROGRAMS\${APP_NAME}\${APP_NAME}.lnk"
  RMDir "$SMPROGRAMS\${APP_NAME}"
  RMDir /r "$INSTDIR"
SectionEnd
