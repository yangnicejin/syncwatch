@echo off
cd /d "%~dp0"
setlocal

rem ============================================================
rem  一起看 · SyncWatch 启动器
rem  先检查界面依赖 WebView2 运行时；缺失时自动安装（需管理员确认）
rem ============================================================

set "WV2KEY1=HKLM\SOFTWARE\WOW6432Node\Microsoft\EdgeUpdate\Clients\{F01C6C8B-6E24-4B0F-8C4F-5B0E5F0B3C1E}"
set "WV2KEY2=HKLM\SOFTWARE\Microsoft\EdgeUpdate\Clients\{F01C6C8B-6E24-4B0F-8C4F-5B0E5F0B3C1E}"
set "WV2KEY3=HKCU\Software\Microsoft\EdgeUpdate\Clients\{F01C6C8B-6E24-4B0F-8C4F-5B0E5F0B3C1E}"
set "WV2SETUP=%~dp0工具\MicrosoftEdgeWebview2Setup.exe"

reg query "%WV2KEY1%" /v pv >nul 2>&1 && goto run
reg query "%WV2KEY2%" /v pv >nul 2>&1 && goto run
reg query "%WV2KEY3%" /v pv >nul 2>&1 && goto run

echo.
echo  [!] 这台电脑缺少「WebView2 运行时」，界面无法显示。
echo      （Win10/11 装了 Edge 一般都有；精简系统或刚装完系统才会缺）
echo.
if exist "%WV2SETUP%" (
    echo  正在为你安装，约 1 分钟，如弹出管理员确认请点「是」...
    start /wait "" "%WV2SETUP%" /silent /install
    echo  安装结束。若窗口仍未打开，请重新双击「开始一起看.bat」。
    echo.
) else (
    echo  安装包内未找到 工具\MicrosoftEdgeWebview2Setup.exe。
    echo  请到微软官网下载「Evergreen Bootstrapper」安装后重试：
    echo  https://go.microsoft.com/fwlink/p/?LinkId=2124703
    echo.
    pause
    exit /b 1
)

:run
start "" "一起看.exe"
