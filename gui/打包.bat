@echo off
setlocal
cd /d "%~dp0"

rem ============================================================
rem  打包 Windows 图形版
rem    打包.bat          -> 私用包 dist\一起看-windows-v1.0.1.zip（含 server.txt，朋友解压即用）
rem    打包.bat public   -> 公开包 dist\syncwatch-windows-gui-v1.0.1.zip（不含 server.txt）
rem  内含 GUI 主程序 + mpv + WebView2 安装包，解压双击「开始一起看.bat」即可
rem ============================================================

set "VER=v1.0.1"
set "DIST=%~dp0..\dist"
set "MPV_SRC=%~dp0..\windows\mpv"
set "STAGE=%TEMP%\syncwatch-gui-pkg"

if /i "%~1"=="public" (
    set "ZIP=%DIST%\syncwatch-windows-gui-%VER%.zip"
    set "WITH_SERVER="
) else (
    set "ZIP=%DIST%\一起看-windows-%VER%.zip"
    set "WITH_SERVER=1"
)

if not exist "build\bin\gui.exe" (
    echo 未找到 build\bin\gui.exe，先编译...
    call build.bat
)
if not exist "build\bin\gui.exe" (
    echo 编译失败，无法打包
    pause
    exit /b 1
)
if not exist "%MPV_SRC%\mpv.exe" (
    echo 未找到 mpv：%MPV_SRC%\mpv.exe
    echo 请先运行 windows\fetch-mpv.ps1 下载播放内核
    pause
    exit /b 1
)

if not exist "%DIST%" mkdir "%DIST%"
if exist "%ZIP%" del /q "%ZIP%"

echo [1/3] 收集文件...
if exist "%STAGE%" rmdir /s /q "%STAGE%"
mkdir "%STAGE%"
copy /y "build\bin\gui.exe" "%STAGE%\一起看.exe" >nul
copy /y "开始一起看.bat" "%STAGE%" >nul
copy /y "使用说明.txt" "%STAGE%" >nul
if defined WITH_SERVER if exist "server.txt" copy /y "server.txt" "%STAGE%" >nul
xcopy "%MPV_SRC%" "%STAGE%\mpv\" /E /I /Y /Q >nul
if not exist "工具\MicrosoftEdgeWebview2Setup.exe" (
    echo 提示：未找到 工具\MicrosoftEdgeWebview2Setup.exe
    echo       请先运行 工具\fetch-webview2.ps1 下载（约 2MB），
    echo       否则朋友机器缺 WebView2 时无法自动安装。本包仍然生成。
)

if exist "工具" xcopy "工具" "%STAGE%\工具\" /E /I /Y /Q >nul

echo [2/3] 压缩（含 mpv，约 55MB，需要十几秒）...
powershell -NoProfile -Command "Compress-Archive -Path '%STAGE%\*' -DestinationPath '%ZIP%' -Force"
if errorlevel 1 (
    echo 压缩失败
    pause
    exit /b 1
)
rmdir /s /q "%STAGE%"

echo [3/3] 完成
echo.
for %%f in ("%ZIP%") do echo 打包完成：%%~ff  (%%~zf 字节)
echo.
echo 私用包带 server.txt，朋友解压即用；公开包不含地址，首次要手填。
echo.
pause
