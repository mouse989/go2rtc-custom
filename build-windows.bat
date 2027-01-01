@echo off
rem Build go2rtc-custom.exe. Bam dup file nay tren Windows.
cd /d "%~dp0"

where go >nul 2>nul
if errorlevel 1 goto nogo

set GOOS=windows
set GOARCH=amd64
set CGO_ENABLED=0

if not exist dist mkdir dist
if exist dist\go2rtc-custom.exe copy /y dist\go2rtc-custom.exe dist\go2rtc-custom.exe.bak >nul

echo Dang build, lan dau co the mat vai phut (can Internet de tai thu vien)...
go build -trimpath -ldflags "-s -w" -o dist\go2rtc-custom.exe .
if errorlevel 1 goto failed

echo.
echo XONG. File exe: %~dp0dist\go2rtc-custom.exe
echo De chay thu: bam dup run.bat roi mo http://localhost:1984
pause
exit /b 0

:nogo
echo CHUA CAI GO.
echo Tai va cai tai https://go.dev/dl/ (file windows-amd64.msi), sau do bam dup lai file nay.
pause
exit /b 1

:failed
echo.
echo BUILD LOI.
echo - Neu thay "Access is denied": tat go2rtc-custom dang chay roi build lai.
echo - Loi khac: chup man hinh nay gui cho Claude.
pause
exit /b 1
