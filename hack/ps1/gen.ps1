#requires -Version 5.1
<#
.SYNOPSIS
  生成 deepcopy、CRD 和 RBAC 清单（`make manifests generate` 在 Windows 上的等价物）。

.DESCRIPTION
  kubebuilder 生成的 Makefile 依赖 bash 的 SHELL 和 ln -sf，在 Windows 上直接 make 会碎。
  这个脚本把 Makefile 里那几条 controller-gen 调用原样搬过来，并处理两个 Windows 特有的坑：

    1. controller-gen v0.22 在 Windows 上把 "./..." 当成一个必须含 Go 文件的目录，
       骨架里的 ./internal 这类只有 doc.go 的包会让它报 "no Go files"。
       解决办法：用 go list 把包展开，逐个传 paths=<dir>。
    2. 与 Makefile 不同，这里不装 bin/controller-gen，直接用系统 PATH 上的版本
       （要求 >= v0.22），避免每次都比 Makefile 里的 pin 版本不一致。

.PARAMETER Target
  manifests | generate | all（默认 all）

.PARAMETER ProjectDir
  工程根目录，默认是脚本上两级目录。

.EXAMPLE
  pwsh -File .\hack\ps1\gen.ps1
#>
[CmdletBinding()]
param(
    [ValidateSet("manifests", "generate", "all")]
    [string]$Target = "all",
    [string]$ProjectDir = ""
)

$ErrorActionPreference = "Stop"

function Write-Step([string]$m) { Write-Host ""; Write-Host "=== $m ===" -ForegroundColor Cyan }
function Write-Ok([string]$m)   { Write-Host "  [OK]   $m" -ForegroundColor Green }
function Write-Warn2([string]$m){ Write-Host "  [WARN] $m" -ForegroundColor Yellow }
function Write-Err2([string]$m) { Write-Host "  [FAIL] $m" -ForegroundColor Red }

if (-not $ProjectDir) {
    $ProjectDir = (Resolve-Path (Join-Path $PSScriptRoot "..\..")).Path
}
if (-not (Test-Path (Join-Path $ProjectDir "go.mod"))) {
    Write-Err2 "go.mod not found in $ProjectDir"
    exit 1
}

$cgCmd = Get-Command controller-gen -ErrorAction SilentlyContinue
if (-not $cgCmd) {
    Write-Err2 "controller-gen not on PATH"
    Write-Host "  仓库自带的 bin/controller-gen-v0.22.0 是 Linux 可执行文件，请在 WSL 里跑：" -ForegroundColor Yellow
    Write-Host "    cd <仓库根目录>" -ForegroundColor Yellow
    Write-Host "    ./bin/controller-gen-v0.22.0 object:headerFile=hack/boilerplate.go.txt,year=<year> paths=./..." -ForegroundColor Yellow
    Write-Host "    ./bin/controller-gen-v0.22.0 rbac:roleName=manager-role crd webhook paths=./... \\" -ForegroundColor Yellow
    Write-Host "      output:crd:artifacts:config=config/crd/bases output:rbac:artifacts:config=config/rbac" -ForegroundColor Yellow
    exit 1
}
Write-Ok "controller-gen: $($cgCmd.Source)"
Write-Ok "project: $ProjectDir"

Push-Location $ProjectDir
try {
    # controller-gen 的 Windows 坑，见脚本头注释。
    # 收集 go list 输出，再过滤成真实存在的目录。
    # 注意：这段注释里不要出现美元符号变量名。Windows PowerShell 5.1 会把它当成命令执行，
    # 结果是 go list 明明有输出，收集到的数组却是空的（脚本会报 "returned nothing"）。
    $pkgDirs = @(& go list -f "{{.Dir}}" ./...)
    $pkgDirs = @($pkgDirs | Where-Object { $_ -and (Test-Path $_) })
    if ($pkgDirs.Count -eq 0) {
        Write-Err2 "go list ./... returned nothing (is go on PATH and go.mod present?)"
        exit 1
    }
    $pathsArgs = $pkgDirs | ForEach-Object {
        $rel = $_.Substring($ProjectDir.Length).TrimStart("\", "/").Replace("\", "/")
        if ($rel -eq "") { "." } else { "./$rel" }
    }
    Write-Ok "packages: $($pkgDirs.Count)"

    if ($Target -in @("manifests", "all")) {
        Write-Step "manifests (CRD + RBAC + webhook)"
        $cgArgs = @("rbac:roleName=manager-role", "crd", "webhook") +
                  @($pathsArgs | ForEach-Object { "paths=$_" }) +
                  @("output:crd:artifacts:config=config/crd/bases", "output:rbac:artifacts:config=config/rbac")
        & controller-gen @cgArgs
        if ($LASTEXITCODE -ne 0) {
            Write-Err2 "controller-gen manifests failed"
            exit 1
        }
        $crd = Get-ChildItem "config\crd\bases" -Filter "*.yaml" -ErrorAction SilentlyContinue
        foreach ($f in $crd) {
            $kb = [math]::Round($f.Length / 1KB, 1)
            if ($kb -gt 200) {
                Write-Warn2 "CRD: $($f.Name)  ($kb KB)"
                Write-Host "         CRD 超过 200KB，说明有 corev1 结构体被展开进了 schema。" -ForegroundColor Yellow
                Write-Host "         检查 spec.template 和 status 的模板快照是不是换成了 runtime.RawExtension。" -ForegroundColor Yellow
            } else {
                Write-Ok "CRD: $($f.Name)  ($kb KB)"
            }
        }
        Write-Ok "webhook: config/webhook/manifests.yaml"
        Write-Ok "rbac:    config/rbac/role.yaml"
    }

    if ($Target -in @("generate", "all")) {
        Write-Step "generate (deepcopy)"
        $hdr = "hack\boilerplate.go.txt"
        $genArgs = @()
        if (Test-Path $hdr) {
            $year = (Get-Date).Year
            $genArgs += "object:headerFile=$hdr,year=$year"
        } else {
            $genArgs += "object"
        }
        $genArgs += @($pathsArgs | ForEach-Object { "paths=$_" })
        & controller-gen @genArgs
        if ($LASTEXITCODE -ne 0) {
            Write-Err2 "controller-gen object failed"
            exit 1
        }
        Get-ChildItem -Recurse -Filter "zz_generated*.go" |
            ForEach-Object { Write-Ok "generated: $($_.FullName.Substring($ProjectDir.Length + 1))" }
    }

    Write-Step "verify build"
    & go build ./... 2>&1 | ForEach-Object { Write-Host "    $_" }
    if ($LASTEXITCODE -eq 0) { Write-Ok "go build ./... ok" } else { Write-Err2 "go build failed"; exit 1 }
    exit 0
}
finally {
    Pop-Location
}
