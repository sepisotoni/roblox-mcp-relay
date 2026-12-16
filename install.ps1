[CmdletBinding()]
param([switch]$InstallOnly, [switch]$ResetToken)
$ErrorActionPreference = 'Stop'
$root = Join-Path $env:LOCALAPPDATA 'AnimanRelay'
$src = Join-Path $root 'src'
$revision = 'd1300f4c2dc4daa9fb2307b5aaef3be91468a794'
$base = "https://raw.githubusercontent.com/sepisotoni/roblox-mcp-relay/$revision"
$agent = Join-Path $root 'roblox-relay.exe'
$gatewayVersion = 'v4.5.0'
$gatewayDir = Join-Path $root "supergateway-$gatewayVersion"
$bridge = Join-Path $gatewayDir 'supergateway.exe'
$port = 8765
$marker = Join-Path $root 'revision.txt'
$tokenFile = Join-Path $root 'agent-token.dpapi'
$roblox = Join-Path $env:LOCALAPPDATA 'Roblox'
New-Item -ItemType Directory -Force -Path $root,$src | Out-Null
if (!(Test-Path $agent) -or !(Test-Path $marker) -or (Get-Content $marker -Raw).Trim() -ne $revision) {
    if (!(Get-Command go.exe -ErrorAction SilentlyContinue)) {
        $env:Path += ';' + [Environment]::GetEnvironmentVariable('Path','Machine') + ';' + [Environment]::GetEnvironmentVariable('Path','User')
        $goBin = Join-Path $env:ProgramFiles 'Go\bin'
        if (Test-Path (Join-Path $goBin 'go.exe')) { $env:Path += ';' + $goBin }
    }
    if (!(Get-Command go.exe -ErrorAction SilentlyContinue)) { throw 'Go is required: https://go.dev/dl/' }
    foreach ($name in @('go.mod','main.go')) {
        & curl.exe -fsSL --proto '=https' "$base/$name" -o (Join-Path $src $name)
        if ($LASTEXITCODE -ne 0) { throw "Download failed: $name" }
    }
    Push-Location $src
    try {
        & go.exe build -ldflags '-s -w' -o $agent .
        if ($LASTEXITCODE -ne 0) { throw 'Agent build failed.' }
    } finally { Pop-Location }
    Set-Content -Path $marker -Value $revision -Encoding Ascii
}
if (!(Test-Path (Join-Path $roblox 'mcp.bat'))) { throw 'Roblox MCP not found. Enable Studio as MCP server in Roblox Studio first.' }
if (!(Test-Path $bridge)) {
    if (![Environment]::Is64BitOperatingSystem) { throw 'The Windows gateway requires an x64 Windows installation.' }
    $release = "https://github.com/supercorp-ai/supergateway/releases/download/$gatewayVersion"
    $asset = 'supergateway-win-x64.zip'
    $zip = Join-Path $root $asset
    $sums = Join-Path $root 'supergateway-SHA256SUMS'
    Write-Host "Installing Windows-compatible Supergateway $gatewayVersion..."
    & curl.exe -fsSL --proto '=https' "$release/$asset" -o $zip
    if ($LASTEXITCODE -ne 0) { throw 'Gateway download failed.' }
    & curl.exe -fsSL --proto '=https' "$release/SHA256SUMS" -o $sums
    if ($LASTEXITCODE -ne 0) { throw 'Gateway checksum download failed.' }
    $expected = $null
    foreach ($line in (Get-Content -LiteralPath $sums)) {
        $parts = $line.Trim() -split '\s+', 2
        if ($parts.Count -eq 2 -and $parts[1].TrimStart('*').Replace('./','') -eq $asset) {
            $expected = $parts[0]
            break
        }
    }
    if (!$expected -or (Get-FileHash -LiteralPath $zip -Algorithm SHA256).Hash -ne $expected) { throw 'Gateway SHA256 verification failed.' }
    New-Item -ItemType Directory -Force -Path $gatewayDir | Out-Null
    Expand-Archive -LiteralPath $zip -DestinationPath $gatewayDir -Force
    if (!(Test-Path $bridge)) { throw 'Gateway executable missing from the release archive.' }
}
if ($ResetToken -and (Test-Path $tokenFile)) { Remove-Item $tokenFile }
$secret = $null
if (Test-Path $tokenFile) {
    try {
        $encrypted = (Get-Content -LiteralPath $tokenFile -Raw).Trim()
        $secret = ConvertTo-SecureString -String $encrypted -ErrorAction Stop
        if ($secret.Length -eq 0) { $secret = $null }
    } catch {
        Write-Warning 'Saved token could not be decrypted. Please enter it again.'
        $secret = $null
    }
}
if ($null -eq $secret) {
    $secret = Read-Host 'Enter the AGENT_TOKEN configured on Render' -AsSecureString
    if ($secret.Length -eq 0) { throw 'Token cannot be empty.' }
    $encrypted = ConvertFrom-SecureString -SecureString $secret
    Set-Content -LiteralPath $tokenFile -Value $encrypted -Encoding Ascii -NoNewline
}
if ($InstallOnly) { Write-Host "Installed in $root"; return }
$env:RELAY_URL = 'https://roblox-mcp-relay.onrender.com'
$env:LOCAL_MCP_URL = "http://127.0.0.1:$port/mcp"
$process = $null
try {
    Remove-Item Env:AGENT_TOKEN -ErrorAction SilentlyContinue
    $existing = @(Get-NetTCPConnection -LocalPort $port -State Listen -ErrorAction SilentlyContinue)
    if ($existing.Count -gt 0) { throw "Port $port is already in use. Stop the previous gateway session first." }
    $args = @('--stdio','"cmd.exe /c mcp.bat"','--outputTransport','streamableHttp','--stateful','--sessionTimeout','1800000','--host','127.0.0.1','--port',"$port",'--healthEndpoint','/healthz','--healthCheck','server','--exitWithProcess',"$PID")
    $process = Start-Process -FilePath $bridge -WorkingDirectory $roblox -ArgumentList $args -NoNewWindow -PassThru
    $ready = $false
    for ($i=0; $i -lt 30; $i++) {
        if ($process.HasExited) { throw 'Supergateway exited. Check the gateway error above.' }
        $listeners = @(Get-NetTCPConnection -LocalAddress 127.0.0.1 -LocalPort $port -State Listen -ErrorAction SilentlyContinue)
        if ($listeners | Where-Object OwningProcess -eq $process.Id) { $ready = $true; break }
        Start-Sleep -Milliseconds 500
    }
    if (!$ready) { throw 'Windows gateway did not become ready.' }
    Write-Host 'Testing local Roblox MCP initialization and ping...'
    $healthy = $false
    for ($i=0; $i -lt 3; $i++) {
        if ($process.HasExited) { throw 'Windows gateway exited during health check.' }
        & curl.exe -fsS --max-time 15 "http://127.0.0.1:$port/healthz"
        if ($LASTEXITCODE -eq 0) { $healthy = $true; break }
        Start-Sleep -Seconds 11
    }
    if (!$healthy) { throw 'Roblox MCP health check failed. Ensure Studio is open and MCP is enabled. Agent not started.' }
    Write-Host ''
    Write-Host 'Local Roblox MCP health check passed. Starting relay agent.'
    $env:AGENT_TOKEN = [System.Net.NetworkCredential]::new('', $secret).Password
    & $agent agent
    if ($LASTEXITCODE -ne 0) { throw "Agent exited with code $LASTEXITCODE." }
} finally {
    Remove-Item Env:AGENT_TOKEN -ErrorAction SilentlyContinue
    if ($process -and !$process.HasExited) {
        Stop-Process -Id $process.Id -ErrorAction SilentlyContinue
    }
}
