# Configuration Reference

Options live under `plugins.configs.cliproxy-antigravity` in CLIProxyAPI's `config.yaml`.

## Example

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    cliproxy-antigravity:
      enabled: true
      binary_path: "agy"
      workdir: "/absolute/path/to/your/workspace"
      print_timeout: "30m"
      dangerously_skip_permissions: false
      deny_native_tools: false       # print-routed runs only; replaces settings.json permissions.deny for the run
      sandbox: false
      reasoning_effort: "high"       # low | medium | high | xhigh | max
      limits_tracking: true
      limits_refresh_interval: "1m"  # minimum 10s
      enforce_limits: false
      auto_disable_tos: false        # opt in for host-owned disable on structured TOS_VIOLATION / SERVICE_SUSPENDED / *_TOS_VIOLATION_CONTACT_SUPPORT
      auto_disable_invalid_license: false # keep invalid-license banners retryable (30s cooldown) by default
      # model_api_max_retries: 0     # explicit 0 disables agy internal retries; omit to inherit environment
      max_prompt_bytes: 150000       # 0 disables; otherwise >= 16384
      max_prompt_action: "stage"     # stage | error | trim
      stream_keepalive_interval: "15s" # minimum 2s, or 0s to disable
      acp_defer_stream_start: false  # hold initial ACP keepalives & <=64 KiB thoughts for early failover
      acp_stream_grace_period: "0s"  # deferred streaming: release real reasoning after this delay from prompt start
      acp_first_response_timeout: "0s" # max silence before first ACP progress (0 disables)
      acp_inactivity_timeout: "0s"   # max gap after ACP text/reasoning/tool progress (0 disables)
      acp_small_prompt_timeout: "0s" # shorter first-response limit for fresh inline text prompts <= 120000 bytes
      acp_hybrid_staging: false      # stage only remaining messages when a complete text prefix fits
      acp_reference_repeated_results: false # reference identical large text tool results in replays
      acp_tool_protocol: native      # native | xml
      acp_recovery_timeout: 0s       # XML streams only; 0s disables extended recovery
      acp_repair_parameter_tags: false
      acp_repair_jsx_spaces: false   # locally correct unescaped JSX space expressions in tool JSON
      acp_cache_metrics_file: ""     # optional content-free JSONL cache/session metrics
      empty_response_repair_attempts: 1
      image_generation_enabled: false
      image_max_concurrency: 2
      image_coordinator_model: ""
      tool_call_repair_attempts: 1   # ACP only; same-session correction turns for rejected tool calls (0-5)
      mode: "print"                  # print | acp | acp-thin | acp-fat (acp aliases acp-thin)
      acp_max_workers: 0             # 0 = unlimited; > 0 soft-caps resident workers with LRU idle eviction
      strip_client_metadata: false   # opt-in removal of Anthropic transport header lines from system/developer messages
      conv_debug_file: ""
      accounts_dir: "~/.agy-accounts"
      system_prompt_append: true     # acp-fat only: split leading system/developer + tools into _meta
      # Optional system-prompt sanitization for acp-fat (also accepted under nested `antigravity:`):
      # sensitive_words:
      #   - "system-conventions"
      # sensitive_words_replace:
      #   "Claude Code": "Assistant"
      # sensitive_patterns_replace:
      #   - pattern: "(?i)running inside [a-z]+"
      #     replacement: "running as an assistant"
```

## Fields

| Field | Default | Description |
| --- | --- | --- |
| `binary_path` | `agy` | Official Antigravity CLI command or absolute path (supports `~` expansion; basename must be `agy` or `antigravity`). |
| `workdir` | empty | Working directory passed to `agy` (supports `~` expansion). Required for ACP prompt/media staging and scoped image cache. |
| `print_timeout` | `30m` | Duration passed to `--print-timeout` (also bounds `agy` execution timeout). |
| `dangerously_skip_permissions` | `false` | Passes `--dangerously-skip-permissions` to auto-approve `agy` tool permission prompts. Keep `false` unless intended. |
| `deny_native_tools` | `false` | Print-routed runs only (`mode: print`, and `mode: acp` turns routed to print such as `conversation_id` continuations or current-turn video), ignored when `dangerously_skip_permissions` is set. Passes `--settings` with a `permissions.deny` list for `agy`'s shell, file-write, MCP, and URL-fetch tools on every turn including web-search turns so a stray native call returns a tool error the model can recover from instead of cancelling the turn. `permissions.allow` from `settings.json` still applies, while this list replaces `permissions.deny` for the run. Requires an `agy` build supporting `--settings` (tested on 1.5.30). |
| `sandbox` | `false` | Passes `--sandbox` to `agy`. |
| `reasoning_effort` | empty | Default reasoning effort (`low`, `medium`, `high`, `xhigh`, `max`). Alias: `effort`. Empty uses per-model defaults. |
| `limits_tracking` | `true` | Tracks Antigravity usage limits via `agy usage --json` (falling back to `/usage` on older CLI builds; consumes no tokens). |
| `limits_refresh_interval` | `1m` | How long cached `agy usage --json` limits stay fresh (minimum `10s`). A generation rate-limit error marks only that account for refresh on the next lookup. |
| `enforce_limits` | `false` | Rejects requests with retryable HTTP `429` (`agy_quota_exhausted`) when the model's quota group is known exhausted, without starting generation. Off by default because paid plans may fall back to AI credits. On a cold or invalidated cache requests wait up to 750 ms for one shared `agy usage` probe; a snapshot that merely aged past `limits_refresh_interval` is served while it refreshes in the background. Matching uses the explicit `Models within this group:` list with effort/thinking suffixes ignored; unknown, ambiguous, or prefix-only matches are not blocked. |
| `model_api_max_retries` | unset | Overrides `AGY_CLI_MODEL_API_MAX_RETRIES` when explicitly configured; otherwise inherits the process environment. Setting `0` disables `agy`'s internal retry loop so capacity errors fail over quickly. |
| `auto_disable_tos` | `false` | On a structured `TOS_VIOLATION`, `SERVICE_SUSPENDED`, `TOS_VIOLATION_CONTACT_SUPPORT`, or `WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT` rejection, asks the host to disable matching `agy` auth records for the explicit account `home` via `host.auth.save`. Returns retryable HTTP `503` (`agy_tos_disabled`) only after confirming at least one matching record exists and none remain enabled; otherwise falls back to HTTP `403` (`tos_violation`). Plain-text banners and eligibility rejections never disable credentials. When this option is on, a ToS banner without a structured reason keeps `agy_permission_denied` (HTTP `403`), logs the account home, and adds a note to the error saying that the account was left enabled for manual review. |
| `auto_disable_invalid_license` | `false` | A recognized invalid-license banner returns retryable HTTP `503` (`agy_license_unavailable`, 30s account cooldown) by default. Set `true` to return non-retryable HTTP `403` instead; neither result disables the credential. |
| `max_prompt_bytes` | `150000` | Byte threshold above which `max_prompt_action` triggers instead of letting `agy` truncate the prompt tail (`0` disables; minimum `16384` when non-zero). |
| `max_prompt_action` | `stage` | Action above `max_prompt_bytes`: `stage` (write prompt to a private temp file in `print` and `acp` / `acp-thin`, or `<workdir>/cpa-stage/<account>/` in `acp-fat`), `error` (non-retryable HTTP `413` `request_scoped` in all modes), or `trim` (in ACP modes, drops the oldest middle messages and marks the gap, falling back to `stage` if it still cannot fit or attachments are present; `print` mode stages). |
| `stream_keepalive_interval` | `15s` | Emits no-op streaming deltas (`""`) while waiting on `agy` after turn initialization (minimum `2s`; `0s` disables). Shorter intervals can surface failed writes sooner but commit the stream earlier. ACP waits up to 3s after sending `session/cancel`; only confirmed cancellations without answer text or staged prompts and with prior assistant history qualify for exact retry reuse. |
| `acp_defer_stream_start` | `false` | In ACP streams (`acp` / `acp-thin` and `acp-fat`), delays keepalives and buffers up to 64 KiB of initial reasoning until the first answer text or a validated tool call so CLIProxyAPI can fail over on early errors (quota, capacity, malformed tool calls). Above 64 KiB, normal streaming resumes. Allow enough client/proxy idle time for a silent first turn and any recovery attempts. |
| `acp_stream_grace_period` | `0s` | With deferred ACP streaming, releases real reasoning after this delay from prompt start. `0s` keeps full deferral; once released, early output ends transparent failover. |
| `acp_first_response_timeout` | `0s` | Maximum time without initial ACP text, reasoning, or tool progress (`0s` disables). On timeout the plugin cancels the turn, returns retryable HTTP `504` `agy_timeout`, keeps the prompt ineligible for exact retry replay, and retires the stalled resident once active turns drain. |
| `acp_inactivity_timeout` | `0s` | Maximum gap after ACP text, reasoning, or tool progress (`0s` disables). Uses the same cancel, retry-ineligible timeout, and resident retirement behavior as `acp_first_response_timeout`. |
| `acp_small_prompt_timeout` | `0s` | Optional shorter first-response limit for fresh inline ACP text prompts up to 120000 bytes (`0s` disables). Staged, reused-session, follow-up, and media prompts use `acp_first_response_timeout` instead. |
| `acp_hybrid_staging` | `false` | When an oversized text-only ACP replay has a complete prefix that fits inline, stage only the remaining messages instead of the whole prompt (both `acp-thin` and `acp-fat`). |
| `acp_reference_repeated_results` | `false` | References identical large plain-text tool results in oversized hybrid ACP replays and within a single follow-up tool batch to shrink prompts while preserving exact content on disk. |
| `acp_tool_protocol` | `native` | ACP client tools: `native` registers the stdio MCP helper; `xml` sends tool definitions in the prompt and parses `<function_calls>` replies. |
| `acp_recovery_timeout` | `0s` | XML streams only. A positive duration sets one deadline from the first failure for idle replay, mixed prose/tool confirmation and extra correction turns. Idle replay requires `acp_defer_stream_start: true` and no output yet. Recovery turns can consume quota. `0s` leaves ordinary repairs enabled. See [recovery permissions](../SECURITY.md#5-sandboxing--permission-model). |
| `acp_repair_parameter_tags` | `false` | Try a local repair before asking the model to retry when a damaged XML parameter tag still names a declared argument. |
| `acp_repair_jsx_spaces` | `false` | Tries a local JSON escape correction for literal JSX space expressions inside explicitly closed object/array tool parameters before spending a model-assisted repair turn. |
| `acp_cache_metrics_file` | empty | Optional JSONL metrics path recording ACP cache outcome (`fresh`, `lookup_reuse`, `resume`, `retry_full_replay`, `full_replay`, `failure_reuse`, `failure_notice_reuse`), replay miss diagnostics, worker evictions, usage availability, follow-up bytes, duplicate bytes saved, idle milliseconds, and prompt/cached/output token usage; stores no prompt content or identifiers. Refuses symlinks, non-regular files, and files readable by other users. |
| `mode` | `print` | Execution mode: `print` (one `agy -p` per request), `acp` / `acp-thin` (upstream-aligned resident `agy acp` with in-memory reuse and streaming `reasoning_content`), or `acp-fat` (extended resident `agy acp` with disk resume, `cpa-stage`, `systemPrompt.append`, affinity, and non-streaming/streaming `reasoning_content`). Requests with `conversation_id` always use `print`. |
| `conv_debug_file` | empty | Optional JSONL file path logging ACP session lookup/store fingerprints (contains message excerpts; enable only for short debugging). |
| `acp_session_idle_ttl` | `30m` | Idle TTL for cached ACP sessions on requests declaring `tools[]` (`10s`–`168h`). Checked on both lookup and insertion. |
| `acp_oneshot_session_ttl` | `30m` | Idle TTL for cached ACP sessions on tool-less turns (`10s`–`168h`). |
| `acp_session_cache_size` | `256` | Maximum in-memory cached ACP sessions before LRU eviction (`16`–`10000`). Lowering it trims excess sessions immediately. |
| `empty_response_repair_attempts` | `1` | ACP continuations after an empty `end_turn` (0–5). Uses the same session and deadline, consumes quota and adds usage across turns. Skips staged prompts, web search and tool or permission activity. |
| `image_generation_enabled` | `false` | Advertise `nano-banana` and enable [image requests](modes-and-features.md#images) in ACP modes. |
| `image_max_concurrency` | `2` | Concurrent image requests across accounts (1–16; 0 selects 2). |
| `image_coordinator_model` | empty | Model directing `image-generator`. Empty prefers a lightweight available model. |
| `tool_call_repair_attempts` | `1` | ACP only (0–5). Extra same-session turns for rejected tool calls before any answer text or calls have been sent; uses the original request timeout. Only a parsed tool call can replace the rejected reply, and additional turns can incur token charges. `0` disables repair. |
| `acp_max_workers` | `0` | Optional soft cap on resident `agy acp` processes across accounts; idle workers are evicted least-recently-used first while busy workers keep running (`0` = unlimited). |
| `strip_client_metadata` | `false` | Opt-in removal of standalone `x-anthropic-billing-header:`, `anthropic-version:`, and `anthropic-beta:` lines from `system` and `developer` messages across `print`, `acp` / `acp-thin`, `acp-fat` (including affinity fingerprints), and `count_tokens`. User messages are never modified. |
| `accounts_dir` | empty | Directory holding one `agy` home per account. Panel-added accounts go here (`~/.agy-accounts` when empty). |
| `system_prompt_append` | `true` | In `mode: acp-fat`, passes bridge preamble, client tool instructions, and leading `system`/`developer` messages via `_meta.antigravity.systemPrompt.append` when supported by `agy`. Set `false` to fold everything inline. Ignored in `acp` / `acp-thin`. |
| `sensitive_words` | empty | In `mode: acp-fat`, literal terms obfuscated in `systemPrompt.append` using Unicode combining grapheme joiner (`U+034F`) per subword. Ignored in `acp` / `acp-thin`. |
| `sensitive_words_replace` | empty | In `mode: acp-fat`, case-insensitive longest-first literal `string -> string` replacements applied to `systemPrompt.append`. Ignored in `acp` / `acp-thin`. |
| `sensitive_patterns_replace` | empty | In `mode: acp-fat`, ordered list of `{pattern, replacement}` RE2 regex replacements applied to `systemPrompt.append` before literal rules. Ignored in `acp` / `acp-thin`. |

Keys `system_prompt_append`, `sensitive_words`, `sensitive_words_replace`, and `sensitive_patterns_replace` are accepted either at the top level of the plugin config or nested under an `antigravity:` mapping.

### System Prompt Sanitization & Profile Notes

- When `system_prompt_append: true` (the default) is active in `mode: acp-fat`, `sensitive_words`, `sensitive_words_replace`, and `sensitive_patterns_replace` transform only the split `systemPrompt.append` payload sent via `session/new`. User messages in `session/prompt` are left untouched. Rules are hashed into the `acp-fat` conversation scope (`ConvScope`), so changing any sanitization rule starts a fresh session.
- Under `mode: acp` or `mode: acp-thin`, setting `acp-fat`-only options (`system_prompt_append`, `sensitive_*`) is accepted for easy profile switching, logged as a warning, and ignored at runtime.

## Models, Routing & Reasoning Effort

### Model Addressing

The plugin registers under provider key `agy` and accepts models prefixed with `agy/`, `antigravity/`, or unprefixed model IDs:

- Built-in aliases: `agy/default`, `gemini-3.8-flash`, `gemini-3.8-flash-high`, `gemini-3.8-flash-medium`, `gemini-3.8-flash-low`.
- Dynamic discovery: `model.for_auth` runs `agy models` per enabled `agy` auth home (`oauth` scope), publishing both discovered IDs (`agy/<slug>`) and stripped base IDs when an effort suffix is present.
- Built-in context and output token limits (`ModelLimits`) are populated automatically when `agy models` does not supply them:

| Model family / pattern | `ContextLength` | `MaxCompletionTokens` | Input / Output modalities |
| --- | --- | --- | --- |
| `gemini-*-image*` / `imagen-*` | `0` (omitted) | `0` (omitted) | `text,image` / `text,image` (`imagen-*`: `text` / `image`) |
| `gemini-*-flash-lite*` | `1048576` | `65535` | `text,image,audio,video` / `text` |
| `gemini-*` | `1048576` | `65536` | `text,image,audio,video` / `text` |
| `claude-3-*` | `128000` | `8192` | `text,image` / `text` |
| `claude-*-4-*` (`claude-opus-4-1*`: `32768` output) | `200000` | `64000` | `text,image` / `text` |
| `claude-*` (5.x+) | `1000000` | `128000` | `text,image` / `text` |
| `gpt-oss-*` | `114000` | `32768` | `text` / `text` |

### Reasoning Effort

Supported levels are `low`, `medium`, `high`, `xhigh`, and `max` (`med` normalizes to `medium`; `x-high`, `x_high`, `extra-high`, `extra_high`, `extra high` normalize to `xhigh`). Effort can be specified via:

1. **Embedded model suffix**: e.g. `gemini-4-hydrogen-xhigh` or `gemini-3.8-flash-high` splits the suffix into `--effort` and routes to the base model.
2. **Colon or thinking suffix**: e.g. `agy/gemini-4-hydrogen:max`, `agy/default:xhigh`, or CLIProxyAPI thinking suffix `agy/gemini-4-hydrogen(xhigh)`.
3. **Request body, headers, or metadata**: `reasoning_effort` in JSON body, `X-AGY-Effort`, or `X-Reasoning-Effort` headers.
4. **Plugin default**: `reasoning_effort` in `config.yaml`.
5. **Per-model fallback**: `high` for `gemini-*`, `medium` for `gpt-oss-*`. Models that reject `--effort` (`claude-*` and `gemini-pro-orchestrator*`) automatically omit the flag.
