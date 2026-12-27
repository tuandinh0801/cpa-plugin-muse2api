# Muse2API Plugin for CLIProxyAPI

A native CLIProxyAPI plugin (`c-shared` ABI v1) that bridges a [`muse2api`](https://github.com/HadesDev99/muse2api) sidecar into CLIProxyAPI with a built-in all-in-one management control center — no public exposure of the sidecar admin UI required.

## Features

- **Muse Spark (`muse/muse-spark`)** across OpenAI Chat Completions (`/v1/chat/completions`), OpenAI Responses (`/v1/responses` & `/v1/responses/compact`), Anthropic Messages (`/v1/messages` & `/v1/messages/count_tokens`), and Google Gemini (`/v1beta/models/{model}:generateContent` & `:streamGenerateContent`):
  - Streaming reasoning & commentary support
  - Thread prefix cache & session forwarding (`X-Session-Id` / `Session-Id` / `X-Conversation-Id` / `X-Thread-Id`)
  - Multimodal attachments (text, image, audio, video, file) and inline chat media delivery
  - Hardened tool calling / function calling adaptation via `X-Muse2api-Tool-Protocol` (`tool_protocol: true` by default)
  - Structured JSON output (`response_format`) and RTK tool-output compression (`muse2api` v2.0.8+)
- **Muse Image (`muse/muse-image`, `muse/muse-image-2.0`)** across `/v1/images/generations` and `/v1/images/edits` (multi-reference editing, optional `public_media_url` or stateless automatic `b64_json` output).
- **All-in-One Plugin Control Center & MCP Proxy**:
  - Built-in static management UI at `/v0/resource/plugins/muse2api/open` backed by 47 authenticated static routes under `/v0/management/plugins/muse2api/*`
  - Full account pool lifecycle (Cookie-Editor/header import, Email+Password+2FA bulk Auto-Import with inline challenge screenshot preview, per-account test/relogin/proxy-test/quota/keepalive/cooldown clear/VM reset, invites refresh & CSV/TXT/codes export)
  - Proxy & WireGuard (`wiremux`) pool management with 4-layer IP quality testing and balanced auto-assignment
  - Live runtime settings (`GET`/`PUT /runtime-settings`), generation queue settings, task ledger & cleanup, read-only update check, and sidecar readiness/keepalive telemetry
  - Stateless interactive Test Bench (`POST /test/chat` with `stream: false`, `POST /test/image` forcing inline `b64_json` with immediate sidecar temp-media cleanup)
  - Authenticated MCP Streamable HTTP JSON-RPC 2.0 proxy (`/v0/management/plugins/muse2api/mcp`, including `ask_muse`, `muse_generate_image`, `muse_edit_image`, `muse_generate_video`, `muse_quota`) with stateless inline artifact delivery (returns images as MCP `image` blocks and videos as MCP `resource` blobs directly to the calling agent, strips internal URLs, and immediately deletes temporary sidecar media when `public_media_url` is empty) and extended video timeouts (`video_timeout_seconds: 1200`)

## Prerequisites

1. A running [`muse2api`](https://github.com/HadesDev99/muse2api) sidecar reachable internally from CLIProxyAPI (default `http://muse2api:18610`).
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
| `admin_url` | `string` | `""` | Optional legacy URL for an externally exposed Muse2API Admin UI. Leave empty to operate strictly through the built-in CLIProxyAPI plugin control center. |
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

All 47 operational routes are static exact-match paths under CLIProxyAPI's authenticated management prefix (`/v0/management/plugins/muse2api`), using validated query parameters (`?id=`, `?job_id=`, `?index=`) for resource IDs:

- **Status & Catalog**: `GET /status` (merges `/healthz`, `/admin/status`, best-effort `/readyz` & `/admin/keepalive/status`, plus non-secret runtime flags), `GET /models`
- **Accounts**: `GET /accounts`, `POST /accounts/import`, `PATCH /accounts?id=`, `DELETE /accounts?id=`, `POST /accounts/cookies?id=`, `POST /accounts/test?id=`, `POST /accounts/proxy-test?id=`, `POST /accounts/quota?id=`, `POST /accounts/keepalive?id=`, `POST /accounts/relogin` (optional `?id=`), `POST /accounts/clear-cooldown?id=`, `POST /accounts/reset-vm?id=`, `POST /quota/refresh`, `POST /keepalive` (`?force=`)
- **Invites**: `POST /accounts/invite?id=` (`?force=`), `POST /invites/refresh` (`?force=&only_available=`), `GET /invites/export` (`?format=&only_available=&refresh=&force=&account_id=`)
- **Bulk Auto-Import (Email + Password + 2FA)**: `POST /auto-import/parse`, `POST /auto-import/start`, `GET /auto-import/latest`, `GET /auto-import/status?job_id=`, `GET /auto-import/screenshot?job_id=&index=`, `POST /auto-import/resume?job_id=`, `POST /auto-import/skip?job_id=`, `POST /auto-import/cancel?job_id=`
- **Proxies & WireGuard**: `GET /proxies`, `POST /proxies`, `POST /proxies/wireguard`, `PATCH /proxies?id=`, `DELETE /proxies?id=` (`?force=`), `POST /proxies/test?id=` (`?auto_disable=`), `POST /proxies/test-all` (`?auto_disable=`), `PUT /proxies/settings`, `POST /proxies/auto-assign`
- **Settings, Queue, Tasks & Version**: `GET /runtime-settings`, `PUT /runtime-settings`, `GET /generation-queue`, `PUT /generation-queue`, `GET /tasks` (`?limit=&status=&kind=`), `DELETE /tasks?id=`, `POST /tasks/clear`, `GET /update/check` (`?force=`)
- **Stateless Test Bench & MCP**: `POST /test/chat`, `POST /test/image`, `POST /mcp`
- **Control Center UI**: `GET /v0/resource/plugins/muse2api/open` (strictly static HTML; requires CPA management key in-browser to query the authenticated routes above)

Intentionally excluded for security and stateless media isolation: `/v1/media/*`, `/admin/media*`, `/admin/tunnel/*`, `/admin/cli-tools/*`, `/admin/apikey*`, `/admin/auth/*`, `/admin/update/upgrade`, and `/admin/repo/*`.

## Development & Testing

```bash
make test
make vet
make smoke
```

## License

MIT — see [LICENSE](LICENSE).
