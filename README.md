# Roblox Studio MCP relay
A Go reverse HTTP relay for a local Streamable HTTP MCP bridge. The agent makes outbound HTTPS requests, so no public PC port is needed. All MCP and agent routes require bearer tokens.

## Render
Go runtime, build command: go build -o relay .
Start command: ./relay server
Health check: /healthz
Set AGENT_TOKEN and MCP_TOKEN in Render's environment settings. Separate values are strongly recommended; shared values are accepted for compatibility. Use cryptographically random, nonempty values and do not commit credentials.

OAuth also accepts `OAUTH_CLIENT_SECRET` and `OAUTH_APPROVAL_SECRET` in any combination: values may be identical, may match existing tokens, and may be shorter than 32 characters. If only one is set, it is used for both OAuth secrets.

## Windows
Keep Roblox Studio open and enable its MCP server. Start mcp-bridge on 127.0.0.1:8000. In another PowerShell window, clone the repository (or run git pull inside your existing clone). Both server and agent must use the updated acknowledgment protocol. Older binaries are incompatible. Enter AGENT_TOKEN from the Render dashboard using a secure prompt:
```powershell
$env:RELAY_URL = "https://roblox-mcp-relay.onrender.com"
$env:AGENT_TOKEN = [System.Net.NetworkCredential]::new('', (Read-Host 'Agent token' -AsSecureString)).Password
go run . agent
```
Alternatively compile the updated source with `go build -o roblox-relay.exe .` and run `.\\roblox-relay.exe agent`. The agent polls over outbound HTTPS, claims each job before sending it to the local /mcp endpoint, and streams response chunks back. The server does not automatically retry tool calls after handoff. GET streams are capped at eight out of 32 active jobs; idle heartbeats time out after 30 seconds. For a remote MCP client, configure /mcp as the Streamable HTTP endpoint and MCP_TOKEN as the bearer token. For Codex, use bearer_token_env_var = "MCP_TOKEN" in its MCP server configuration. This relay is not an OAuth server and cannot bypass ChatGPT custom MCP plan restrictions.
Free Render services may sleep or restart. Disconnect the agent when not in use. Never expose the local unauthenticated MCP port to the internet. Only use with trusted clients.