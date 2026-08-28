# fx-caller

A Go + React web surface for [fx](https://github.com/vercel-labs/fx), the Zig coding agent — running it against [OpenCode Zen](https://opencode.ai/docs/zen) instead of the Vercel AI Gateway.

```
React SPA ⇄ Go server ⇄ fx ask (CLI) ⇄ loopback shim ⇄ https://opencode.ai/zen/v1
                              └── native LanguageModelV2 ↔ OpenAI translation ──┘
```

Single static binary (~10 MB), zero runtime dependencies (no Node needed at runtime), streaming end-to-end.

## Features

- Streaming chat (`fx ask` stdout proxied over SSE, token-by-token)
- Live tool-activity ticker from fx stderr (`Writing hello.txt`, retry notices…)
- Tool-call chips in the transcript — blinking dot while a tool runs, completed calls stay visible with name, args and output preview (live via the shim's structured tool events, historical via `execution.tool_steps` in saved sessions)
- Full agent mode (`--yolo`) — fx reads/writes files and runs commands in the configured workspace
- Session list + continue any saved conversation (`--resume`)
- Model picker backed by the live Zen catalog (64 models incl. free ones)
- Stop/cancel of a running turn
- Native Go reimplementation of the fx-any gateway shim (loopback-gated `FX_E2E_GATEWAY_*` env vars)

## Build

Requires Go 1.22+ and Node 18+ (build-time only).

```bash
cd web && npm install && npm run build && cd ..
go build -o bin/fxcaller .
```

## Run

```bash
export OPENCODE_API_KEY=sk-...        # or put the key in ~/.zen_key
FXCALLER_WORKSPACE=/path/to/project bin/fxcaller --addr 127.0.0.1:8877
```

Open http://127.0.0.1:8877

Config lives in `~/.fx-caller/config.json`; key resolution order:
`OPENCODE_API_KEY` env → `~/.zen_key` file → config file.

## API

| Endpoint | Purpose |
| --- | --- |
| `GET /api/health` | status, selected model, busy flag |
| `GET /api/models` | Zen catalog + selection |
| `POST /api/settings` | change model / key / workspace (restarts inner shim+runner) |
| `GET /api/sessions` | saved fx sessions |
| `GET /api/session/{id}` | one session with transcript |
| `POST /api/chat` `{prompt, resume_id?}` | SSE stream: `delta`, `status`, `tool_start`, `tool_end`, `done`, `error` events |
| `POST /api/cancel` | kill the running fx process |

## Notes & caveats

- fx is experimental; the loopback env hooks are undocumented E2E seams and may change between releases.
- `--yolo` disables all permission checks — only expose workspaces you can afford to have modified.
- Free Zen models are rate-limited per account; `x-preview-f-free` has been the most reliable unlimited option.
- Upstream momentum: vercel-labs/fx issues #112/#150 and draft PR #168 may make native OpenAI-compatible providers possible without the shim.
