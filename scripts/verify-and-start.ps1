# Run this file from a PowerShell terminal with Docker Desktop access.
[CmdletBinding()]
param()
$ErrorActionPreference = 'Stop'
$project = Split-Path -Parent $PSScriptRoot
$base = 'http://127.0.0.1:8091'
$compose = @('compose', '--project-name', 'ai-code-reviewer', '--file', (Join-Path $project 'compose.yaml'))
$children = [Collections.Generic.List[Diagnostics.Process]]::new()
$run = Join-Path $project ('.verification/run-' + [Guid]::NewGuid().ToString('N'))
$previousEncoding = [Console]::OutputEncoding

function Assert-Exit([string]$operation) {
    if ($LASTEXITCODE -ne 0) { throw "$operation failed (exit $LASTEXITCODE)." }
}
function Assert-Alive {
    foreach ($child in $children) {
        if ($child.HasExited) { throw "Demo process $($child.Id) exited. See logs in $run." }
    }
}

Push-Location $project
try {
    [Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
    . ./scripts/test-env.ps1
    New-Item -ItemType Directory -Path $run | Out-Null
    Write-Host "Verification output: $run"
    & docker @compose up -d --wait
    Assert-Exit 'Docker Compose startup'
    $hasTestDB = & docker @compose exec -T postgres psql -U review -d ai_code_reviewer -Atc "SELECT 1 FROM pg_database WHERE datname='ai_code_reviewer_test'"
    Assert-Exit 'Test database lookup'
    if ($hasTestDB -ne '1') {
        & docker @compose exec -T postgres createdb -U review ai_code_reviewer_test
        Assert-Exit 'Create test database'
    }

    $testResults = [Collections.Generic.List[object]]::new()
    Write-Host 'Running all Go packages with PostgreSQL, RabbitMQ and Redis...'
    & go test -count=1 -json ./... | ForEach-Object {
        $ev = $_ | ConvertFrom-Json
        if ($ev.Action -in @('pass', 'fail', 'skip')) {
            $testResults.Add(($ev | Select-Object Package,Test,Action,Elapsed))
            if ($ev.Action -eq 'fail') { Write-Host "FAIL $($ev.Package) $($ev.Test)" }
        }
    }
    $testExit = $LASTEXITCODE
    $testResults | ConvertTo-Json -Depth 3 | Set-Content (Join-Path $run 'test-results.json') -Encoding utf8
    $passed = @($testResults | Where-Object { $_.Test -and $_.Action -eq 'pass' })
    $skipped = @($testResults | Where-Object { $_.Test -and $_.Action -eq 'skip' })
    $realMetrics = @($passed | Where-Object { $_.Package -like '*/integration' -and $_.Test -eq 'TestDashboardMetricsPostgreSQL' })
    if ($testExit -ne 0 -or $skipped.Count -gt 0 -or $realMetrics.Count -ne 1) {
        throw "Full test suite incomplete (exit=$testExit, skipped=$($skipped.Count)). See test-results.json."
    }
    Write-Host "Go tests passed: $($passed.Count) including subtests, 0 skipped."

    . ./scripts/demo-env.ps1
    foreach ($port in @(8091, 8092, 8097)) {
        $probe = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, $port)
        try { $probe.ExclusiveAddressUse = $true; $probe.Start() }
        catch { throw "Cannot start the local demo on port $port. An existing listener will be left alone." }
        finally { $probe.Stop() }
    }
    $queues = & docker @compose exec -T rabbitmq rabbitmqctl -q list_queues name consumers
    Assert-Exit 'Inspect RabbitMQ queue'
    if ($queues -match '^ai-code-reviewer\.review\.tasks\s+[1-9]\d*\s*$') {
        throw 'The task queue already has a worker. Stop that worker before starting this demo session.'
    }
    & go run ./cmd/migrate up
    Assert-Exit 'Database migration'
    $names = @('fake-github', 'server', 'relay', 'worker')
    foreach ($name in $names) {
        & go build -o (Join-Path $run "$name.exe") "./cmd/$name"
        Assert-Exit "Build $name"
    }
    foreach ($name in $names) {
        $options = @{
            FilePath = Join-Path $run "$name.exe"; WorkingDirectory = $project
            WindowStyle = 'Hidden'; PassThru = $true
            RedirectStandardOutput = Join-Path $run "$name.stdout.log"
            RedirectStandardError = Join-Path $run "$name.stderr.log"
        }
        if ($name -eq 'fake-github') { $options.ArgumentList = @('-changes', 'examples/token-diff.json') }
        $children.Add((Start-Process @options))
    }
    $deadline = [DateTime]::UtcNow.AddSeconds(45)
    $ready = $false
    do {
        Assert-Alive
        try { $ready = (Invoke-RestMethod "$base/ready" -TimeoutSec 2).database -eq 'ok' } catch {}
        if (-not $ready) { Start-Sleep -Milliseconds 250 }
    } until ($ready -or [DateTime]::UtcNow -ge $deadline)
    if (-not $ready) { throw 'Database readiness probe timed out.' }
    if ((Invoke-RestMethod "$base/health" -TimeoutSec 3).status -ne 'ok') { throw 'HTTP health probe failed.' }
    foreach ($path in @('/', '/ui')) {
        $response = Invoke-WebRequest "$base$path" -UseBasicParsing -TimeoutSec 3
        if ($response.StatusCode -ne 200 -or $response.Content -notmatch 'id="review-form"') { throw "Missing dashboard at $path" }
    }
    foreach ($path in @('/', '/ui', '/api/metrics')) {
        try { $status = (Invoke-WebRequest "http://127.0.0.1:8092$path" -UseBasicParsing -TimeoutSec 3).StatusCode }
        catch { $status = [int]$_.Exception.Response.StatusCode }
        if ($status -ne 404) { throw "Webhook GET $path returned $status (expected 404)." }
    }
    $before = Invoke-RestMethod "$base/api/metrics" -TimeoutSec 5
    $sample = Get-Content -LiteralPath './examples/create-review.json' -Raw -Encoding UTF8
    $receipt = Invoke-WebRequest "$base/reviews" -Method Post -Body ([Text.Encoding]::UTF8.GetBytes($sample)) -ContentType 'application/json' -UseBasicParsing -TimeoutSec 5
    $id = ($receipt.Content | ConvertFrom-Json).task_id
    if ($receipt.StatusCode -ne 202 -or -not $id) { throw 'Manual review was not accepted.' }
    $deadline = [DateTime]::UtcNow.AddMinutes(2)
    do {
        Assert-Alive
        $task = Invoke-RestMethod "$base/reviews/$id" -TimeoutSec 5
        if ($task.status -in @('completed', 'failed')) { break }
        Start-Sleep -Milliseconds 500
    } while ([DateTime]::UtcNow -lt $deadline)
    $issues = @($task.result.issues | Where-Object { $_.line -eq 2 -and $_.severity -eq 'high' })
    $calls = @($task.calls)
    if ($task.status -ne 'completed' -or $task.result.metadata.provider -ne 'demo' -or
        $null -ne $task.result.metadata.usage -or $issues.Count -ne 1 -or $calls.Count -lt 1 -or
        $calls[-1].status -ne 'succeeded' -or $calls[-1].metadata.provider -ne 'demo' -or $null -ne $calls[-1].metadata.usage) {
        throw "Review $id did not produce the expected completed offline report. Inspect its detail and the run logs."
    }
    $after = Invoke-RestMethod "$base/api/metrics" -TimeoutSec 5
    if ($after.tasks.total -le $before.tasks.total -or $after.calls.unknown_usage_calls -le $before.calls.unknown_usage_calls) {
        throw 'The completed demo was not reflected in dashboard metrics.'
    }
    $history = Invoke-RestMethod "$base/reviews?status=completed&limit=100&offset=0" -TimeoutSec 5
    if ($id -notin $history.items.id) { throw 'Finished task missing from recent history.' }
    [ordered]@{
        verified_at = [DateTime]::UtcNow.ToString('o'); dashboard = $base; task_id = $id
        tests_passed_including_subtests = $passed.Count; tests_skipped = $skipped.Count
        status = $task.status; provider = 'demo'; usage = $null
        issue_line = 2; calls = $calls.Count; webhook_isolation = '404'
    } | ConvertTo-Json | Set-Content -LiteralPath (Join-Path $run 'acceptance.json') -Encoding utf8
    Write-Host "PASS: $id completed, line 2, provider=demo, usage=null, calls=$($calls.Count)."
    Write-Host "Dashboard: $base"
    Write-Host 'Leave this terminal open. Ctrl+C stops the four demo processes; Compose data stays available.'
    while ($true) { Assert-Alive; Start-Sleep -Seconds 2 }
} finally {
    foreach ($child in $children) {
        try {
            if (-not $child.HasExited) { $child.Kill(); [void]$child.WaitForExit(5000) }
        } catch [InvalidOperationException] {
            if (-not $child.HasExited) { Write-Warning "Check demo process $($child.Id)." }
        } finally { $child.Dispose() }
    }
    [Console]::OutputEncoding = $previousEncoding
    Pop-Location
}
