# Execution Modes & Features

## Execution Modes: `print` vs `acp` (`acp-thin`) vs `acp-fat`

| Aspect | `mode: print` (default) | `mode: acp` / `mode: acp-thin` (upstream-aligned) | `mode: acp-fat` (fork extensions) |
| --- | --- | --- | --- |
| Process model | Spawns `agy --output-format json|stream-json` per request | Resident `agy acp` stdio process per enabled account home | Same shared resident `agy acp` pool |
| Prompt delivery | Piped to `stdin` with `--disable-slash-commands` | Inline JSON-RPC `session/new` + `session/prompt` | `session/new` (with `_meta.antigravity.systemPrompt.append`) / `session/resume` / `session/prompt` |
| Multi-turn reuse | Explicit `conversation_id` (`agy.v1.*`) via `--conversation` | In-memory transcript-fingerprinted cache (30m idle TTL, max 256) | In-memory cache + disk index (`acp-sessions.json`, 7d TTL / 2048 cap) + soft affinity (`acp-affinity.json`) |
| Oversized prompts | Private temp file (`stage`) or HTTP `413` (`error`) | Private temp file (`stage`), middle `trim`, or HTTP `413` (`error`) | `<workdir>/cpa-stage/<account>/turn-*/prompt.txt` (`stage`), middle `trim`, or HTTP `413` (`error`) |
| Client tools | `<function_calls>` (`<invoke>`/`<parameter>`) | `<function_calls>` (`<invoke>`/`<parameter>`) | `<function_calls>` (`<invoke>`/`<parameter>`) |
| Multimodal blocks | Current-turn `image_url` (`data:image/`, `https://`), `input_audio`, `video_url`/`input_video`, `file`/`input_file` (`@path`) | Images + `input_audio`, `file`/`input_file` (`resource_link`); current-turn video routes to `print` | Same as `acp-thin` |
| Thinking output | From `agy` response when present | Streaming `agent_thought_chunk` -> `reasoning_content` (non-streaming ignored) | `agent_thought_chunk` -> `reasoning_content` (streaming & non-streaming) |
| Inline `⚠` error guard | Enabled (`StreamGuard` + `PrintResultError`) | Enabled (`StreamGuard` + `ClassifyWarningReply`) | Enabled |
| System prompt sanitization | Off | Off | `sensitive_*` applied to `systemPrompt.append` |

- `mode: acp` is an alias for `mode: acp-thin`. Existing fork configs that rely on `cpa-stage`, `acp-sessions.json`, `acp-affinity.json`, `system_prompt_append`, `sensitive_*`, or non-streaming `reasoning_content` should set `mode: acp-fat`.
- Requests carrying a `conversation_id` or a video attachment (`video_url` / `input_video`) in the current turn (including tool-call continuations) run on `print` mode; a video from an earlier turn stays on ACP.
- Hot-reloading between `acp-thin` and `acp-fat` keeps the resident `agy acp` process running while clearing in-memory cached sessions (`CloseAllConvs`) so the two profiles never share a session.

### ACP Session Persistence & Soft Account Affinity (`acp-fat`)

- **Session resume (`acp-sessions.json`)**: Stored under `<user_cache_dir>/cliproxy-antigravity/acp-sessions.json` (7-day TTL, max 2048 entries). After idle eviction or proxy restart, follow-up turns attempt `session/resume` with the saved session ID and fall back to full replay only if `agy` rejects the resume.
- **Soft account affinity (`acp-affinity.json`)**: When `intercept.before` inspects an ACP follow-up transcript, it emits `X-AGY-ACP-Transcript` if a warm account home is recorded. The scheduler prefers that account to preserve Antigravity's prompt cache, and softly falls back to CLIProxyAPI's normal routing strategy if that account is cooled down or unavailable.
- **Transcript fingerprinting**: `ConvKey` hashes scope (account home, workdir, model, effort, `WebSearch` flag, `system_prompt_append` flag, sanitizer key), declared tools, normalized message roles/content/tool calls while ignoring whitespace differences, tool call IDs, and Magic Context tags (`§N§`).
- **`systemPrompt.append` split**: When `agy` advertises `agentCapabilities._meta.antigravity.systemPrompt.append` (cached per resolved `binary_path`) and `system_prompt_append` is `true`, the bridge preamble, client tool declarations, and leading `system`/`developer` messages go into `session/new` `_meta.antigravity.systemPrompt.append`, while mid-conversation `system` messages stay in chronological order inside the prompt. Under `max_prompt_action: error`, the combined `systemPrompt.append` + user prompt size is checked against `max_prompt_bytes`; under `max_prompt_action: stage`, an oversized `systemPrompt.append` logs a warning while small user prompts stay inline.

## Oversized Prompt Staging (`max_prompt_bytes`)

`agy` accepts roughly 190–198 KB of inline prompt and silently drops the tail beyond it, which loses the newest user turn. When a built prompt exceeds `max_prompt_bytes` (default `150000`):

- **`max_prompt_action: stage`** (default):
  - Control bytes and invalid UTF-8 are sanitized before writing.
  - In `print` and `acp` / `acp-thin` modes, the full prompt (or only new messages on a reused `acp-thin` session) is written to a private temp file (validated `0700` owned by the current user on Unix; under `%LOCALAPPDATA%` or user profile on Windows). In `acp-thin`, reading outside `workdir` still requires `agy`'s active permission mode to allow it (otherwise permission prompts are cancelled unless `dangerously_skip_permissions` is set).
  - In `acp-fat` mode, the full prompt (or oversized follow-up) is written under `<workdir>/cpa-stage/<account>/turn-*/prompt.txt` so `agy` can read it inside its session workdir without a permission prompt.
  - Abandoned `turn-*` directories older than 1 hour are swept automatically while active turn directories remain protected.
  - `agy` receives a short handoff prompt listing the exact `read_file` line/byte ranges to read in parallel in a single round (falling back to the short loop instruction if a file would require more than 64 calls).
  - In `print` and `acp-fat` modes, responses carry `X-AGY-Prompt-Bytes` / `X-AGY-Prompt-Staged` headers (including pre-stream SSE headers) and `agy_prompt_bytes` / `agy_prompt_staged_bytes` metadata. `acp-thin` reports `X-AGY-Prompt-Staged` / `agy_prompt_staged_bytes` on non-streaming responses and `EmptyResponseErrorForStaged` on empty staged replies. `acp-fat` also reports `X-AGY-ACP-Session` (`reuse`, `resume`, or `replay`) and `agy_acp_session` metadata.
- **`max_prompt_action: trim`**: in ACP modes (`acp-thin` and `acp-fat`), an oversized full prompt binary-searches for the fewest oldest middle messages to drop (keeping leading `system`/`developer` messages, the first user message, and the newest messages without orphaning `tool` results) and marks the gap. If trimming cannot fit or attachments are present, the full prompt is staged; follow-ups and `print` mode continue to stage.
- **`max_prompt_action: error`**: rejects oversized turns with non-retryable HTTP `413` (`request_scoped`) in both `print` and `acp` modes so clients compact before retrying.
- **`executor.count_tokens`**: always measures the full un-staged conversation without writing temp files or rejecting under `max_prompt_action: error`.
- **`stream_keepalive_interval`**: emits no-op streaming content deltas (`""`) every `15s` (default, minimum `2s`) after turn initialization so proxies do not drop long staged turns. On ACP cancellation the plugin waits up to 3s for the CLI's `cancelled` acknowledgement; a confirmed cancellation with no answer text and no staged prompts keeps the session for an exact retry of the same unanswered turn.
- **`acp_defer_stream_start`** (default `false`): delays initial ACP keepalives and buffers up to 64 KiB of leading `agent_thought_chunk` reasoning across `acp` / `acp-thin` and `acp-fat` until answer text or a validated tool call is ready, preserving CLIProxyAPI's early-failover window on quota, capacity, or malformed-tool errors.
- **`tool_call_repair_attempts`** (default `1`, range `0`–`5`, ACP only): when a tool reply is rejected before any answer text or calls are sent, even after reasoning or keepalives, the same ACP session receives a bounded correction turn that names only the rejection reason, never the raw arguments. Correction output is fully buffered, usage from all attempts is summed, and only a parsed tool call can replace the rejection; `0` disables repair.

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

When OpenAI `tools[]` are provided, the plugin injects the client tool contract at the top of the prompt and translates tool invocations into OpenAI `tool_calls` with `finish_reason: "tool_calls"`:

- **`<function_calls>` protocol**: the model emits an internal leading `<function_calls>` block containing `<invoke name="...">` and `<parameter name="...">value</parameter>` entries; the client API receives standard OpenAI JSON `tool_calls` (always serializing `index`, including `0` for strict streaming clients). Prior assistant `tool_calls` are replayed in `<function_calls>` format (falling back to verbatim JSON if arguments are undecodable).
- **Schema-aware parameter validation**: parameter names must be declared in the tool's `parameters.properties` and appear at most once per call. Top-level `type`, `enum`, `const`, `anyOf`, `oneOf`, and `allOf` constraints determine whether values decode as JSON scalars/containers or stay verbatim strings. If a complete JSON object or array parameter matching a container-only declared schema is missing its `</parameter>` end tag before the next parameter or `</invoke>`, the parser recovers it; free text, truncated JSON, wrong container kinds, duplicate/undeclared parameters, or invalid non-string values still cause a recognizable leading `<function_calls><invoke ...>` attempt to fail atomically with HTTP `502` `invalid_tool_call` (reason-only log, no raw arguments exposed). When a leading client tool-call block is followed by a simulated bridge turn (for example, a `role=tool` transcript header inside `<USER_REQUEST>`), the plugin rejects the entire reply rather than treating the model's claimed result as text or forwarding the original calls. Ordinary prose and closed examples followed by explanatory text remain plain text. Parameter tags are reserved (literal `</parameter>` cannot be escaped inside a value). At most one leading and one trailing line break (`LF` or `CRLF`) is trimmed from each value.
- **`tool_choice` support**: validates `auto`, `none`, `required`, and `{"type":"function","function":{"name":...}}` (returning HTTP `400` on invalid values or undeclared functions). `none` omits tool declarations and disables tool extraction; `required` and named function selection inject per-turn prompt directives (`function` restricts extraction to that tool) while keeping `acp-fat` session reuse stable across `tool_choice` changes.
- **Streaming prefix buffering & reconciliation**: `ToolStreamFilter` holds leading text while it may start a `<function_calls>` (or legacy ```` ```tool_calls ````) wrapper and reconciles the terminal response against held or delivered text.

## Web Search (`search_web`)

CLIProxyAPI drops built-in search tools when translating requests to Chat Completions, so the plugin inspects the untranslated `OriginalRequest` (including `{"request": {...}}` envelopes):

- **Supported declarations**: Gemini `googleSearch`, `google_search`, `googleSearchRetrieval`, and `google_search_retrieval`; OpenAI `web_search` / `web_search_*` (e.g. `web_search_preview`); and Anthropic `web_search_20250305`.
- **Opt-outs & unsupported limits**: OpenAI and Anthropic search tools honor `tool_choice: "none"` and `tool_choice: {"type": "none"}` (Gemini search declarations remain independent of `tool_choice`). Active OpenAI/Anthropic search tools specifying `max_uses`, `allowed_domains`, `blocked_domains`, or nested `filters` limits return HTTP `400` `request_scoped` because `agy` cannot enforce them.

- **Scoped `search_web` allowance**: the bridge preamble (or `_meta.antigravity.systemPrompt.append` in `mode: acp-fat`, or a per-turn note on resumed `print` sessions) permits `agy`'s built-in `search_web` tool and asks the model to cite source URLs in its response, while keeping filesystem, shell, editor, browser, and URL-fetching tools prohibited. Staged prompts preserve the single-file read restriction alongside `search_web`.
- **No extra permissions or global hooks**: `search_web` requires no `dangerously_skip_permissions` grant. Output stays `chat-completions` (translated back to the caller's protocol by CLIProxyAPI) without writing global `hooks.json` files into account homes.
- **ACP session isolation**: `ConvScope` includes the web-search state in both `acp` / `acp-thin` and `acp-fat` (in-memory and `acp-sessions.json`), so a search-enabled turn never continues a session opened with network tools disabled, and vice versa.

## Multimodal Attachments

- **Shared staging cache**: Audio, video, files, and print-mode images are staged under `<workdir>/.cliproxy_media/` (falling back to the system temp directory when `workdir` is empty; `0700` dir / `0600` files, 100 MiB max per audio/video/file, 20 MiB max per image, 256 MiB / 256 files cache cap, 24h expiry checked on subsequent staging). Remote HTTPS URLs undergo SSRF validation (blocking private/loopback/link-local IPs and unsafe redirects).
- **Routing & print-mode staging**: Current-turn `video_url` / `input_video` blocks (including ongoing tool-call continuations) route to `print` mode; earlier-turn video stays on ACP. In `print` mode, current-turn audio, video, and files are staged as `@path` mentions, and images accept only `data:image/` and `https://` URLs (never client-supplied local paths). Cache references stay held until `agy` exits, staged paths are listed explicitly under `Staged attachments:` and in oversized handoffs, and attachments are not fetched a second time when staging oversized prompts. Failed current attachments or missing current audio/video data degrade to `[Attachment unavailable]` without dropping text or other attachments (unresolved `file_id` blocks are ignored).
- **ACP & history replay**: In `acp` / `acp-thin` and `acp-fat`, images are sent as ACP image blocks and `input_audio` (raw base64 or data URL, including PCM16-to-WAV wrapping) and `file` / `input_file` blocks use `resource_link`. On a cold ACP replay (session miss or restart), earlier inline (base64/data URL) attachments are re-attached while earlier remote URLs and undecodable historical inline attachments degrade to `[Earlier ... not reloaded]` markers. `print` mode skips all historical non-image media and historical remote images while keeping historical inline `data:` images. `executor.count_tokens` and prompt previews never fetch or stage media.
- **ACP media read policy**: the prompt lists staged resource links under `Staged attachments:` on both initial and reused turns and instructs the model to read only those files. When a prompt exceeds `max_prompt_bytes` and is staged, the handoff names the request file and retains the same attachment list. Text-only requests keep the no-file-access policy. This is a prompt instruction, not a filesystem sandbox.
