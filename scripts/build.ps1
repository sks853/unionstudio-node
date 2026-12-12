# 读取 VERSION 并把版本、提交号、构建时间注入二进制。
# 用法: pwsh -File scripts/build.ps1 [-OutDir <目录>]
param(
    [string]$OutDir = "bin"
)

$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
Push-Location $root
try {
    $version = (Get-Content VERSION -Raw).Trim()
    $commit = "none"
    if (Test-Path .git) { $commit = (git rev-parse --short HEAD 2>$null) }
    if (-not $commit) { $commit = "none" }
    $buildTime = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")

    $ldflags = "-s -w -X main.version=$version -X main.commit=$commit -X main.buildTime=$buildTime"
    Write-Host "构建 unionstudionode $version ($commit)"

    New-Item -ItemType Directory -Force -Path $OutDir | Out-Null
    go build -trimpath -ldflags $ldflags -o "$OutDir/unionstudionode.exe" ./cmd/unionstudionode
    if ($LASTEXITCODE -ne 0) { throw "go build 失败" }

    $size = [math]::Round((Get-Item "$OutDir/unionstudionode.exe").Length / 1MB, 2)
    Write-Host "完成: $OutDir/unionstudionode.exe  ($size MB)"
}
finally {
    Pop-Location
}
