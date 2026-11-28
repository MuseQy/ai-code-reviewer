# 完整离线演示：需先完成 docker compose up -d --wait。
# 仅启动/停止本脚本创建的 Go 进程，不影响其他容器或宿主机进程。
$ErrorActionPreference = 'Stop'
$projectRoot = Split-Path -Parent $PSScriptRoot
Push-Location $projectRoot
$ownedProcesses = @()
try {
    . ./scripts/demo-env.ps1
    $env:DEMO_DELAY = '0s'
    $outputDir = Join-Path $projectRoot '.verification'
    $binaryDir = Join-Path $outputDir 'bin'
    New-Item -ItemType Directory -Force -Path $binaryDir | Out-Null
    foreach ($name in @('server', 'relay', 'worker', 'fake-github', 'send-webhook')) {
        & go build -o (Join-Path $binaryDir "$name.exe") "./cmd/$name"
        if ($LASTEXITCODE -ne 0) { throw "Build failed: $name" }
    }
    & go run ./cmd/migrate up
    if ($LASTEXITCODE -ne 0) { throw 'Migration failed' }
    foreach ($name in @('fake-github', 'server', 'relay', 'worker')) {
        $startOptions = @{
            FilePath = (Join-Path $binaryDir "$name.exe")
            WorkingDirectory = $projectRoot
            WindowStyle = 'Hidden'
            PassThru = $true
            RedirectStandardOutput = (Join-Path $outputDir "$name.stdout.log")
            RedirectStandardError = (Join-Path $outputDir "$name.stderr.log")
        }
        if ($name -eq 'fake-github') { $startOptions.ArgumentList = @('-changes', 'examples/token-diff.json') }
        $ownedProcesses += Start-Process @startOptions
    }
    $ready = $false
    for ($i=0; $i -lt 50; $i++) {
        foreach ($child in $ownedProcesses) { if ($child.HasExited) { throw "Child exited: $($child.Id); see .verification logs. Check port conflicts." } }
        try {
            $null = Invoke-RestMethod 'http://127.0.0.1:8091/ready' -TimeoutSec 1
            $ready = $true
            break
        } catch { Start-Sleep -Milliseconds 200 }
    }
    if (-not $ready) { throw 'API not ready' }
    $delivery = 'smoke-' + [guid]::NewGuid().ToString()
    & (Join-Path $binaryDir 'send-webhook.exe') -delivery $delivery
    if ($LASTEXITCODE -ne 0) { throw 'First webhook failed' }
    $firstId = (Get-Content ./examples/.last-review.json -Raw | ConvertFrom-Json).id
    & (Join-Path $binaryDir 'send-webhook.exe') -delivery $delivery
    if ($LASTEXITCODE -ne 0) { throw 'Replay failed' }
    # sender 将最后收到的任务写入 examples/.last-review.json（gitignore 已排除）。
    $secondId = (Get-Content ./examples/.last-review.json -Raw | ConvertFrom-Json).id
    if ($firstId -ne $secondId) { throw 'Replay created another task' }
    $matched = Invoke-RestMethod "http://127.0.0.1:8091/reviews/$firstId" -TimeoutSec 5
    if ($null -eq $matched -or $matched.status -ne 'completed' -or $matched.calls.Count -ne 2 -or $matched.result.metadata.optimization.chunk_count -ne 2) {
        throw 'Expected one completed task with two recorded demo chunks'
    }
    if ($null -ne $matched.result.metadata.usage) { throw 'Demo must not invent provider usage' }
    $matched | ConvertTo-Json -Depth 30 | Set-Content (Join-Path $outputDir 'smoke-review.json') -Encoding utf8
    Write-Output "PASS: one task, two chunks, replay reused the task; report: .verification/smoke-review.json"
} finally {
    foreach ($child in $ownedProcesses) {
        if (-not $child.HasExited) { Stop-Process -Id $child.Id -ErrorAction SilentlyContinue }
        $child.Dispose()
    }
    Pop-Location
}
