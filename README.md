# Muse2API Plugin for CLIProxyAPI

A native CLIProxyAPI plugin (`c-shared` ABI v1) that bridges a [`muse2api`](https://github.com/HadesDev99/muse2api) sidecar into CLIProxyAPI.

## Features

- **Muse Spark (`muse/muse-spark`)** across OpenAI Chat Completions (`/v1/chat/completions`), OpenAI Responses (`/v1/responses` & `/v1/responses/compact`), Anthropic Messages (`/v1/messages` & `/v1/messages/count_tokens`), and Google Gemini (`/v1beta/models/{model}:generateContent` & `:streamGenerateContent`):
  - Streaming reasoning & commentary support
  - Thread prefix cache & session forwarding (`X-Session-Id` / `Session-Id` / `X-Conversation-Id` / `X-Thread-Id`)
  - Multimodal attachments (text, image, audio, video, file) and inline chat media delivery
  - Hardened tool calling / function calling adaptation via `X-Muse2api-Tool-Protocol` (`tool_protocol: true` by default)
  - Structured JSON output (`response_format`) and RTK tool-output compression (`muse2api` v2.0.8+)
- **Muse Image (`muse/muse-image`, `muse/muse-image-2.0`)** across `/v1/images/generations` and `/v1/images/edits` (multi-reference editing, optional `public_media_url` or automatic `b64_json` output).
- **Management & MCP Proxy**:
  - Account pool inspection (including v2.1+ weekly/24h video quota seconds & cooldowns), Cookie-Editor / cookie header import, quota refresh, keepalive, and live runtime settings (`GET`/`PUT /runtime-settings`)
  - Authenticated MCP Streamable HTTP JSON-RPC 2.0 proxy (`/v0/management/plugins/muse2api/mcp`, including `ask_muse`, `muse_generate_image`, `muse_edit_image`, `muse_generate_video`, `muse_quota`) with stateless inline artifact delivery (returns images as MCP `image` blocks and videos as MCP `resource` blobs directly to the main agent, strips internal URLs, and immediately deletes temporary sidecar media when `public_media_url` is empty) and extended video timeouts (`video_timeout_seconds: 1200`)
  - Built-in static management UI at `/v0/resource/plugins/muse2api/open`

## Prerequisites

1. A running [`muse2api`](https://github.com/HadesDev99/muse2api) sidecar reachable from CLIProxyAPI (default `http://muse2api:18610`).
2. An auth file in your CLIProxyAPI `auth-dir` (e.g. `muse2api-sidecar.json`):

```json
{
  "type": "muse2api",
  "label": "Muse2API Sidecar"
}
```

## Installation

### Via CLIProxyAPI Plugin Store

Install `muse2api` directly from the CLIProxyAPI Plugin Store UI or CLI.

### Manual Installation

Download the archive for your platform from [GitHub Releases](https://github.com/tuandinh0801/cpa-plugin-muse2api/releases), verify against `checksums.txt`, and extract the single shared library (`muse2api.so`, `muse2api.dylib`, or `muse2api.dll`) into your CLIProxyAPI plugins directory.

## Configuration

Configure the plugin under `plugins.configs.muse2api` in CLIProxyAPI `config.yaml`:

```yaml
plugins:
  enabled:
    - muse2api
  configs:
    muse2api:
      base_url: "http://muse2api:18610"
      api_key: "your-muse2api-key"
      admin_url: ""
      model_prefix: "muse"
      public_media_url: ""
      timeout_seconds: 300
      video_timeout_seconds: 1200
      tool_protocol: true
```

| Field | Type | Default | Description |
| --- | --- | --- | --- |
| `base_url` | `string` | `http://muse2api:18610` | Internal base URL of the `muse2api` sidecar (`http://` or `https://`). |
| `api_key` | `string` | `""` | Bearer API key (`MUSE2API_KEY`) for authenticating requests to the `muse2api` sidecar. |
| `admin_url` | `string` | `""` | Optional browser-reachable URL for the full Muse2API Admin UI (e.g. `https://muse-admin.example.com/admin`). |
| `model_prefix` | `string` | `muse` | Model ID prefix registered in CLIProxyAPI (set `""` for unprefixed model IDs). |
| `public_media_url` | `string` | `""` | Optional public base URL for `/v1/media/*`. Leave empty (recommended, stateless) to force `b64_json` on `/v1/images/*`, inline all MCP image/video artifacts directly to the calling agent, strip internal URLs, and immediately delete temporary sidecar media. |
| `timeout_seconds` | `integer` | `300` | Request timeout in seconds for chat/image calls (clamped between `10` and `1800`). |
| `video_timeout_seconds` | `integer` | `1200` | Timeout in seconds for long-running video generation calls via MCP `muse_generate_video` (clamped between `10` and `1800`). |
| `tool_protocol` | `boolean` | `true` | Enable prompt-injected function calling / `tool_calls` adaptation on `muse2api` (`X-Muse2api-Tool-Protocol`). |

## Registered Models

With the default `model_prefix: "muse"`:

- `muse/muse-spark` (`chat.completions`, `responses`, `messages`, `generateContent`, `streamGenerateContent`)
- `muse/muse-image` (`images.generations`, `images.edits`)
- `muse/muse-image-2.0` (`images.generations`, `images.edits`)

## Management Endpoints

All operational routes are registered under CLIProxyAPI's authenticated management prefix:

- `GET /v0/management/plugins/muse2api/status` — Sidecar health and pool status
- `GET /v0/management/plugins/muse2api/models` — Registered model catalog
- `GET /v0/management/plugins/muse2api/accounts` — List sidecar accounts
- `POST /v0/management/plugins/muse2api/accounts/import` — Import Cookie-Editor JSON, cookie object, or raw `Cookie` header
- `POST /v0/management/plugins/muse2api/quota/refresh` — Refresh account quotas
- `POST /v0/management/plugins/muse2api/keepalive` — Run account keepalive
- `GET /v0/management/plugins/muse2api/runtime-settings` — Read live sidecar runtime settings (`muse2api` v2.0.7+)
- `PUT /v0/management/plugins/muse2api/runtime-settings` — Update live sidecar runtime settings (`max_concurrency`, `tool_protocol`, `rtk_compress_enabled`, etc.)
- `POST /v0/management/plugins/muse2api/mcp` — Proxy MCP Streamable HTTP JSON-RPC 2.0 requests to `/mcp`
- `GET /v0/resource/plugins/muse2api/open` — Static management UI (requires CPA management key in-browser to query the routes above)

## Development & Testing

```bash
make test
make vet
make smoke
```

## License

MIT — see [LICENSE](LICENSE).
