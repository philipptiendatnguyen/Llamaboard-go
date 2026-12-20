# Smoke test: builds etude, runs it against llama-server, exercises the API, stops only its own process.
param([string]$Upstream = "http://127.0.0.1:9931", [string]$Exe = "", [int]$Port = 7788)
$ErrorActionPreference = "Stop"
$tmp = Join-Path $env:TEMP ("etude-smoke-" + [guid]::NewGuid().ToString("n"))
New-Item -ItemType Directory -Path "$tmp\proj" | Out-Null
if (-not $Exe) {
  $Exe = "$tmp\etude.exe"
  Push-Location $PSScriptRoot; try { go build -trimpath -ldflags="-s -w" -o $Exe . } finally { Pop-Location }
}
$env:ETUDE_HOME = "$tmp\home"
$token = "smoke-" + [guid]::NewGuid().ToString("n")
$p = Start-Process $Exe -PassThru -WindowStyle Hidden -ArgumentList "--headless --addr 127.0.0.1:$Port --token $token --upstream $Upstream --project `"$tmp\proj`""
$base = "http://127.0.0.1:$Port"
$h = @{ Authorization = "Bearer $token" }
$script:failed = 0
function Test-Step($name, [scriptblock]$check) {
  try { $r = & $check; Write-Output "ok    $name $r" } catch { $script:failed++; Write-Output "FAIL  $name : $_" }
}
function Invoke-Api($path, $body, $method = "Get") {
  if ($null -ne $body) { Invoke-RestMethod "$base$path" -Method Post -Headers $h -ContentType "application/json" -Body ($body | ConvertTo-Json -Depth 8) -TimeoutSec 180 }
  else { Invoke-RestMethod "$base$path" -Method $method -Headers $h -TimeoutSec 180 }
}
try {
  Start-Sleep -Seconds 1
  Test-Step "static" { if ((Invoke-WebRequest "$base/" -UseBasicParsing).Content -notmatch "Llamaboard-go") { throw "no index" } }
  Test-Step "auth required" { try { Invoke-RestMethod "$base/api/state" | Out-Null; throw "served without token" } catch { if ($_.Exception.Response.StatusCode.value__ -ne 401) { throw } } }
  Test-Step "upstream" { $s = Invoke-Api "/api/state"; if (-not $s.online) { throw $s.error }; "($($s.server.mode), ctx $($s.server.n_ctx))" }
  Test-Step "health" { (Invoke-Api "/llm/health").status }
  Test-Step "tokenize" { "$((Invoke-Api '/llm/tokenize' @{content='hello world'}).tokens.Count) tokens" }
  Test-Step "apply-template" { if (-not (Invoke-Api '/llm/apply-template' @{messages=@(@{role='user';content='hi'})}).prompt) { throw "empty" } }
  Test-Step "chat" { (Invoke-Api '/llm/v1/chat/completions' @{messages=@(@{role='user';content='Say ok'});max_tokens=5}).choices[0].message.content }
  Test-Step "messages" { (Invoke-Api '/llm/v1/messages' @{model='x';max_tokens=5;messages=@(@{role='user';content='Say ok'})}).content[0].text }
  Test-Step "responses" { (Invoke-Api '/llm/v1/responses' @{model='x';max_output_tokens=5;input='Say ok'}).object }
  foreach ($o in "metrics", "v1/embeddings") {
    try { if ($o -eq "metrics") { Invoke-Api "/llm/metrics" | Out-Null } else { Invoke-Api "/llm/$o" @{input='a'} | Out-Null }; Write-Output "ok    $o" }
    catch { Write-Output "skip  $o (not enabled on this llama-server)" }
  }
  Test-Step "session turn" {
    $sid = (Invoke-Api "/api/sessions" @{mode='ask'}).id
    Invoke-Api "/api/sessions/$sid/send" @{content='Reply with the word ready.';params=@{max_tokens=12}} | Out-Null
    for ($i = 0; $i -lt 180; $i++) { Start-Sleep -Seconds 1; $s = Invoke-Api "/api/sessions/$sid"; if (-not $s.running) { break } }
    if ($s.msgs.Count -lt 2) { throw "no reply" }
    Invoke-Api "/api/sessions/$sid/context" | Out-Null
    $s.msgs[-1].content.Trim()
  }
  Test-Step "rss" { $p.Refresh(); "{0:N1} MB working set, {1:N1} MB private" -f ($p.WorkingSet64/1MB), ($p.PrivateMemorySize64/1MB) }
} finally {
  Stop-Process -Id $p.Id -Force
}
Write-Output "failed: $script:failed (scratch files in $tmp)"
exit $script:failed
