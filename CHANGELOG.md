# Changelog

All notable changes to this project will be documented here.

## [Unreleased]

## [0.19.0] - 2027-01-02

### Added

- Select XML client tools with `acp_tool_protocol: xml` in either ACP profile. Native stdio MCP remains the default.
- Set `acp_recovery_timeout` to give XML streams a shared deadline for replay, confirmation and repair. Enable `acp_repair_parameter_tags` for local tag repair. Both options default to off (#110).

### Changed

- Disable ACP telemetry, cache worker models for one hour and refresh them on session resume.
- Skip background usage checks during account cooldowns and full quota exhaustion. Back off for 15 minutes after terminal usage errors.
- Align with CLIProxyAPI `v8.2.0`. Use the v8 plugin quota and model refresh endpoints. The host still serves plugin-owned `/v0/management/agy/*` routes. ABI v2 is unchanged. Keep schema `v13` (`v12` fallback) because the plugin does not implement session binding (`v14`–`v16`).

### Fixed

- Recognize a completed upstream idle timeout before deciding whether to replay an XML stream. Retry at most once before output, with no native tool activity. Local timeouts never trigger this replay (#110).
- Give intercepted MCP calls time to finish before sending a fallback `session/cancel`.

## [0.18.0] - 2026-12-29

### Added

- `deny_native_tools` (opt-in, print-routed runs): passes `agy` a per-run `permissions.deny` list for its shell, file-write, MCP, and URL-fetch tools so an accidental native tool call returns a tool error the model can recover from instead of cancelling the turn (#107).
- `skills/cpa-image-gen`: stdlib-only agent skill for generating and editing raster images through a CPA server's `nano-banana` endpoint (#112).
- Keep the ACP session once per lineage after a rejected client tool batch across `acp-thin` and `acp-fat`, so exact retries, partial-text continuations, and client failure notices (`failure_reuse` / `failure_notice_reuse`) reuse the warm session instead of replaying full history (#110).
- Cache replay miss diagnostics (`worker_evictions`, `replay_reason`, `divergence`, `divergence_index`, `divergence_hash`) in `acp_cache_metrics_file` and `active` in-flight checkpoints in `acp-sessions.json` (#110).

### Changed

- Rejected ACP client tool calls now return HTTP `422` (`invalid_tool_call`) instead of `502`, avoiding host credential cooldowns and cross-account retries on malformed tool output (#110).
- Reported ACP `usage` covers only the newest turn, excluding hidden empty-continuation and tool-repair turns from client quota/cost accounting while logging cumulative usage when `acp_cache_metrics_file` is enabled (#110).
- Align the documented host baseline with CLIProxyAPI `v8.1.40`. Host credential `last_refresh` and pool cooldown updates preserve the plugin RPC and ABI v2 contracts. Keep schema `v13` (`v12` fallback) because the plugin does not implement session binding (`v14`–`v16`). Upstream XML-only tool recovery options (`acp_recovery_timeout`, `acp_repair_parameter_tags`) and `acp_session_index_file` are omitted because this fork uses native MCP client tools and `acp-sessions.json`.

### Fixed

- Wait up to 5 seconds (`acpSettleWindow`) before stopping a worker that just finished a turn on eviction, reload, or shutdown so `agy` finishes persisting turns for `session/resume` (#110).
- Image generation quota exhaustion from `image-generator` (text or RPC error) now returns retryable HTTP `429` `agy_rate_limit` with `retry_after_seconds=0` (model-scoped, no internal retry, no account-wide cooldown), and upstream capacity errors return retryable HTTP `503` `agy_service_unavailable` (#110).
- Match plural `resets after` duration hints alongside `reset after` and `resets in` (#110).
- An empty print-mode turn now names the native tool `agy` soft-denied (from `denied_actions`) instead of blaming the staged prompt read when the prompt was staged, and suggests `deny_native_tools` only for tools that option covers (#107).

## [0.17.0] - 2026-12-22

### Added

- Opt-in `nano-banana` image generation and editing in ACP modes (#105).
- Native ACP client tools via the bundled `cliproxy-antigravity-mcp` helper. Put it on PATH. Workers reuse equivalent tool registrations. Print mode rejects client tools with HTTP 400.

### Fixed

- Continue empty ACP replies once by default and classify executor idle timeout banners as retryable HTTP 504 (#104). Tool correction has a separate budget, now one attempt by default.
- Encode ABI v2 streaming payloads as bytes and quota values as floats. Match Gemini quota labels to native model IDs.

- Align with CLIProxyAPI v8.1.35: classify MONETIZATION_DENIED as account billing and reserve host.model.catalog (ABI v2 method 23). Keep schema v13 (v12 fallback) because session binding is not implemented.

## [0.16.0] - 2026-12-19

### Fixed

- ACP cancellation now waits up to 3s for the CLI's `cancelled` acknowledgement before releasing the reply, and a confirmed cancellation with no answer text, no staged prompts, and prior assistant history keeps the session for an exact retry of the same unanswered turn. Retry keys now hash the unanswered turn's content verbatim so whitespace edits do not reuse it. `stream_keepalive_interval` minimum lowered from 15s to 2s (#89).
- Rejected client tool calls on ACP now get up to `tool_call_repair_attempts` (default 2, 0–5) same-session correction turns before any answer text or calls are sent, buffering correction output and summing usage. The successful worker stays reserved across repair turns so worker eviction cannot drop the session, and an expired deadline maps to retryable `agy_timeout` (504) (#88).
- A leading client tool-call block followed by a simulated bridge turn (such as a `role=tool` or `role=user` transcript header inside `<USER_REQUEST>`, or a repeated client-tools trailer) is now rejected as `invalid_tool_call` instead of being forwarded or treated as reply text. Tool instructions tell the model to stop at `</function_calls>` and never simulate tool results or client turns (#101).
- `enforce_limits` now checks the shared quota before generation on a cold or invalidated cache, waiting up to 750 ms for a single usage probe while an aged snapshot is served and refreshed in the background. Group matching uses only the explicit `Models within this group:` list with effort and thinking suffixes ignored, so ambiguous or prefix-only matches and unconfirmed buckets are never blocked, and a generation rate-limit error invalidates only its account (#93).
- With `auto_disable_tos` enabled, a Terms-of-Service banner without a structured suspension reason still never disables an account. It now returns an error noting that the account was left enabled for manual review and logs the account home; a stderr banner beside a reasonless `AGY_ERROR` is flagged the same way, and with the option off it no longer replaces a structured quota error (#91).
- The standalone `⚠ NOT_FOUND (code 404): Requested entity was not found.` ACP/print warning banner is now classified as retryable `502` `agy_upstream_not_found`, while ACP streams release the banner hold as soon as non-space reply text follows it and prose mentioning a 404 stays an ordinary reply (#92).
- ACP reused and resumed sessions now grant read access to staged audio and document `resource_link` attachments: follow-up prompts list the staged attachment paths under `Staged attachments:`, oversized follow-up handoffs keep the same attachment scope, and the staged read policy is applied when attachments are present (#95).

### Changed

- Added native plugin ABI v2 (`cliproxy_plugin_init_v2`) with the binary frame codec and host-callback bridge while keeping the v1 table export for older hosts. Plugin RPC schema negotiation remains capped at `v13` with `v12` fallback for versionless hosts.
- Aligned error classification, model resolution, and the documented host baseline with CLIProxyAPI `v8.1.31`:
  - Untyped strict Google RPC denials (hard-billing, policy, validation, and authentication reasons without `@type`) are classified instead of ignored, with CLIProxyAPI's denial priority.
  - `AI_POLICY_REQUIRED` `pa_id`/`paId` metadata is surfaced on `agy_permission_denied` responses.
  - Bare Gemini family IDs (for example `gemini-4-neon`) resolve to concrete suffixed variants using the requested thinking level first and CLIProxyAPI's default variant order otherwise, across print and ACP modes; discovered `-minimal` variants advertise `minimal` effort.
  - Synthesized bare-family entries no longer emit a native agy model mapping, and a directly listed base model now always wins over its variants.

## [0.14.0] - 2026-12-14

### Added

- `acp_defer_stream_start` (default `false`): in ACP streams (`acp` / `acp-thin` and `acp-fat`), delays initial keepalives and buffers up to 64 KiB of initial reasoning until the first answer text or a validated tool call, letting CLIProxyAPI fail over on early capacity, quota, or malformed tool-call errors before any payload is sent. Above 64 KiB of reasoning, normal streaming resumes (#87).

### Changed

- Aligned `ModelLimits` and `ModelModalities` with CLIProxyAPI `v8.1.25`: separated Claude 3.x (`128k`/`8192`), 4.x (`200k`/`64k`, `claude-opus-4-1*` `32k`), and 5.x+ (`1M`/`128k`) limits, added `audio`/`video` input modalities for `gemini-*`, restricted `gpt-oss-*` input modalities to `text`, and handled `imagen-*` / `*-image*` models without assuming text-only output.

### Fixed

- Aligned Google `ErrorInfo` strict denial reasons (`CONSUMER_INVALID`, `ACCOUNT_STATE_INVALID`, `USER_PROJECT_DENIED`, `INELIGIBLE_ACCOUNT`, `INELIGIBLE_BYOM_DOWNGRADE`, `ACCOUNT_NOT_ELIGIBLE_FOR_FREE_TIER`, `GEMINI_ENTERPRISE_LICENSE_*`), typed `service_suspended_enforcement_id` metadata ToS detection, and spend-cap/free-tier/enterprise credit exhaustion reasons (`*_SPEND_CAP_*`, `*_SPEND_LIMIT_*`, `FREE_TIER_LIMIT_*`, `GEMINI_ENTERPRISE_USER_QUOTA_*`) with CLIProxyAPI `v8.1.25`.

## [0.13.0] - 2026-12-13

### Added

- OpenAI (`web_search`, `web_search_*`) and Anthropic (`web_search_20250305`) built-in web search tools now enable `agy`'s `search_web` alongside Gemini `googleSearch`, respecting string and object `tool_choice: none` opt-outs. Active search tools declaring `max_uses`, `allowed_domains`, `blocked_domains`, or nested `filters` limits return HTTP `400` `request_scoped` across `execute`, `execute_stream`, and `count_tokens` (#83).
- Aligned print and ACP multimodal attachment handling (#82):
  - Current-turn video (`video_url` / `input_video`, including tool-call continuations) routes to `print` mode; historical video before the last non-tool assistant reply stays on ACP.
  - Print mode stages only current-turn audio, video, and file attachments (with `data:image/` and `https://` images staged in the shared ref-counted `.cliproxy_media` cache), lists staged paths explicitly under `Staged attachments:` and in oversized handoffs, and degrades failed current attachments or missing audio/video data to `[Attachment unavailable]` without dropping text or other attachments.
  - Cold ACP replays (`acp-thin` and `acp-fat`, split and non-split) re-attach earlier inline (base64/data URL) audio, video, and file blocks, replace earlier remote URLs and undecodable historical inline attachments (including bad historical inline images) with `not reloaded` markers, and preserve the current-turn media boundary across `max_prompt_action: trim`.
  - Preview builds and `executor.count_tokens` are side-effect-free (no media staging, remote downloads, or held cache refs).

### Changed

- Negotiated plugin RPC schema version up to `v13` (`plugin.register` / `plugin.reconfigure`) for CLIProxyAPI `v8.1.21`–`v8.1.24`, falling back to `v12` when the host reports no schema version so older hosts keep working.
- Prior assistant tool calls without an `id` are replayed in the prompt transcript with a deterministic `call_N` id, and the following id-less tool result carries the same `tool_call_id`, in `print`, `acp` / `acp-thin`, and `acp-fat`. ACP follow-up prompts now replay prior tool calls like the full-prompt builders.

### Fixed

- Recognized accounts signed in with `agy` 1.5.30+ by preferring nonempty `antigravity-oauth-token-unified`, falling back to `antigravity-oauth-token`, ignoring the unified session sidecar, and falling back to `settings.json` rather than a stale legacy email when the unified token has no email (#85).
- Recovered missing `</parameter>` end tags for complete JSON object/array client tool arguments matching container-only schema kinds, while still rejecting free text, truncated JSON, and unsafe delimiter cases atomically with HTTP `502` `invalid_tool_call` and reason-only logs (#84).
- Kept mixed HTTP `403` policy denials (such as `AI_POLICY_REQUIRED`, `UNSUPPORTED_CLIENT`, `ACCOUNT_SUSPENDED`, or an earlier `TOS_VIOLATION` record) terminal instead of downgrading them into retryable `validation_required` failover, aligning with CLIProxyAPI `v8.1.24` (#9029).

## [0.12.0] - 2026-12-09

### Added

- Negotiated plugin RPC schema version up to `v12` (`plugin.register` / `plugin.reconfigure`) for CLIProxyAPI `v8.1.19` while remaining backward-compatible with `v11` and earlier hosts.
- Added opt-in `strip_client_metadata` config option to strip standalone `x-anthropic-billing-header:`, `anthropic-version:`, and `anthropic-beta:` lines from `system` and `developer` messages across `print`, `acp` / `acp-thin`, `acp-fat` (including transcript affinity fingerprints), and `count_tokens` (#75).
- Added opt-in `auto_disable_tos` for host-owned credential disabling (`host.auth.save`) on structured `TOS_VIOLATION` / `SERVICE_SUSPENDED` rejections with silent retryable `503` (`agy_tos_disabled`) failover once confirmed, plus `auto_disable_invalid_license` and `model_api_max_retries` (`AGY_CLI_MODEL_API_MAX_RETRIES`) (#56, #61, #68).
- Added license-scoped account cooldown (`agy_account_cooling`) that pauses only accounts with retryable invalid-license errors and retires their ACP workers while keeping quota errors model/group-scoped (#61, #68).
- Added email search filtering, `reloadAfterLoad` login-completion guard, and persistent page-size selector to the Antigravity accounts page (#63).
- Exposed `X-AGY-ACP-Session` (`reuse`, `resume`, or `replay`) and `agy_acp_session` metadata in `acp-fat`, along with `X-AGY-Prompt-Bytes`, `X-AGY-Prompt-Staged`, `agy_prompt_bytes`, and `agy_prompt_staged_bytes` on non-streaming and pre-stream SSE responses.
- Added OpenAI `tool_choice` support (`auto`, `none`, `required`, and `{"type":"function","function":{"name":...}}`) with HTTP `400` validation, per-turn prompt directives that preserve `acp-fat` session reuse, and filtered tool-call extraction.
- Added `HostLog` warnings when `acp` rejects `session/request_permission` requests, and returned `EmptyResponseErrorForStaged` diagnostics when staged ACP turns return empty output.

### Changed

- Tightened `StreamGuard` across `print`, `acp` / `acp-thin`, and `acp-fat` to hold only unresolved prefixes of known `⚠` upstream banners (including split Unicode whitespace and partial UTF-8) while streaming ordinary warning-led answers immediately, and anchored capacity/license/eligibility/ToS banners to upstream wording (#56, #68, #79).
- Distinguished missing (`404`), unreadable (`500`), invalid (`400`), and unsigned-in (`200` with error) auth files in `/v0/management/agy/limits?file=...` and unified lazy/eager account limit mapping via `applyAccountLimits` (#63).
- Reserved ACP pool worker slots for concurrent startup waiters under `acpPool.Lock` and retired temporary startup clients in `RetireAccount` (#61, #68).
- Coalesced `acp-sessions.json` and `acp-affinity.json` writes with a 1-second debounce (flushed on `CloseAll`, `RetireAll`, and `Drain`), removing repeated synchronous disk rewrites per turn.
- Cached `systemPrompt.append` capability per resolved `agy` binary path, raised the `acpClient` `readLoop` scanner limit to 32 MB, enforced combined `systemPrompt.append` + user prompt size under `max_prompt_action: error`, and avoided double JSON decoding in `ConversationRoutingHeaders` when `acp-fat` affinity is active.

### Fixed

- Always serialized `tool_calls[].index` (including `0`) in Chat Completions responses and SSE streams for strict OpenAI streaming clients (#78).
- Returned HTTP `502` `invalid_tool_call` (without exposing raw argument contents or retaining ACP sessions) when a leading `<function_calls><invoke ...>` attempt fails parameter or schema validation, while leaving ordinary prose and closed examples as text (#81).
- Prevented contradictory license/eligibility banners or plain-text ToS banners from triggering permanent credential disables (#68).
- Preserved silent ACP stream retries when leading deltas were buffered by `StreamGuard` or `ToolStreamFilter` and no SSE chunk had been emitted yet, resetting stream filter state before retry.

## [0.10.0] - 2026-12-08

### Added

- Gemini requests declaring Google Search (`googleSearch`, `google_search`, `googleSearchRetrieval`, or `google_search_retrieval` in `OriginalRequest`, including Gemini CLI's `{"request": {...}}` envelope) now permit `agy`'s built-in `search_web` tool in the prompt and isolate ACP sessions with `\x00web-search` in `ConvScope` across `acp-thin` and `acp-fat`, while keeping `ExecutorOutputFormats` on `chat-completions` without writing global `hooks.json` files (adapted from #66, by @seiry).

### Fixed

- Unified client-side tool calling across `print`, `acp` / `acp-thin`, and `acp-fat` on Anthropic's verbatim `<function_calls>` (`<invoke>`/`<parameter>`) format with top-level JSON Schema broad-kind validation (object, array, or scalar; clients still validate exact scalar types and nested values) and tag-format assistant `tool_calls` history replay (#53, by @maxdewald).
- Quota fetches (`agy usage`) now detect `VALIDATION_REQUIRED` challenges on both `stdout` and `stderr` (including exit `0` and JSON decode failures), trace validated Google continuation URLs, supersede stale cached quota in `quota.fetch` with non-retryable HTTP `403` (`agy_validation_required`), and expose `code` and `verification_url` in `/v0/management/agy/{accounts,limits}` and the accounts page UI (#73).
- Aligned Antigravity `429` balance-exhaustion classification with CLIProxyAPI `v8.1.18` (`INSUFFICIENT_G1_CREDITS_BALANCE`, `PREPAID_BALANCE_EXHAUSTED`, `PREPAID_BALANCE_EXCEEDED`, `INSUFFICIENT_CREDITS`, `CREDITS_EXHAUSTED`, plus prepaid/credits phrases in both CLI errors and ACP inline `⚠` banners), skipping single-model-group runtime exhaustion when `CredentialScoped` is set.
- Fixed `ExtractRetryAfterSeconds` to handle quote/bracket boundaries and decimal durations without truncating, and to take the maximum retry delay across multiple reset hints in the same `429` error.

### Removed

- Removed the `tool_call_format` config option, the model-side JSON tool-call parser, and the legacy `<tool_call><arg>` protocol (#53). Start a fresh ACP session if a session primed before the upgrade keeps emitting the previous format.

## [0.9.0] - 2026-12-07

### Added

- `acp-thin` (`mode: acp` / `acp-thin`) now streams `agent_thought_chunk` reasoning summaries as `reasoning_content`, aligning with upstream (#50). Non-streaming turns in `acp-thin` continue to ignore thought chunks.
- `max_prompt_action: trim`: in ACP modes (`acp-thin` and `acp-fat`), an oversized full prompt drops the oldest middle messages (after leading `system`/`developer` messages and the first user message, keeping tool call/result pairs intact) and marks the gap, falling back to staging when that cannot fit or attachments are present (#71, based on #48 by @Skeptomenos). Follow-ups and `mode: print` continue to stage.
- `acp_session_idle_ttl`, `acp_oneshot_session_ttl`, and `acp_session_cache_size` now enforce expiry on `TakeConv` lookup, close expired sessions outside the cache lock, track the cache cap under the lock, and apply a lowered `acp_session_cache_size` immediately on config reload (#69, based on #47 by @Skeptomenos).

### Changed

- Staged prompts are now read in one round: handoff prompts in `print`, `acp-thin`, and `acp-fat` (including split system prompts and staged follow-ups) list the exact `read_file` line/byte ranges and instruct `agy` to issue them in parallel, falling back to the short instruction above 64 calls (#67).

### Fixed

- `mode: acp` (`acp-thin` and `acp-fat`): an empty assistant reply on a turn with prior history (unless a fresh session received a staged full prompt) keeps the in-memory session under the full submitted transcript fingerprint so only an exact retry continues it with a short resend note (#70, based on #46 by @Skeptomenos).

## [0.8.0] - 2026-12-05

### Changed

- Fetch account quotas with the official `agy usage --json` command. Older CLI builds that reject the subcommand fall back to the read-only `/usage` command (#62).

### Fixed

- `mode: acp` (`acp-thin`) now honors `max_prompt_action: stage` (the default): a prompt over `max_prompt_bytes` is written to a private temp file that `agy` reads in full instead of being sent inline where `agy` drops its tail. Reused sessions stay reused and stage only the new messages; non-streaming responses report `X-AGY-Prompt-Staged` / `agy_prompt_staged_bytes` and empty staged replies return `EmptyResponseErrorForStaged` (#57).
- The 1-hour cleanup sweep of abandoned staged prompts no longer removes turn directories of turns still running (`print_timeout` above `1h`), covering both private temp staging (`print` / `acp-thin`) and `cpa-stage/` (`acp-fat`) (#57).
- Model metadata reports effort levels derived from each model's discovered `agy` variants (#54).

## [0.7.1] - 2026-11-26

### Fixed

- Omitted `--effort` for `gemini-pro-orchestrator*` models (`gemini-pro-orchestrator`, `gemini-pro-orchestrator-argon`, `gemini-pro-orchestrator-neon`) in `supportsEffort`, preventing `agy` 400 errors on every orchestrator request (#44).

## [0.7.0] - 2026-11-26

### Changed

- Enabled `max_prompt_bytes` (`150000` bytes, `max_prompt_action: stage`; set `max_prompt_bytes: 0` to disable) and `stream_keepalive_interval` (`15s`; set `0s` to disable) by default so large tool-heavy clients like Claude CLI do not hit silent `agy` inline prompt tail truncation out of the box.
- Compacted JSON in `writeToolInstruction` (`tools[]`) and prior `tool_calls` blocks to eliminate whitespace bloat in flattened prompts, and omitted tool-calling instructions from staged handoff prompts when no `tools[]` are declared.

### Added

- `max_prompt_action`: optional `error` mode for `max_prompt_bytes` (keeping `stage` as the default) that rejects oversized prompts with non-retryable HTTP `413` (`request_scoped`) in both `print` and `acp` modes so clients know to compact before retrying (#32).
- `stream_keepalive_interval`: streaming keepalive (`15s` default, minimum `15s`, `0s` disables) that emits no-op content deltas after `agy` initializes a turn, keeping reverse proxies from dropping silent staged turns without touching `finish_reason` or `[DONE]` framing (#32).
- Prompt-size diagnostics: `X-AGY-Prompt-Bytes` header (and `agy_prompt_bytes` metadata) on `mode: print` runs, structured server logs when staging, rejecting (`413` with message/tool counts), or exceeding 150 KB with `max_prompt_bytes: 0`, and staged-specific remediation on `empty_assistant_response` when `agy` blocks reading the staged temp file.
- Copyable Google sign-in URL field and **Copy URL** button in `accounts_page.html` alongside **Open Google sign-in** for cross-profile OAuth login (#42).

### Fixed

- `executor.count_tokens` now measures the built conversation directly without staging temp files to disk or failing under `max_prompt_action: error`, and `promptForTokenCount` preserves the full prompt on staged managed-session resumes and explicit cross-account handoffs.
- Isolated per-account `agy` homes from the Linux desktop D-Bus/Secret Service keyring (`DBUS_SESSION_BUS_ADDRESS=/dev/null`, `SSH_CONNECTION=127.0.0.1 1 127.0.0.1 22`) in `applyAccountEnv` and `startAgyLogin` so each account stores and reads tokens from its own `HOME` (#43).

## [0.6.0] - 2026-11-25

### Changed

- Model discovery now uses `oauth` executor scope (`model.for_auth`) per enabled `agy` auth file rather than `static` scope with a `model_router` self-route (adapted from `@seiry`, #23). Each enabled auth registers models discovered under its own `HOME`, requiring at least one enabled `agy` auth file to serve `agy` models.

### Fixed

- Gemini-format model lists now publish the routable model ID as `Name` and keep the human-readable label in `DisplayName` (adapted from `@seiry`, #23).
- Tool-call arguments are compacted to single-line JSON (`json.Compact`) so pretty-printed multi-line arguments no longer split translated Gemini SSE frames (adapted from `@seiry`, #23).
- Explicit-home auth files (`accounts_dir` / panel logins) deleted in the panel are no longer recreated on restart/reload while their home stays signed in, tracked via `.cpa-auth-file-issued` in each issued account home (process-HOME fallback still auto-creates when no `agy` auth files exist) (adapted from `@seiry`, #23).
- Model catalog refreshes now run outside the catalog lock with per-home caching, singleflight deduplication, short failure backoff, retirement of disabled/removed accounts (including the last account), and zero discovery calls during `model.register`, `model.static`, and `executor.count_tokens` (adapted from `@seiry`, #23).
- Translated streaming routes (Gemini, Claude, Responses) always emit the final usage chunk for `usageMetadata` and cached-token reporting while direct OpenAI routes continue honoring `stream_options.include_usage` (adapted from `@seiry`, #23).

### Added

- Opt-in resident `agy acp` execution mode (`mode: acp`, keeping `mode: print` as the default) with one long-lived `agy acp` stdio process per account `HOME`, `plugin.quiesce` / `plugin.shutdown` lifecycle cleanup, automatic retirement of disabled/removed accounts (including the last account), slash-command safety on follow-up turns, and coexistence with `conversations.go` (`conversation_id` requests stay on `print` mode) and `xhigh`/`max` reasoning efforts (adapted from `@seiry`, #23).
- Transcript-fingerprinted ACP session reuse for prompt-cache hits (`conv_debug_file` for troubleshooting) (adapted from `@seiry`, #23).
- Audio, video, and file attachment support in ACP mode (`input_audio`, `video_url`/`input_video`, `file`/`input_file`) with magic-byte MIME sniffing, PCM16-to-WAV wrapping, SSRF validation on remote URLs (private/loopback/link-local IP blocking and redirect checks), and bounded media cache eviction in `.cliproxy_media` (adapted from `@seiry`, #23).
- `max_prompt_bytes`: opt-in staging for requests larger than the inline prompt that `agy` accepts. `agy` truncates that prompt from the tail, which drops the newest user turn on long conversations; above the threshold the full prompt is written to `os.TempDir()/cliproxy-prompts/<random>` (`0600`, outside `workdir`) and `agy` is asked to read exactly that one file. Disabled by default — the truncation cap is agy-version dependent, so no threshold is assumed (~150000 is a conservative starting point).
- Staged turns are observable rather than silent: non-streaming responses carry `agy_prompt_staged_bytes` in metadata, streaming responses carry `X-AGY-Prompt-Staged`.
- The staged copy keeps the client-tools contract at the top, `count_tokens` still estimates the full prompt, and the file is removed after `agy` exits, on error, and on the cancel/kill paths (leftovers swept after an hour).
- The staging root is validated as user-private: `0700` and owned by the current user on Unix, inside `%LOCALAPPDATA%`/the user profile on Windows (Go cannot inspect Windows ACLs from the stdlib, so a `TEMP`/`TMP` redirected to a shared directory makes staging refuse rather than leak).

## [0.5.1] - 2026-11-25

### Fixed

- Client-side tool-calling contract (`[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]`) is now placed before conversation messages in `buildChatPrompt` so long prompts truncated from the tail do not lose tool definitions (PR #26, contributed by @mengnanquq).
- Tool-call extraction now scans balanced JSON values instead of stopping at the first ```` ``` ```` fence inside string arguments, unquotes double-encoded JSON string arguments, recovers bare JSON payloads with trailing prose only when `tools[]` are declared, prioritizes leading ```` ```json ```` fences before searching for ```` ```tool_calls ```` markers, and falls back cleanly past empty or unnamed bare JSON arrays (PR #27, contributed by @mengnanquq).
- Model-emitted tool names now snap strictly onto advertised tools (exact, case-insensitive, explicit alias table, and delimiter-safe namespace matching on `:`, `/`, `.`) while pinning exact tool names in the prompt instruction (PR #30, contributed by @mengnanquq).
- Model discovery now retains the previous in-memory catalog and an atomic `0600` disk cache under the user cache directory when `agy models` fails, writing the cache only on clean exit (`cmd.Wait() == nil`) (PR #28, contributed by @mengnanquq).
- Streaming execution now raises the NDJSON `bufio.Scanner` line limit from 8 MiB to 32 MiB and propagates `emit()` and `[DONE]` emission errors through `closePluginStream` instead of reporting false success (PR #29, PR #31, contributed by @mengnanquq).

## [0.5.0] - 2026-11-25

### Added

- Support for the `xhigh` and `max` reasoning effort levels in `reasoning_effort` configuration/enum metadata, request payloads, headers, metadata, and model suffixes (`-xhigh`, `-max`, `:xhigh`, `:max`, `(xhigh)`, `(max)`), including `(XHigh)` and `(Max)` model discovery and humanization.
- Unsupported `--effort` selections reported by `agy` now return HTTP 400 (`request_scoped`) instead of cooling down the model as `model_not_found`.

### Fixed

- The Antigravity accounts page can reuse remembered logins from CPAMC builds that use the `enc::v2::` storage format.

## [0.4.0] - 2026-11-23

### Added

- Account-bound Antigravity conversation IDs keep native resumes on the originating account while new chats follow the host's routing strategy. Chat Completions clients can opt in to continuing on another account by replaying a transcript or summary.
- **Hide email addresses** on the Antigravity accounts page also hides account filenames and home paths. The setting stays in the browser.

### Changed

- The accounts page no longer prompts for a second management key. A compatible panel reuses its existing login; private account data and account actions still require authentication.
- Older raw conversation IDs cannot be resumed on managed accounts because they do not identify the owning account. Omit the old ID and send the chat history to start a new session.

### Fixed

- Chat Completions streams no longer double-frame SSE chunks or send a duplicate `[DONE]` event.

## [0.3.2] - 2026-11-19

### Fixed

- Requests where `agy` spends its whole turn on built-in tools (`read_file`, `run_command`) instead of answering no longer return an empty completion with `finish_reason=stop`: the bridge now fails fast with a retryable 502 `empty_assistant_response` for non-streaming requests. For streaming requests, the stream closes with the same `empty_assistant_response` error after the response has started, so clients can retry or fall back to another model instead of looping on an identical empty reply. The bridge preamble also tells `agy` it has no filesystem/shell/network tools for the request and must never answer empty.

### Changed

- CI: lint (gofmt + vet), multi-OS tests, cross-builds, CodeQL scanning, and Dependabot updates for GitHub Actions.

## [0.3.1] - 2026-11-16

### Fixed

- Adding an account on macOS failed with "failed to generate authorization url": `agy` ignores `$BROWSER` there and wraps the sign-in link on screen, so the plugin saw a truncated URL with no `state`. The link is now read from `agy`'s OSC 8 hyperlink, which holds the complete URL.

## [0.3.0] - 2026-11-16

### Added

- Multiple Antigravity accounts: an `agy` auth file can set `home`, and the plugin runs `agy` with `HOME`/`USERPROFILE` set to that directory, so CLIProxyAPI rotates and cools down accounts per credential. Usage limits and `quota.fetch` are tracked per account.
- `accounts_dir` option: every signed-in account home in the directory gets its own auth file in `auth-dir`.
- "Antigravity accounts" page in the CLIProxyAPI management sidebar: lists accounts with their usage limits, and adds, disables and removes accounts.
- `auth_provider` capability: an "Antigravity CLI" card on the management OAuth page. Both it and the sidebar page run the official `agy` sign-in in a new account home and type the pasted Google code into it (Linux and macOS).
- Management route `GET /v0/management/agy/accounts`.

## [0.2.2] - 2026-11-16

### Added

- Automatic binary resolution across standard installation directories when `binary_path` is not in `$PATH` (e.g. non-interactive launchd/GUI environments on macOS, Apple Silicon `/opt/homebrew/bin`, `~/.local/bin/agy`, `~/bin/agy`, user app data, snap, WinGet, Scoop, and Chocolatey).
- User home directory (`~`) tilde expansion support in `binary_path` and `workdir` configurations.

## [0.2.1] - 2026-11-16

### Added

- Auto-synchronization of Antigravity auth card to CLIProxyAPI's `auth-dir`:
  - Automatically detects the active Antigravity OAuth identity from `~/.gemini/antigravity-cli/antigravity-oauth-token`.
  - Provisions `antigravity-<email>.json` with type `agy` in `auth-dir` (or `~/.cli-proxy-api`) during plugin register and reconfigure.
  - Automatically heals empty or missing credential files so CLIProxyAPI's management UI recognizes and displays the Antigravity provider card alongside Claude, Codex, and Opencode-go, complete with live quota management and refresh actions.

## [0.2.0] - 2026-11-16

Requires CLIProxyAPI v8 (tested against v8.0.72).

### Added

- Antigravity usage-limit tracking from `agy /usage` (weekly and 5-hour quota per model group), cached and refreshed every `limits_refresh_interval` and after quota errors:
  - Management API route `GET /v0/management/agy/limits`.
  - `X-AGY-Limit-*` response headers for the requested model's quota group.
  - CLIProxyAPI `quota_provider` capability (`quota.identifier`, `quota.describe`, `quota.fetch`).
  - Optional `enforce_limits` to reject requests for an exhausted group with a retryable 429 before starting `agy`.
- New config fields: `limits_tracking`, `limits_refresh_interval`, `enforce_limits`.

### Changed

- Compatible with CLIProxyAPI v8 (tested against v8.0.72):
  - Declares the `model_router` capability and routes `agy` models to its own executor. v8 has no auth record for `agy`, so requests previously failed with `auth_not_found: no auth available (providers=agy)`. An explicit `agy` auth record keeps the normal credential path.
  - Errors use CLIProxyAPI's routing codes: client payload faults are `request_scoped` (no credential cooldown), unknown models are `model_not_found`, and `enforce_limits` rejections include `retry_after_seconds`.
  - Streaming failures send a structured `error_detail` on `host.stream.close`, keeping their HTTP status (for example 429 for quota errors).
  - Config fields publish their defaults, and `reasoning_effort` is an `enum` field, for the v8 management UI.
  - CLIProxyAPI thinking suffixes such as `agy/gemini-3.8-flash(high)` are honoured when the host passes them through.
- Release builds pin the baseline CPU instruction set (`GOAMD64=v1`, `-march=x86-64` / `GOARM64=v8.0`, `-march=armv8-a`) so the library loads on older CPUs.
- README uses the v8 config key `requests.passthrough-headers`.

### Fixed

- Empty plugin config values (`reasoning_effort: ""`, as written by management clients) keep the default instead of failing to load the plugin.
- Client prompts beginning with `/` were expanded as `agy` slash commands (for example `/usage` or plugin/skill commands); `--disable-slash-commands` is now always passed.
- Removed the `claude-3-7-sonnet-thought` built-in alias, which `agy` rejects as an unknown model.
- Errors are classified from `agy`'s structured `AGY_ERROR` report: quota errors carry `retryable`, unknown models return 404 instead of 502, print and command timeouts return 504, and duplicated or `exit status N` messages are cleaned up.
- The plugin now sets the `retryable` flag on error envelopes.
- Streaming with client tools: a partial tool-call fence (such as a lone `` ` ``) was streamed as raw text before being recognised; text is now held back until the reply can be classified.
- Streaming tool calls with `stream_options.include_usage` lost `finish_reason: "tool_calls"` because it shared a chunk with usage (usage chunks have empty `choices`).
- Staged images are written owner-only (`0700` directory, `0600` files) instead of world-readable.

## [0.1.3] - 2026-09-23

### Added

- Human-readable model display names: automatically formats and humanizes model IDs (e.g. `Gemini 3.8 Flash`, `Claude 3.7 Sonnet`, `GPT-OSS 120B`) across both built-in static models and dynamically discovered `agy models`.
- Suffix-based reasoning effort splitting: automatically extracts `-high`, `-medium`, `-low` suffixes from model request names and maps them to `--effort` while routing to the clean base model name.
- Explicit base model support: enables selecting clean base model IDs (such as `agy/gemini-3.8-flash`) while specifying reasoning effort independently via request body, headers (`X-AGY-Effort`), or colon notation (`agy/default:high`).
- Intelligent reasoning effort fallbacks: automatically applies default reasoning effort (e.g. `high` for Gemini, `medium` for GPT-OSS) for models requiring an effort flag, while omitting `--effort` for models that do not support reasoning effort (e.g. Claude).

## [0.1.2] - 2026-09-22

### Added

- Full-platform build matrix: precompiled Windows binary releases (`windows_amd64.zip` / `cliproxy-antigravity.dll`) alongside Linux (`amd64`, `arm64`) and macOS (`amd64`, `arm64`).
- Strict security hardening and process isolation:
  - Process group lifecycle management (`Setpgid: true` on Unix, `CREATE_NEW_PROCESS_GROUP` on Windows) and Go 1.23+ `cmd.Cancel` hooks ensuring immediate termination of entire process trees upon context timeout or disconnect.
  - Binary allowlist validation: strictly validates `binary_path` against `agy` / `antigravity` executables, preventing arbitrary command invocation and PATH manipulation.
  - Path traversal and filesystem guardrails for configured `workdir`.
  - Added dedicated [SECURITY.md](SECURITY.md) covering the plugin's process sandboxing architecture, threat model, and vulnerability reporting.

## [0.1.1] - 2026-09-20

### Added

- Stdin prompt streaming: requests are now fed to `agy` standard input instead of command-line arguments, removing OS `ARG_MAX` length constraints and keeping prompts private from process listings.
- Multi-turn conversation resumption: pass `conversation_id` in request body or `X-AGY-Conversation-ID` header to resume ongoing sessions with `agy --conversation <id>`.
- Reasoning effort control: map `reasoning_effort` request field, `X-AGY-Effort` header, or model suffix (`agy/model:effort`) to `agy --effort` (`low`, `medium`, `high`).
- Multimodal image staging: base64 images passed via OpenAI `image_url` are automatically decoded, cached in `.cliproxy_cache/images/`, and referenced for `agy`.
- Client-side OpenAI tool calling emulation: parses tool definitions, instructs the model, and translates `tool_calls` responses with `finish_reason: "tool_calls"`.
- Built-in model aliases matching CLIProxyAPI native names: `gemini-3.8-flash-high`, `gemini-3.8-flash-medium`, `gemini-3.8-flash-low`, and `claude-3-7-sonnet-thought`.
- Configurable default reasoning effort in `config.yaml`.

## [0.1.0] - 2026-09-20

### Added

- Initial CLIProxyAPI standard dynamic-library plugin implementation (`cliproxy-antigravity`).
- Official `agy` CLI execution for non-streaming and streaming Chat Completions.
- Dynamic model discovery through `agy models` with `agy/default` fallback.
- OpenAI-compatible usage mapping and SSE streaming.
- Safe permission defaults and configurable sandbox/workdir/timeout options.
- Automated release packaging generating platform zip archives and `checksums.txt` compliant with CLIProxyAPI Plugin Store standards.
- Public contribution, security, licensing, and CI documentation.
