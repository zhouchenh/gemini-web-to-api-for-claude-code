# Using this fork with Claude Code

This fork (`zhouchenh/gemini-web-to-api-for-claude-code`) turns a signed-in Gemini Web session into a Claude Code compatible Anthropic Messages API protected by a single API key and reachable over LAN.

## What changed vs upstream (`ntthanh2603/gemini-web-to-api`)

- **Anthropic Messages API on `/v1` and `/claude/v1`**: `/v1/messages`, `/v1/messages/count_tokens`, `/v1/models` (plus the upstream `/claude/v1/...` paths). Requests are converted from Anthropic Messages format to OpenAI `ChatCompletionRequest` and executed by the repo's OpenAI pipeline (`OpenAIService`, with its tool bridge, `tool_choice` and reasoning effort support), then converted back to Anthropic `message` / SSE responses (`tool_use`, `thinking`, `text`, `usage`, `stop_reason`).
- **WebChannel (`processSession`) transport for chat**: Gemini Web now serves Gemini 4 models (`Neon`, `Helium`, `Carbon`) over a WebChannel at `https://geminiweb-pa.clients6.google.com/v1/processSession`. The legacy `StreamGenerate` endpoint accepts requests for these modes but only sends 60-second heartbeats without answers. Chat generation uses WebChannel (`doWebChannelRequest` in `internal/modules/providers/gemini_webchannel.go`, adapted from `zexadev/gemini-web2api-go`) and sets the account slots required for Neon (`inner[49] = 40`) and Hydrogen/Carbon. Media and Canvas tools stay on `StreamGenerate`. Set `GEMINI_WEBCHANNEL=false` to fall back to legacy `StreamGenerate`.
- **Single API key**: set `API_KEY` (and `HOST=0.0.0.0` for LAN access). All `/claude`, `/v1`, `/openai` and `/gemini` routes require `Authorization: Bearer <API_KEY>` or `x-api-key: <API_KEY>`; `/health` stays public. `GEMINI_COOKIE_API_KEY` can be set to the same key for `POST /admin/cookies` hot cookie refresh.
- **Model names**: Gemini Web's picker labels map to codenames as follows on the tested account:
  - **Gemini 4 Neon** (`mode` 3): picker label "Deeper analysis" (public ID `gemini-deeper-analysis`). Aliases: `gemini-4-neon`, `neon`, `gemini-neon`. Listed in `/v1/models` as `gemini-4-neon`.
  - **Gemini 4 Helium**: picker label "Everyday help" (`gemini-everyday-help`) — fast model used for Claude Code's Haiku/background tasks.
  - **Gemini 4 Carbon**: picker label "Code & complex work" (`gemini-code-complex-work`).
  - Append `[1m]` to a model name (e.g. `gemini-4-neon[1m]`): the server strips `[1m]` before resolving, and Claude Code enables its 1,000,000-token context window for `[1m]` models.

## Running on macOS (LaunchAgent)

The LaunchAgent `~/Library/LaunchAgents/com.zhouchenh.gemini-web-to-api.plist` runs `bin/gemini-web-to-api` with `WorkingDirectory` set to this repo (so `.env` is loaded), `RunAtLoad` and `KeepAlive` enabled, listening on `0.0.0.0:4981`.

```bash
# Rebuild and restart after edits
GOTOOLCHAIN=auto go build -o bin/gemini-web-to-api ./cmd/server
launchctl kickstart -k gui/$(id -u)/com.zhouchenh.gemini-web-to-api

# Check status / logs
curl -s http://127.0.0.1:4981/health
tail -f logs/server.err.log
```

## Refreshing Gemini cookies from the dedicated Chrome profile

A project-local Chrome profile `.chrome-profile/` (gitignored) is launched with remote debugging on `127.0.0.1:9222`:

```bash
./scripts/start-gemini-chrome.sh   # opens Chrome at Gemini; sign in once if needed
node scripts/sync-cookies.mjs     # pulls cookies via CDP, updates .env, hot-pushes /admin/cookies
```

## Claude Code settings JSON

Generate a local settings file (mode `0600`, contains your `API_KEY`) from `.env`:

```bash
# For Claude Code running on this Mac:
node scripts/generate-claude-config.mjs --url http://127.0.0.1:4981
# For Claude Code on another machine on the LAN:
node scripts/generate-claude-config.mjs --url http://192.168.65.66:4981 --out claude-code.lan.settings.json

claude --settings /Users/zhouchenh/Projects/GitProjects/gemini-web-to-api-for-claude-code/claude-code.settings.json
```

Context and compaction math in Claude Code 2.1.x:

- `gemini-4-neon[1m]` matches `/\[1m\]/i`, so model context window = `1,000,000` tokens (Neon's native context is 1M tokens; do not set `CLAUDE_CODE_DISABLE_1M_CONTEXT`).
- `CLAUDE_CODE_MAX_OUTPUT_TOKENS: "64000"` matches Neon's 64K output class. Auto-compact reserves `min(maxOutputTokens, 20000) = 20000` tokens.
- `CLAUDE_CODE_AUTO_COMPACT_WINDOW` (and settings `autoCompactWindow`) = `900000` (allowed range 100,000–1,000,000). Auto-compact triggers at roughly `900000 - 20000 - 13000 ≈ 867,000` tokens, leaving headroom below 1M for the compaction summary. Hard blocking limit is about `1,000,000 - 20,000 - 3,000 = 977,000` tokens.
