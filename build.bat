@echo off
rem Builds "Rivals Skin Changer.exe" next to this file. Needs Go 1.24 or newer (https://go.dev/dl/).
cd /d "%~dp0"
go mod tidy || goto :fail
set CGO_ENABLED=0
go build -trimpath -ldflags "-H windowsgui -s -w" -o "Rivals Skin Changer.exe" . || goto :fail
echo Built "Rivals Skin Changer.exe"
pause
exit /b 0
:fail
echo The build failed: see the messages above.
pause
exit /b 1
