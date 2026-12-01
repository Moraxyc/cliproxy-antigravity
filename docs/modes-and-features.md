# Execution Modes & Features

## `print` Mode vs `acp` Mode

| Aspect | `mode: print` (default) | `mode: acp` |
| --- | --- | --- |
| Process model | Spawns `agy --output-format json|stream-json` per request | Resident `agy acp` stdio process per enabled account home |
| Prompt delivery | Piped to `stdin` with `--disable-slash-commands` | JSON-RPC `session/new` / `session/resume` / `session/prompt` |
| Multi-turn reuse | Explicit `conversation_id` (`agy.v1.*`) via `--conversation` | Automatic transcript-fingerprinted session reuse (30m idle TTL, max 256 in-memory) + disk resume (`acp-sessions.json`) |
| Oversized staging | Private temp file (`0700` dir / `0600` file) | `<workdir>/cpa-stage/<account>/turn-*/prompt.txt` |
| Multimodal blocks | Images (`image_url`) | Images + `input_audio`, `video_url`/`input_video`, `file`/`input_file` |
| Thinking output | From `agy` response when present | `agent_thought_chunk` streamed as `reasoning_content` (excluded from tool parsing & fingerprints) |

Requests carrying a `conversation_id` stay on `print` mode even when `mode: acp` is configured.

### ACP Session Persistence & Soft Account Affinity

- **Session resume (`acp-sessions.json`)**: Stored under `<user_cache_dir>/cliproxy-antigravity/acp-sessions.json` (7-day TTL, max 2048 entries). After idle eviction or proxy restart, follow-up turns attempt `session/resume` with the saved session ID and fall back to full replay only if `agy` rejects the resume.
- **Soft account affinity (`acp-affinity.json`)**: When `intercept.before` inspects an ACP follow-up transcript, it emits `X-AGY-ACP-Transcript` if a warm account home is recorded. The scheduler prefers that account to preserve Antigravity's prompt cache, and softly falls back to CLIProxyAPI's normal routing strategy if that account is cooled down or unavailable.
- **Transcript fingerprinting**: `ConvKey` hashes scope (account home, workdir, model, effort, `system_prompt_append` flag, sanitizer key, `tool_call_format`), declared tools, normalized message roles/content/tool calls while ignoring whitespace differences, tool call IDs, and Magic Context tags (`§N§`).
- **`systemPrompt.append` split**: When `agy` advertises `agentCapabilities._meta.antigravity.systemPrompt.append` and `system_prompt_append` is `true`, the bridge preamble, client tool declarations, and leading `system`/`developer` messages go into `session/new` `_meta.antigravity.systemPrompt.append`, while mid-conversation `system` messages stay in chronological order inside the prompt.

## Oversized Prompt Staging (`max_prompt_bytes`)

`agy` accepts roughly 190–198 KB of inline prompt and silently drops the tail beyond it, which loses the newest user turn. When a built prompt exceeds `max_prompt_bytes` (default `150000`):

- **`max_prompt_action: stage`** (default):
  - Control bytes and invalid UTF-8 are sanitized before writing.
  - In `print` mode, the full prompt is written to a private temp file (validated `0700` owned by the current user on Unix; under `%LOCALAPPDATA%` or user profile on Windows).
  - In `acp` mode, the full prompt (or oversized follow-up) is written under `<workdir>/cpa-stage/<account>/turn-*/prompt.txt` so `agy` can read it inside its session workdir without a permission prompt. Stale `turn-*` directories older than 1 hour are swept automatically.
  - `agy` receives a short handoff prompt instructing it to read only that single file in full.
  - Responses carry `X-AGY-Prompt-Bytes` / `X-AGY-Prompt-Staged` headers (on `print` mode) and `agy_prompt_bytes` / `agy_prompt_staged_bytes` metadata.
- **`max_prompt_action: error`**: rejects oversized turns with non-retryable HTTP `413` (`request_scoped`) in both `print` and `acp` modes so clients compact before retrying.
- **`executor.count_tokens`**: always measures the full un-staged conversation without writing temp files or rejecting under `max_prompt_action: error`.
- **`stream_keepalive_interval`**: emits no-op streaming content deltas (`""`) every `15s` (default) after turn initialization so proxies do not drop long staged turns.

## Conversation Resumption & Handoff (`print` Mode)

Save `conversation_id` from a JSON response (or the final streaming chunk / `X-AGY-Conversation-ID` header) and pass it back in the JSON body (`conversation_id`) or `X-AGY-Conversation-ID` header to resume on the same account:

```bash
curl http://127.0.0.1:8317/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer YOUR_CLIPROXY_API_KEY' \
  -d '{
    "model": "agy/gemini-3.8-flash-high",
    "conversation_id": "YOUR_PREVIOUS_CONVERSATION_ID",
    "messages": [{"role": "user", "content": "What was the previous answer?"}]
  }'
```

- Account-bound IDs (`agy.v1.*`) are HMAC-signed using `<user_config_dir>/cliproxy-antigravity/conversation.key`. Preserve that key file and account homes across moves if existing IDs must stay valid.
- Resumes never cross accounts silently. To move a conversation onto a different eligible account, send `X-AGY-Continue-On-Another-Account: true` along with either prior `messages` or an `agy_replay_summary` plus the new user turn, then save the replacement `conversation_id` and drop the handoff header on subsequent turns.
- CLIProxyAPI activates one scheduler plugin at a time; Antigravity's scheduler must be active for reliable account pinning on native resumes and handoffs.

## Client-Side Tool Calling

When OpenAI `tools[]` are provided (up to the first 20 tools are forwarded to keep schemas bounded), the plugin injects the client tool contract at the top of the prompt and translates tool invocations into OpenAI `tool_calls` with `finish_reason: "tool_calls"`:

- **`tool_call_format: tag`** (default): instructs `agy` to emit `<tool_call name="..."><arg name="...">raw value</arg></tool_call>` blocks without JSON escaping inside argument values.
- **`tool_call_format: json`**: instructs `agy` to emit fenced ```` ```tool_calls ```` JSON arrays, backed by a repair/normalization parser for common malformed JSON and variant fences.
- **Streaming fence buffering**: `toolStreamFilter` holds back text that may start a `<tool_call>` or fenced tool-call block, emitting plain prose cleanly and suppressing false triggers inside `agent_thought_chunk`.

## Multimodal Attachments

- **Images (`image_url`)**: base64 data URLs (and local paths inside `workdir`) are decoded and cached under `<workdir>/.cliproxy_cache/images/` (`0700` dir / `0600` files) in both `print` and `acp` modes.
- **Audio, Video & Files (`acp` mode)**: `input_audio` (including PCM16-to-WAV wrapping), `video_url` / `input_video`, and `file` / `input_file` blocks are materialized into `<workdir>/.cliproxy_media/` and passed as `resource_link` blocks (100 MiB max per file, 256 MiB / 256 files cache cap). Remote URLs undergo SSRF validation (blocking private/loopback/link-local IPs and unsafe redirects).
