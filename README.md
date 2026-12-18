# CLIProxy Antigravity

A [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) (CPA) dynamic provider plugin (`agy`) that runs Google's **official Antigravity CLI (`agy`)** instead of extracting Antigravity OAuth tokens or calling private Antigravity endpoints.

```text
OpenAI-compatible client
        |
        v
    CLIProxyAPI
        |
        v
cliproxy-antigravity plugin
        |
        | spawn official CLI with stdin / ACP stdio
        v
       agy
        |
        v
Google Antigravity
```

> [!IMPORTANT]
> **Authentication, account sessions, model access, permissions, and communication with Antigravity remain managed by the official `agy` CLI.**
>
> Unlike proxy integrations that extract, copy, or directly handle Google OAuth credentials or session tokens, `cliproxy-antigravity` interacts exclusively through the documented `agy` CLI interfaces (`agy -p`, `agy acp`, `agy models`, `agy usage --json`).

> [!NOTE]
> **About this fork:** This repository (`Moraxyc/cliproxy-antigravity`) is a maintained fork of [`adeebahmad01/cliproxy-antigravity`](https://github.com/adeebahmad01/cliproxy-antigravity) and is **regularly synced with upstream**.
>
> **Added in this fork:**
> - **Split ACP profiles (`acp-thin` vs `acp-fat`)**: `mode: acp` (alias `acp-thin`) stays aligned with upstream (`agy acp` in-memory session reuse, private temp-file staging for oversized prompts, streaming `reasoning_content` from `agent_thought_chunk`, `<function_calls>` tool calls, no persistent disk state, plus the inline `⚠` quota guard). Opt into `mode: acp-fat` for fork extensions: `systemPrompt.append` split (`system_prompt_append`), system-prompt sanitization (`sensitive_*`), persistent `session/resume` (`acp-sessions.json`), soft transcript affinity (`acp-affinity.json` + `X-AGY-ACP-Transcript`), per-account workdir staging (`cpa-stage/`), non-streaming `reasoning_content`, and Magic Context tag stripping.
> - **Tool-calling & stream reliability**: Verbatim `<function_calls>` (`<invoke>`/`<parameter>`) protocol across all modes with schema-aware scalar/container decoding, tag-format history replay, `tool_choice` enforcement, and terminal stream reconciliation.
> - **Web Search (`search_web`)**: Detects Gemini `googleSearch` / `google_search` / `googleSearchRetrieval` as well as OpenAI (`web_search` / `web_search_*`) and Anthropic (`web_search_20250305`) built-in search tools in `OriginalRequest`, respecting `tool_choice: none` and rejecting unenforceable domain/usage limits with HTTP `400`, while keeping filesystem/shell/editor/browser/URL-fetching restricted and isolating ACP sessions.
> - **Quota & model metadata**: `X-Antigravity-Quota-{5h,1d,7d}-{Remaining-Fraction,Reset}` response headers, `Retry-After` extraction and runtime group cooldowns (including ACP inline `⚠` warning banners), and populated `ContextLength` / `MaxCompletionTokens` limits for `gemini-*`, `claude-*`, and `gpt-oss-*`.
> - **Modular layout & Nix toolchain**: `cmd/plugin/` + `internal/` Go package layout, Nix Flake (`nix build`, `nix flake check`, Zig CC portable cross-builds), and Nix-based CI/Release workflows.

> [!NOTE]
> This project is an independent community integration. It is not affiliated with, endorsed by, or sponsored by Google, Antigravity, CLIProxyAPI, or Synara. Provider terms can change, and users remain responsible for complying with the terms that apply to their accounts and usage.

## Requirements

- **CLIProxyAPI v8** with dynamic-library plugin support (aligned with `v8.1.31`, negotiating plugin schema up to `v13` with `v12` fallback for versionless hosts; host schema v14–v16 session-binding capabilities are not adopted by this plugin; exports native plugin ABI v2 with the v1 table kept for older hosts; Linux `no-plugin` builds cannot load dynamic plugins)
- **Official Antigravity CLI** installed and reachable as `agy` (`agy.exe` on Windows), or configured via `binary_path` (supports unified OAuth state from `agy` `1.5.30+` as well as legacy logins)
- **At least one signed-in `agy` account** (see [Accounts & Quotas](docs/accounts-and-quotas.md))
- Supported platforms: **Linux** (`amd64`, `arm64`), **macOS** (`amd64`, `arm64`), **Windows** (`amd64`, `arm64`)
- **Docker deployments**: `agy` must be runnable inside the CLIProxyAPI container (installed in the image or mounted at `binary_path`), with the account home persisted in a volume so logins survive container recreation.

## Quick Start

### 1. Install the plugin

#### Option A: Prebuilt release

Download `cliproxy-antigravity_<version>_<os>_<arch>.zip` from [Releases](https://github.com/Moraxyc/cliproxy-antigravity/releases/latest) (SHA-256 sums in `checksums.txt`) and extract the shared library (`cliproxy-antigravity.so`, `cliproxy-antigravity.dylib`, or `cliproxy-antigravity.dll`) into CLIProxyAPI's `plugins/` directory. Keep the `cliproxy-antigravity` basename unchanged.

#### Option B: Nix

Use `packages.<system>.cliproxy-antigravity` or `overlays.default` (`pkgs.cliproxy-antigravity`), or build locally:

```bash
nix build
```

The shared library is installed at `result/lib/cliproxyapi/plugins/<os>/<arch>/cliproxy-antigravity.<ext>`.

#### Option C: Build from source (Go + C toolchain)

```bash
CGO_ENABLED=1 go test ./...
CGO_ENABLED=1 go build -buildmode=c-shared -o cliproxy-antigravity.so ./cmd/plugin   # use .dylib on macOS, .dll on Windows
```

### 2. Enable in CLIProxyAPI `config.yaml`

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    cliproxy-antigravity:
      enabled: true
      binary_path: "agy"
      workdir: "/absolute/path/to/your/workspace"
      mode: "print" # print | acp (acp-thin) | acp-fat
      reasoning_effort: "high" # optional: low | medium | high | xhigh | max
      limits_tracking: true
```

### 3. Verify with a request

Start CLIProxyAPI, confirm an `agy` account is signed in (either your default `agy` home or via the **Antigravity accounts** panel page), and send a Chat Completions request:

```bash
curl http://127.0.0.1:8317/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer YOUR_CLIPROXY_API_KEY' \
  -d '{
    "model": "gemini-3.8-flash-high",
    "messages": [
      {"role": "user", "content": "Explain what this repository does in one paragraph."}
    ]
  }'
```

Requests can arrive via `/v1/chat/completions`, `/v1/messages`, or `/v1/responses`; CLIProxyAPI translates them to Chat Completions for the plugin. Built-in aliases include `agy/default`, `gemini-3.8-flash`, `gemini-3.8-flash-high`, `gemini-3.8-flash-medium`, and `gemini-3.8-flash-low`, alongside models discovered dynamically per account via `agy models`.

## Documentation

- [Configuration Reference](docs/configuration.md) — all `config.yaml` options, nested `antigravity:` sanitization rules, model aliases, and reasoning effort
- [Execution Modes & Features](docs/modes-and-features.md) — `print` vs `acp` (`acp-thin`) vs `acp-fat`, oversized prompt staging, conversation resumption/handoff, client-side `tools[]`, web search (`search_web`), and multimodal attachments
- [Accounts & Quotas](docs/accounts-and-quotas.md) — multi-account setup, routing, management API, quota headers, and runtime cooldowns
- [Developer Guide](docs/development.md) — codebase layout, Nix & Go build/test commands, CI/Release workflows, and syncing with upstream
- [Security Policy](SECURITY.md) — process group isolation, binary allowlist, and filesystem guardrails
- [Contributing](CONTRIBUTING.md) · [Changelog](CHANGELOG.md)

## License

MIT. See [LICENSE](LICENSE).
