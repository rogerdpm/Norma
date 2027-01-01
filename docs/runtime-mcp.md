# Runtime MCP Servers (`forwardedProps.sf_runtime.mcp`, v1)

Norma (`norma serve`) implements the Software Factory Runtime MCP v1 contract, matching `rogerdpm/agent_harnesses` (`deepagent` and `openai_agent`).

## Payload Contract (v1)

```json
{
  "forwardedProps": {
    "sf_runtime": {
      "session_id": "sess_01j...",
      "session_token": "<session JWT>",
      "gateway_base_url": "http://sf-proxy:8080/v1/connectors/default",
      "mcp": {
        "version": 1,
        "proxy_base_url": "http://sf-proxy:8080/mcp",
        "servers": [
          {
            "id": "mcp_01j...",
            "name": "deepwiki",
            "display_name": "DeepWiki",
            "description": "Ask questions about public GitHub repositories.",
            "url": "http://sf-proxy:8080/mcp/mcph_01j...",
            "transport": "streamable-http",
            "tool_prefix": "deepwiki",
            "allowed_tools": null,
            "denied_tools": null
          }
        ]
      }
    }
  }
}
```

### Fields & Validation

- `mcp.version`: integer `1`.
- `mcp.proxy_base_url`: absolute `http` or `https` URL ending in `/mcp` (no userinfo, query, or fragment).
- `mcp.servers`: 0–16 server entries in template order, unique `name` (`^[a-z0-9]+(?:-[a-z0-9]+)*$`, <= 64 chars), `id` (`mcp_` + 26 lowercase Crockford base32), `display_name` (1–128 chars), `description` (required string, may be empty, <= 1024 chars), `transport` (`streamable-http`), `url` (`{proxy_base_url}/{handle}` with same origin and `mcph_` + 26 lowercase Crockford base32 handle), optional `tool_prefix` (defaults to `name`), optional `allowed_tools`/`denied_tools` (`null` or array of strings).
- Absent/`null`/empty `servers` leaves behaviour unchanged. Unknown fields at any level are ignored.
- Invalid blocks fail before calling the model with AG-UI `RUN_ERROR` (`code: "mcp_config_invalid"`, `message: "mcp_config_invalid: <reason>"`) without exposing `session_token` or `mcph_` handles.

## Norma Runtime Behaviour

- **Per-run isolation:** For Software Factory runs (`sf_runtime != nil`), process-wide MCP servers from `HARNESS_MCP_CONFIG_PATH` are never merged into the run. Each run opens its own Streamable HTTP clients with `Authorization: Bearer <session_token>` and redirects disabled (`http.ErrUseLastResponse`).
- **Parallel connect & timeouts:** 20s per server (`initialize` + paginated `tools/list` up to 5 pages) and 45s overall, bounded by the run context (default 120s). Failing servers are skipped and summarized in a single `mcp_connect` AG-UI tool event (`unauthorized`, `forbidden`, `not_found`, `timeout`, `redirect`, `protocol_error`, `unavailable`).
- **Tools & limits:** Registered as `{tool_prefix}__{tool}`, descriptions prefixed with `[{display_name}] ` (clipped at 1024 chars), filtered by `allowed_tools` then `denied_tools`, capped at 128 tools/server and 256 MCP tools/run (keeping first on name collision). Tool outputs redact `session_token` and `mcph_` handles, append `structuredContent` as JSON, replace images with `[image: <mime>, <bytes> bytes]`, and clip at 256 KiB. Dropped connections reconnect once; HTTP 403 returns `MCP server {name} is no longer available to this run`.
- **Approval & cleanup:** MCP tools flow through Norma's existing `HARNESS_APPROVAL_TOOLS` / `approval_required_tools` gating matched on the namespaced `{tool_prefix}__{tool}` name. Before emitting the terminal event (and on error/cancellation), all clients send best-effort `DELETE` (when `Mcp-Session-Id` was assigned) and close.
