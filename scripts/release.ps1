# 打发布包：Windows/amd64 产品目录（内核 + 插件 + 配置）压成一个 zip。
#
# 发布物就是 cmd/assemble 的产物，打包前先完整组装一次，避免「包里的 exe
# 与插件不是同一次构建」。
#
# 用法: pwsh -File scripts/release.ps1
param()

$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
Push-Location $root
try {
    $version = (Get-Content VERSION -Raw).Trim()
    $stage = "dist/windows-amd64"

    & pwsh -File scripts/build.ps1 -OutDir $stage
    Copy-Item CHANGELOG.md -Destination $stage
    $zip = "dist/unionstudionode-v$version-windows-amd64.zip"
    Compress-Archive -Path "$stage/*" -DestinationPath $zip -Force
    Write-Host "发布包已生成：$zip"
}
finally {
    Pop-Location
}