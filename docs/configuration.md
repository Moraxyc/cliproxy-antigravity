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
      sandbox: false
      reasoning_effort: "high"       # low | medium | high | xhigh | max
      limits_tracking: true
      limits_refresh_interval: "1m"  # minimum 10s
      enforce_limits: false
      max_prompt_bytes: 150000       # 0 disables; otherwise >= 16384
      max_prompt_action: "stage"     # stage | error | trim
      stream_keepalive_interval: "15s" # minimum 15s, or 0s to disable
      mode: "print"                  # print | acp | acp-thin | acp-fat (acp aliases acp-thin)
      conv_debug_file: ""
      accounts_dir: "~/.agy-accounts"
      system_prompt_append: true     # acp-fat only: split leading system/developer + tools into _meta
      tool_call_format: "tag"        # tag | json (acp / acp-thin locks json)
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
| `sandbox` | `false` | Passes `--sandbox` to `agy`. |
| `reasoning_effort` | empty | Default reasoning effort (`low`, `medium`, `high`, `xhigh`, `max`). Alias: `effort`. Empty uses per-model defaults. |
| `limits_tracking` | `true` | Tracks Antigravity usage limits via `agy usage --json` (falling back to `/usage` on older CLI builds; consumes no tokens). |
| `limits_refresh_interval` | `1m` | Cache TTL for `agy usage --json` results (minimum `10s`). Also refreshed after quota errors. |
| `enforce_limits` | `false` | Rejects requests with retryable HTTP `429` (`agy_quota_exhausted`) when the model's quota group is known exhausted, without spawning `agy`. Off by default because paid plans may fall back to AI credits. |
| `max_prompt_bytes` | `150000` | Byte threshold above which `max_prompt_action` triggers instead of letting `agy` truncate the prompt tail (`0` disables; minimum `16384` when non-zero). |
| `max_prompt_action` | `stage` | Action above `max_prompt_bytes`: `stage` (write prompt to a private temp file in `print` and `acp` / `acp-thin`, or `<workdir>/cpa-stage/<account>/` in `acp-fat`), `error` (non-retryable HTTP `413` `request_scoped` in all modes), or `trim` (in ACP modes, drops the oldest middle messages and marks the gap, falling back to `stage` if it still cannot fit or attachments are present; `print` mode stages). |
| `stream_keepalive_interval` | `15s` | Emits no-op streaming deltas (`""`) while waiting on `agy` after turn initialization (minimum `15s`; `0s` disables). |
| `mode` | `print` | Execution mode: `print` (one `agy -p` per request), `acp` / `acp-thin` (upstream-aligned resident `agy acp` with in-memory reuse, streaming `reasoning_content`, and JSON tool calls), or `acp-fat` (extended resident `agy acp` with disk resume, `cpa-stage`, `systemPrompt.append`, affinity, non-streaming/streaming `reasoning_content`, and `tag` tool calls). Requests with `conversation_id` always use `print`. |
| `conv_debug_file` | empty | Optional JSONL file path logging ACP session lookup/store fingerprints (contains message excerpts; enable only for short debugging). |
| `acp_session_idle_ttl` | `30m` | Idle TTL for cached ACP sessions on requests declaring `tools[]` (`10s`–`168h`). Checked on both lookup and insertion. |
| `acp_oneshot_session_ttl` | `30m` | Idle TTL for cached ACP sessions on tool-less turns (`10s`–`168h`). |
| `acp_session_cache_size` | `256` | Maximum in-memory cached ACP sessions before LRU eviction (`16`–`10000`). Lowering it trims excess sessions immediately. |
| `acp_max_workers` | `0` | Optional soft cap on resident `agy acp` processes across accounts (`0` = unlimited). |
| `accounts_dir` | empty | Directory holding one `agy` home per account. Panel-added accounts go here (`~/.agy-accounts` when empty). |
| `system_prompt_append` | `true` | In `mode: acp-fat`, passes bridge preamble, client tool instructions, and leading `system`/`developer` messages via `_meta.antigravity.systemPrompt.append` when supported by `agy`. Set `false` to fold everything inline. Ignored in `acp` / `acp-thin`. |
| `tool_call_format` | `tag` (`json` in `acp-thin`) | Client-side tool-call wire protocol instructed to `agy`: `tag` (zero-escape `<tool_call><arg>` XML blocks) or `json` (fenced ```` ```tool_calls ```` JSON array). Locked to `json` in `acp` / `acp-thin`. |
| `sensitive_words` | empty | In `mode: acp-fat`, literal terms obfuscated in `systemPrompt.append` using Unicode combining grapheme joiner (`U+034F`) per subword. Ignored in `acp` / `acp-thin`. |
| `sensitive_words_replace` | empty | In `mode: acp-fat`, case-insensitive longest-first literal `string -> string` replacements applied to `systemPrompt.append`. Ignored in `acp` / `acp-thin`. |
| `sensitive_patterns_replace` | empty | In `mode: acp-fat`, ordered list of `{pattern, replacement}` RE2 regex replacements applied to `systemPrompt.append` before literal rules. Ignored in `acp` / `acp-thin`. |

Keys `system_prompt_append`, `tool_call_format`, `sensitive_words`, `sensitive_words_replace`, and `sensitive_patterns_replace` are accepted either at the top level of the plugin config or nested under an `antigravity:` mapping.

### System Prompt Sanitization & Profile Notes

- When `system_prompt_append: true` (the default) is active in `mode: acp-fat`, `sensitive_words`, `sensitive_words_replace`, and `sensitive_patterns_replace` transform only the split `systemPrompt.append` payload sent via `session/new`. User messages in `session/prompt` are left untouched. Rules are hashed into the `acp-fat` conversation scope (`ConvScope`), so changing any sanitization rule starts a fresh session.
- Under `mode: acp` or `mode: acp-thin`, setting `acp-fat`-only options (`system_prompt_append`, `tool_call_format: tag`, `sensitive_*`) is accepted for easy profile switching, logged as a warning, and ignored at runtime.

## Models, Routing & Reasoning Effort

### Model Addressing

The plugin registers under provider key `agy` and accepts models prefixed with `agy/`, `antigravity/`, or unprefixed model IDs:

- Built-in aliases: `agy/default`, `gemini-3.8-flash`, `gemini-3.8-flash-high`, `gemini-3.8-flash-medium`, `gemini-3.8-flash-low`.
- Dynamic discovery: `model.for_auth` runs `agy models` per enabled `agy` auth home (`oauth` scope), publishing both discovered IDs (`agy/<slug>`) and stripped base IDs when an effort suffix is present.
- Built-in context and output token limits (`ModelLimits`) are populated automatically when `agy models` does not supply them:

| Model prefix | `ContextLength` | `MaxCompletionTokens` |
| --- | --- | --- |
| `gemini-*` | `1048576` | `65536` |
| `claude-*` | `1000000` | `128000` |
| `gpt-oss-*` | `114000` | `32768` |

### Reasoning Effort

Supported levels are `low`, `medium`, `high`, `xhigh`, and `max` (`med` normalizes to `medium`; `x-high`, `x_high`, `extra-high`, `extra_high`, `extra high` normalize to `xhigh`). Effort can be specified via:

1. **Embedded model suffix**: e.g. `gemini-4-hydrogen-xhigh` or `gemini-3.8-flash-high` splits the suffix into `--effort` and routes to the base model.
2. **Colon or thinking suffix**: e.g. `agy/gemini-4-hydrogen:max`, `agy/default:xhigh`, or CLIProxyAPI thinking suffix `agy/gemini-4-hydrogen(xhigh)`.
3. **Request body, headers, or metadata**: `reasoning_effort` in JSON body, `X-AGY-Effort`, or `X-Reasoning-Effort` headers.
4. **Plugin default**: `reasoning_effort` in `config.yaml`.
5. **Per-model fallback**: `high` for `gemini-*`, `medium` for `gpt-oss-*`. Models that reject `--effort` (`claude-*` and `gemini-pro-orchestrator*`) automatically omit the flag.
