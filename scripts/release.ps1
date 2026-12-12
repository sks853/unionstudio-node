# 打发布包：Windows/amd64 主包，可选交叉编译 linux/amd64。
# 用法: pwsh -File scripts/release.ps1 [-Linux]
param(
    [switch]$Linux
)

$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
Push-Location $root
try {
    $version = (Get-Content VERSION -Raw).Trim()
    $dist = "dist/v$version"
    New-Item -ItemType Directory -Force -Path $dist | Out-Null

    & pwsh -File scripts/build.ps1 -OutDir "$dist/windows-amd64"
    Copy-Item config.example.json, CHANGELOG.md -Destination "$dist/windows-amd64"
    Compress-Archive -Path "$dist/windows-amd64/*" -DestinationPath "$dist/unionstudionode-v$version-windows-amd64.zip" -Force

    if ($Linux) {
        $commit = if (Test-Path .git) { git rev-parse --short HEAD } else { "none" }
        $ldflags = "-s -w -X main.version=$version -X main.commit=$commit"
        $env:GOOS = "linux"; $env:GOARCH = "amd64"
        New-Item -ItemType Directory -Force -Path "$dist/linux-amd64" | Out-Null
        go build -trimpath -ldflags $ldflags -o "$dist/linux-amd64/unionstudionode" ./cmd/unionstudionode
        Copy-Item config.example.json, CHANGELOG.md -Destination "$dist/linux-amd64"
        Compress-Archive -Path "$dist/linux-amd64/*" -DestinationPath "$dist/unionstudionode-v$version-linux-amd64.zip" -Force
    }

    Write-Host "发布包已生成于 $dist"
}
finally {
    Pop-Location
}
