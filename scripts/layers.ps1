# 检查内部包的单向依赖规则，定义见 scripts/layers.txt。
$ErrorActionPreference = 'Stop'
Push-Location (Split-Path -Parent $PSScriptRoot)
try {
    $module = (go list -m).Trim()
    $prefix = "$module/"
    $limited = @{}
    $allowed = @{}
    foreach ($line in Get-Content -LiteralPath 'scripts/layers.txt') {
        $trimmed = $line.Trim()
        if (-not $trimmed -or $trimmed.StartsWith('#')) { continue }
        $parts = $trimmed -split '\s+'
        $name = $parts[0].TrimEnd(':')
        $limited[$name] = $true
        $allowed[$name] = @{}
        for ($i = 1; $i -lt $parts.Length; $i++) {
            $allowed[$name][$parts[$i]] = $true
        }
    }
    $seen = @{}
    $failed = $false
    $rows = go list -f '{{.ImportPath}} {{join .Imports " "}}' ./...
    foreach ($row in $rows) {
        $parts = $row.Trim() -split '\s+'
        if ($parts.Length -eq 0) { continue }
        $name = $parts[0]
        if ($name.StartsWith($prefix)) {
            $name = $name.Substring($prefix.Length)
        }
        $seen[$name] = $true
        if (-not $limited.ContainsKey($name)) { continue }
        for ($i = 1; $i -lt $parts.Length; $i++) {
            $imp = $parts[$i]
            if (-not $imp.StartsWith($prefix)) { continue }
            $dep = $imp.Substring($prefix.Length)
            if (-not $allowed[$name].ContainsKey($dep)) {
                Write-Error "$name 不能引用 $dep，规则见 scripts/layers.txt"
                $failed = $true
            }
        }
    }
    foreach ($name in $limited.Keys) {
        if (-not $seen.ContainsKey($name)) {
            Write-Error "scripts/layers.txt 中的 $name 不存在"
            $failed = $true
        }
    }
    if ($failed) { exit 1 }
    Write-Host "layers check passed ($($limited.Count) internal packages verified)."
} finally {
    Pop-Location
}
