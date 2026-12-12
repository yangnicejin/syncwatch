# 下载微软官方 WebView2 Evergreen Bootstrapper 到本目录（约 2 MB）
# 用途：打包 Windows 图形版时一并带上，供目标机器缺 WebView2 运行时安装用。
# 该 exe 被 .gitignore 的 *.exe 排除，不入库；换机器构建时先跑一次本脚本。

$ErrorActionPreference = 'Stop'
$dst = Join-Path $PSScriptRoot 'MicrosoftEdgeWebview2Setup.exe'
if (Test-Path $dst) {
    Write-Host "已存在：$dst"
    exit 0
}

$url = 'https://go.microsoft.com/fwlink/p/?LinkId=2124703'
Write-Host "下载中：$url"
Invoke-WebRequest -Uri $url -OutFile $dst -UseBasicParsing -TimeoutSec 120
$item = Get-Item $dst
Write-Host ("已下载：{0}  ({1:N0} 字节，版本 {2})" -f $item.FullName, $item.Length, $item.VersionInfo.ProductVersion)
