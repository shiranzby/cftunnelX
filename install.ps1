# cftunnelX Windows 安装脚本
# 用法: irm https://raw.githubusercontent.com/shiranzby/cftunnelX/master/install.ps1 | iex
$ErrorActionPreference = "Stop"
$repo = "shiranzby/cftunnelX"
$installDir = "$env:LOCALAPPDATA\cftunnelX"

$arch = if ([System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture -eq [System.Runtime.InteropServices.Architecture]::Arm64) { "arm64" } else { "amd64" }
$asset = "cftunnelX_windows_$arch.zip"
$url = "https://github.com/$repo/releases/latest/download/$asset"
$checksumUrl = "https://github.com/$repo/releases/latest/download/checksums.txt"

Write-Host "正在下载 cftunnelX (windows/$arch)..."
$tmp = New-TemporaryFile | Rename-Item -NewName { $_.Name + ".zip" } -PassThru
Invoke-WebRequest -Uri $url -OutFile $tmp.FullName

try {
    $checksums = (Invoke-WebRequest -Uri $checksumUrl -TimeoutSec 15).Content -split "`n"
    $line = $checksums | Where-Object { $_ -match "\s+\*?(\./)?$([regex]::Escape($asset))\s*$" } | Select-Object -First 1
    if ($line) {
        $expected = ($line.Trim() -split "\s+")[0].ToLowerInvariant()
        $actual = (Get-FileHash -Path $tmp.FullName -Algorithm SHA256).Hash.ToLowerInvariant()
        if ($actual -ne $expected) {
            Remove-Item $tmp.FullName -Force -ErrorAction SilentlyContinue
            throw "SHA-256 校验失败（期望 $expected，实际 $actual），已中止安装"
        }
        Write-Host "SHA-256 校验通过 ($($actual.Substring(0, 12))...)"
    }
} catch [System.Net.WebException] {
    Write-Host "提示: 未获取到 checksums.txt，跳过哈希校验"
}

New-Item -ItemType Directory -Force -Path $installDir | Out-Null
Expand-Archive -Path $tmp.FullName -DestinationPath $installDir -Force
Remove-Item $tmp.FullName

# 添加到用户 PATH（持久化 + 当前会话立即生效）
$userPath = [Environment]::GetEnvironmentVariable("Path", "User")
if ([string]::IsNullOrEmpty($userPath)) { $userPath = "" }
if ($userPath -notlike "*$installDir*") {
    $newPath = if ($userPath.TrimEnd(';')) { "$userPath;$installDir" } else { $installDir }
    [Environment]::SetEnvironmentVariable("Path", $newPath, "User")
    $env:Path += ";$installDir"
    Write-Host "已添加 $installDir 到 PATH（当前会话立即生效）"
}

# 安装自检
$exe = Join-Path $installDir "cftunnelX.exe"
if (Test-Path $exe) {
    try {
        $ver = & $exe version 2>&1 | Select-Object -First 1
        Write-Host "cftunnelX 已安装到 $exe ($ver)"
    } catch {
        Write-Host "警告: cftunnelX 已复制到 $exe，但自检未通过"
    }
} else {
    Write-Host "警告: 未在 $installDir 中找到 cftunnelX.exe，请检查压缩包内容"
}

Write-Host "运行 cftunnelX quick <端口> 开始使用"
