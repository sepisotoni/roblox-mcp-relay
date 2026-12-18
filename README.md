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
## Persistent OAuth tokens

Set the server-only `OAUTH_DATABASE_URL` environment variable to a PostgreSQL connection URL for the dedicated `roblox_relay_oauth` login role, using TLS `sslmode=verify-full` (for Supabase, use `sslrootcert=deploy/supabase-root-2021.crt` from the repository root). A Supabase shared session pooler uses port 5432 and the role name suffixed with the project ref. Never put a database password in Git.

Apply `deploy/oauth_store.sql` as a database administrator once, provision a random password for the dedicated role separately, and leave the `relay_oauth` schema out of the Data API exposed schemas. The table holds SHA-256 token digests, token kinds and expiration timestamps, not bearer tokens in plaintext. Refresh rotation is transactional. Database-backed authorization fails closed if the database is unavailable. The relay uses up to three open connections and retains at most one idle connection.

The existing OAuth client ID, secrets, callbacks, and MCP URL stay the same. Reconnect clients once after migrating from the in-memory version; already-issued in-memory tokens cannot be imported. The five-minute approval requests and two-minute authorization codes remain transient. Existing access (one hour) and refresh (seven days with rotation) lifetimes are unchanged. If `OAUTH_DATABASE_URL` is unset, the relay retains its original in-memory behavior.

Run `go test -race ./...` for the local flow. Set `OAUTH_TEST_DATABASE_URL` to a separate test database with the schema installed to test both callbacks, token persistence across new relay instances, atomic rotation, expiration, and failure handling. Never run the expired-token fixture against a production token store.


The bundled [Supabase production root CA](https://supabase-downloads.s3-ap-southeast-1.amazonaws.com/prod/ssl/prod-ca-2021.crt) is a public certificate, not a private key. Its SHA-256 fingerprint is `80:70:25:AD:50:D4:ED:21:9D:2C:9C:7D:29:9C:00:4F:82:4E:B0:0C:F7:F6:5A:FE:F6:07:D0:7B:72:E6:CA:FA`.
