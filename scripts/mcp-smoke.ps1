$ErrorActionPreference = 'Stop'
$exe = $args[0]
if (-not (Test-Path -LiteralPath $exe)) {
  $dir = Split-Path -Parent $exe
  $candidates = @(Get-ChildItem -LiteralPath $dir -Filter 'nodeshell*.exe' -ErrorAction SilentlyContinue |
    Sort-Object Name | ForEach-Object { $_.FullName })
  if ($candidates.Count -eq 0) {
    $listing = '(missing dir)'
    if (Test-Path -LiteralPath $dir) {
      $listing = @(Get-ChildItem -LiteralPath $dir -ErrorAction SilentlyContinue | ForEach-Object { $_.Name }) -join ', '
    }
    throw "MCP target not found: $exe (dir contents: $listing)"
  }
  $exe = $candidates[0]
  Write-Host "MCP smoke using $exe"
}
$tmp = New-Item -ItemType Directory -Path ([System.IO.Path]::GetTempPath() + "mcp-smoke-$([guid]::NewGuid())") -Force
$in = Join-Path $tmp 'in.jsonl'
$outFile = Join-Path $tmp 'out.txt'
$errFile = Join-Path $tmp 'err.txt'
try {
  $lines = @(
    '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"ci","version":"1"}}}',
    '{"jsonrpc":"2.0","method":"notifications/initialized"}',
    '{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}',
    '{"jsonrpc":"2.0","id":3,"method":"ping","params":{}}',
    '{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"list_sessions","arguments":{}}}'
  )
  # PS 5.1 Set-Content -Encoding utf8 prepends a BOM. Write UTF-8 without BOM.
  $utf8NoBom = New-Object System.Text.UTF8Encoding($false)
  [System.IO.File]::WriteAllLines($in, $lines, $utf8NoBom)

  # Drive the exe through cmd.exe file redirection. .NET Process + StreamWriter
  # has repeatedly corrupted or dropped MCP stdio on windows-latest even after
  # -windowsconsole; cmd's < / > handles match how MCP clients spawn the binary.
  $exeFull = (Resolve-Path -LiteralPath $exe).Path
  $cmd = '"{0}" --mcp < "{1}" > "{2}" 2> "{3}"' -f $exeFull, $in, $outFile, $errFile
  # /d disables per-user/per-machine cmd AutoRun hooks. Those hooks can print
  # text or fail before the target starts (and do exist on some runner images),
  # corrupting an otherwise valid stdio smoke test.
  & cmd.exe /d /s /c $cmd
  $code = $LASTEXITCODE
  $out = ''
  $err = ''
  if (Test-Path -LiteralPath $outFile) {
    $out = [System.IO.File]::ReadAllText($outFile, $utf8NoBom)
  }
  if (Test-Path -LiteralPath $errFile) {
    $err = [System.IO.File]::ReadAllText($errFile, $utf8NoBom)
  }
  if ($code -ne 0) {
    throw "MCP exit $code`n--- stdout ---`n$out`n--- stderr ---`n$err"
  }
  if ($err.Trim().Length -ne 0) {
    throw "MCP stderr not empty:`n$err`n--- stdout ---`n$out"
  }
  $responses = @($out -split "`r?`n" | Where-Object { $_ })
  if ($responses.Count -ne 4) {
    throw "expected exactly 4 responses, got $($responses.Count)`n--- stdout ---`n$out"
  }
  $byId = @{}
  foreach ($line in $responses) {
    try {
      $msg = $line | ConvertFrom-Json
    } catch {
      throw "stdout frame is not valid JSON: $line`n$_"
    }
    if ($msg.jsonrpc -ne '2.0') {
      throw "frame is not JSON-RPC 2.0: $line"
    }
    if ($null -ne $msg.error) {
      throw "frame returned JSON-RPC error: $line"
    }
    $idKey = [string]$msg.id
    if ($byId.ContainsKey($idKey)) {
      throw "duplicate response id $idKey`n--- stdout ---`n$out"
    }
    $byId[$idKey] = $msg
  }
  foreach ($expectedId in @('1', '2', '3', '4')) {
    if (-not $byId.ContainsKey($expectedId)) {
      throw "missing response id=$expectedId`n--- stdout ---`n$out"
    }
  }
  if ($byId['1'].result.protocolVersion -ne '2024-11-05') {
    throw "protocol mismatch: $($byId['1'].result.protocolVersion)"
  }
  $tools = @($byId['2'].result.tools)
  if ($tools.Count -ne 14) {
    throw "expected 14 tools, got $($tools.Count)"
  }
  $uniqueNames = @($tools | ForEach-Object { $_.name } | Where-Object { $_ } | Select-Object -Unique)
  if ($uniqueNames.Count -ne 14) {
    throw "expected 14 unique tool names, got $($uniqueNames.Count)"
  }
  if ($null -eq $byId['3'].result) {
    throw "missing ping result"
  }
  $callRes = $byId['4'].result
  if ($callRes.isError) {
    throw "list_sessions returned tool error"
  }
  $content = @($callRes.content)
  if ($content.Count -lt 1 -or $content[0].type -ne 'text' -or $content[0].text -ne '[]') {
    throw "unexpected list_sessions content: $($content | ConvertTo-Json -Compress)"
  }
  Write-Host 'MCP smoke OK'
} finally {
  Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
}
