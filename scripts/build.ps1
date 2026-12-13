# 组装 UnionStudioNode：内核 + router 插件 → dist/
#
# 组装逻辑在 cmd/assemble（Go）：版本注入、插件构建、目录拼装、配置生成
# 都在那里做完，这个脚本只负责传参，不再维护第二份编译命令。
#
# 用法: pwsh -File scripts/build.ps1 [-OutDir dist] [-Run]
[CmdletBinding()]
param(
    [string]$OutDir = "dist",
    [switch]$Run
)

$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
Push-Location $root
try {
    $assembleArgs = @("run", "./cmd/assemble", "-out", $OutDir)
    if ($Run) { $assembleArgs += "-run" }
    & go @assembleArgs
    if ($LASTEXITCODE -ne 0) { throw "组装失败（exit $LASTEXITCODE）" }
}
finally {
    Pop-Location
}