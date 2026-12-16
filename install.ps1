[CmdletBinding()]
param([switch]$InstallOnly, [switch]$ResetToken)
$ErrorActionPreference = 'Stop'
$root = Join-Path $env:LOCALAPPDATA 'AnimanRelay'
$src = Join-Path $root 'src'
$revision = 'd1300f4c2dc4daa9fb2307b5aaef3be91468a794'
$base = "https://raw.githubusercontent.com/sepisotoni/roblox-mcp-relay/$revision"
$agent = Join-Path $root 'roblox-relay.exe'
$bridge = Join-Path $root 'mcp-bridge.exe'
$marker = Join-Path $root 'revision.txt'
$tokenFile = Join-Path $root 'agent-token.dpapi'
$roblox = Join-Path $env:LOCALAPPDATA 'Roblox'
New-Item -ItemType Directory -Force -Path $root,$src | Out-Null
if (!(Test-Path $agent) -or !(Test-Path $marker) -or (Get-Content $marker -Raw).Trim() -ne $revision -or !(Test-Path $bridge)) {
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
    if (!(Test-Path $bridge)) {
        $old = $env:GOBIN
        try {
            $env:GOBIN = $root
            & go.exe install github.com/holon-sh/mcp-bridge/cmd/mcp-bridge@v0.0.20
            if ($LASTEXITCODE -ne 0 -or !(Test-Path $bridge)) { throw 'MCP bridge installation failed.' }
        } finally { $env:GOBIN = $old }
    }
    Set-Content -Path $marker -Value $revision -Encoding Ascii
}
if (!(Test-Path (Join-Path $roblox 'mcp.bat'))) { throw 'Roblox MCP not found. Enable Studio as MCP server in Roblox Studio first.' }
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
$env:AGENT_TOKEN = [System.Net.NetworkCredential]::new('', $secret).Password
$env:RELAY_URL = 'https://roblox-mcp-relay.onrender.com'
$env:LOCAL_MCP_URL = 'http://127.0.0.1:8000/mcp'
$process = $null
try {
    $existing = @(Get-NetTCPConnection -LocalPort 8000 -State Listen -ErrorAction SilentlyContinue)
    if ($existing.Count -gt 0) {
        foreach ($listener in $existing) {
            $owner = Get-Process -Id $listener.OwningProcess -ErrorAction Stop
            if ($owner.ProcessName -ne 'mcp-bridge' -or $listener.LocalAddress -ne '127.0.0.1') {
                throw 'Port 8000 is already in use or is not loopback-only. Stop the existing listener first.'
            }
        }
        Write-Host 'Using existing loopback MCP bridge.'
    } else {
        $process = Start-Process -FilePath $bridge -ArgumentList @('serve','--listen','127.0.0.1:8000','--cwd',('"{0}"' -f $roblox),'--','cmd.exe','/c','mcp.bat') -NoNewWindow -PassThru
        $ready = $false
        for ($i=0; $i -lt 30; $i++) {
            if ($process.HasExited) { throw 'MCP bridge exited. Check Roblox Studio MCP settings.' }
            $listeners = @(Get-NetTCPConnection -LocalAddress 127.0.0.1 -LocalPort 8000 -State Listen -ErrorAction SilentlyContinue)
            if ($listeners | Where-Object OwningProcess -eq $process.Id) { $ready = $true; break }
            Start-Sleep -Milliseconds 500
        }
        if (!$ready) { throw 'Local MCP bridge did not become ready.' }
    }
    Write-Host 'Starting agent. Keep Roblox Studio open. Ctrl+C stops this session.'
    & $agent agent
    if ($LASTEXITCODE -ne 0) { throw "Agent exited with code $LASTEXITCODE." }
} finally {
    Remove-Item Env:AGENT_TOKEN -ErrorAction SilentlyContinue
    if ($process -and !$process.HasExited) {
        Stop-Process -Id $process.Id -ErrorAction SilentlyContinue
    }
}
