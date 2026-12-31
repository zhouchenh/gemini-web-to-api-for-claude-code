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


## Canonical model IDs and multi-turn continuation (v2)

- Canonical model IDs in `/v1/models` and responses are now family IDs: `gemini-4-neon` (UI label "Deeper analysis"), `gemini-4-helium` ("Everyday help"), `gemini-4-carbon` ("Code & complex work"), and `gemini-auto`. UI label IDs (`gemini-deeper-analysis`, `gemini-everyday-help`, `gemini-code-complex-work`), short names (`neon`), and internal hex model IDs remain accepted as aliases. Append `[1m]` to any of them (e.g. `gemini-4-neon[1m]`) for Claude Code's 1M context window.
- **Multi-turn continuation:** Claude `/v1/messages` keeps an in-memory session map keyed by Anthropic `metadata.user_id` (falling back to first user message) + model. Follow-up requests that extend the same user-message history continue the existing Gemini chat via `inner[2] = [cid, rid, rcid, ..., tok26]` and `inner[17] = [[turn]]`, sending only the delta messages (without repeating the system prompt) instead of pasting the whole transcript into a brand-new chat. History resets such as `/compact` or `/clear` (mismatched user-message prefix) automatically start a fresh Gemini chat; failed continuations also fall back to one fresh-chat attempt.

## Side-by-side v2 test instance on port 4982

The original server on port 4981 (binary `bin/gemini-web-to-api`, LaunchAgent `com.zhouchenh.gemini-web-to-api`) is left untouched. The updated build runs separately as:

- Binary: `bin/gemini-web-to-api-v2`
- LaunchAgent: `com.zhouchenh.gemini-web-to-api-4982` (`WorkingDirectory` = `.runtime-4982`, own `.env` and `.cookies`, `PORT=4982`, same `API_KEY` as `.env`, `GEMINI_MAX_CONCURRENT=2`, 300–900 ms pacing)
- Claude Code settings for it: `claude-code-4982.settings.json` (base URL `http://127.0.0.1:4982` or `http://192.168.65.66:4982`)


## Multi-chat and parallel multi-agent execution (v3, port 4983)

- **Isolated multi-chat sessions:** `ClaudeService` keeps a branch store keyed by explicit `conversation_id` (or header `X-Conversation-Id`), else `metadata.user_id` (or `X-Claude-Code-Session-Id` / `X-Session-Id`), else first user message. Each branch maps to its own Gemini `cid` and tracks its own turn counter, `tok26`, and the assistant reply fingerprint it produced. Requests only continue a branch when both the user-turn prefix and the preceding assistant reply match — so parallel subagents that share `metadata.user_id` get separate Gemini chats and never interleave into one another's history. `/compact` or history edits start a new branch automatically.
- **Persistence:** Branch state is atomically persisted to `.cookies/claude-sessions.json` inside the server's working directory (override with `CLAUDE_SESSIONS_FILE`), so chat bindings survive restarts of that server.
- **Lease-based parallelism:** `store.acquire` leases an idle branch for the duration of a turn; different chats hold different branches and generate in parallel without a store-wide lock. Set `GEMINI_MAX_CONCURRENT` (e.g. `6`) and modest `GEMINI_MIN_GAP_MS`/`MAX_GAP_MS` for parallel multi-agent runs.
- **Inspect active chats:** `GET /v1/chats` (also `/claude/v1/chats`, same API-key auth) returns active branches with `gemini_cid`, `turn`, `in_use`, `model`, and `user_turns`.

### v3 test instance on port 4983

Runs `bin/gemini-web-to-api-v3` via LaunchAgent `com.zhouchenh.gemini-web-to-api-4983` with isolated working directory `.runtime-4983/` (`PORT=4983`, same `API_KEY`, `GEMINI_MAX_CONCURRENT=6`, 100–300 ms pacing). Settings for it: `claude-code-4983.settings.json`.

Verified on this account:
- 4 parallel chats sharing one `user_id`: 4 distinct Gemini chats, Phase 1 wall 19.8s vs 60.0s sum of individual calls; all 4 follow-up recalls correct in 11.6s wall.
- 2 parallel real `claude -p` CLI processes (Neon, 3 turns each with Read tool calls): both exit 0 in 41s wall total, each returning its own file's secret (`ORCHID_111` / `TULIP_222`), on separate Gemini `cid`s.


## v4: live SSE streaming, auto fast-routing, and WebChannel permission self-heal (port 4984)

- **Stale-cookie status 7 (`The caller does not have permission`) fixed:** Google invalidates older `__Secure-1PSIDTS` values as cookies rotate (e.g. when Chrome also refreshes the session), and `processSession` responds with gRPC `PERMISSION_DENIED` code 7. Earlier builds mapped code 7 to HTTP 502 and retried 3 times per request forever with the same stale cookies and a 6h-cached API key/server token. v4:
  - Maps `processSession` code 7 to HTTP **403** and code 16 to **401**, invalidates cached WebChannel config on permission errors, and caches WebChannel config for only **30 minutes**.
  - On 401/403 from `processSession`, refreshes session cookies from Gemini (`recoverWebChannelSession`, serialized on `sessionMu` so concurrent callers share one refresh) and retries **once** immediately. Only if that fails returns `UpstreamPermissionError`, surfaced by `/v1/messages` as **HTTP 403 `permission_error`** instead of looping 3 retries per call.
- **Live SSE streaming:** `/v1/messages` with `stream: true` now emits text/thinking deltas as Gemini WebChannel frames arrive (`WithLineCallback` → `OpenAIService` → `ClaudeService` block state machine). Tool-bridge JSON envelopes are never leaked as text — thinking summaries stream live during tool turns and final `text` / `tool_use` blocks are emitted cleanly. Session continuation applies to streaming requests too.
- **Smart fast routing (`GEMINI_AUTO_ROUTE_SIMPLE`):** when enabled, tool-free prompts under ~8,000 characters that request a Neon model are routed to `gemini-4-helium` for roughly 2× faster answers; models containing `haiku` map to `gemini-4-helium`.

### v4 instance on port 4984

Runs `bin/gemini-web-to-api-v4` via LaunchAgent `com.zhouchenh.gemini-web-to-api-4984` with isolated `.runtime-4984/` (`PORT=4984`, same `API_KEY`, fresh cookies, `GEMINI_AUTO_ROUTE_SIMPLE=true`, `GEMINI_MAX_CONCURRENT=6`, `GEMINI_MAX_RETRIES=2`). Settings: `claude-code-4984.settings.json`.


## Neon speed optimizations on 4984 (latest)

- Compact continuation tool-bridge header and minified schemas (drops `$schema`/`additionalProperties`/`title`) on follow-up turns of an existing Gemini chat; first-turn bridge prompt is unchanged.
- Tool-bridge retry budget configurable via `GEMINI_TOOL_BRIDGE_MAX_ATTEMPTS` (set to `2` on 4984 instead of 3).
- Live clean `"content"` text streaming during tool-enabled prose replies via an incremental JSON-string boundary extractor (streams exact decoded text while never leaking bridge JSON syntax or partial escapes; tool_calls envelopes still emit `tool_use` blocks only).
- Verified: thinking wire value 1 is already Neon's fastest mode (wire 0 measured slower, ~10.8s vs ~9.0s committed); Neon's ~10–13s thinking prefill remains Google's floor on Neon.


## Long-conversation limits and model-routing honesty (2026-12-31 fix)

- Silent Neon→Helium auto-routing is disabled by default and set to `GEMINI_AUTO_ROUTE_SIMPLE=false` on port 4984. An explicit `gemini-4-neon` request always runs on Neon (`gemini-4-neon` in response `model`); Haiku model names still map to `gemini-4-helium`.
- Gemini Web inline prompt limit on Ultra is ~700–780 KB of body text: above that Google can silently drop the prompt (HTTP 200 with generic greeting) or return bare `[3]` INVALID_ARGUMENT, while paid total context tops out around ~900k tokens. Full-history / new-chat prompts larger than **600 KB** are now uploaded as a `conversation_history.txt` attachment (with the latest user request also included inline) instead of sent inline; above 5 MB the server returns a clean local error ID asking to compact.
- Recommended Claude Code `autoCompactWindow` on 4984 settings is now **700,000** (`CLAUDE_CODE_AUTO_COMPACT_WINDOW: "700000"`), triggering compaction around ~667k tokens so native chats compact well before Gemini Web's ~900k context ceiling. Raise turn timeouts on 4984: WebChannel 8 min, HTTP handler 10 min for slow big-context turns.
