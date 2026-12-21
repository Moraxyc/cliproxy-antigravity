# Developer Guide

## Repository Layout

- `cmd/plugin/` — C-ABI bridge (`abi.h`, `abi.c`) and `c-shared` entry points (`main.go`, `v2_bridge.go`) exporting v1 (`cliproxyPluginCall`, `cliproxyPluginShutdown`) and v2 (`cliproxy_plugin_init_v2`).
- `internal/pluginabi/` — C-ABI envelope/payload types, error helpers, `HostCaller`, and stream helpers.
- `internal/pluginabi/v2/` — native ABI v2 binary frame codec, protobuf contract definitions, and v2 host-callback bridge.
- `internal/agytypes/` — Shared backend wire types, header constants, and stateless request/string helpers.
- `internal/config/` — YAML parsing, validation, binary allowlist, sensitive-word obfuscation/replacement, and platform staging directory privacy checks.
- `internal/proc/` — Active process registry and Unix/Windows process-group & PTY management.
- `internal/agy/` — `agy` CLI execution, model catalog discovery & cache, `agy usage --json` (with `/usage` fallback) limit tracking & runtime cooldowns, OAuth login, account reconciliation, and embedded `assets/accounts_page.html`.
- `internal/media/` — Multimodal attachment staging, reference-counted `.cliproxy_media` cache, and remote URL SSRF validation.
- `internal/openai/` — Chat Completions codec, prompt rendering, client tool validation and replay.
- `internal/mcp/` and `cmd/mcp-helper/` — client tool catalog and declaration-only stdio server.
- `internal/acp/` — Shared resident `agy acp` pool (`pool.go`) and JSON-RPC transport (`client.go`), warning guard (`guard.go`), in-memory conversation cache (`conv_cache.go`), turn runner (`turn.go`), mode dispatcher (`dispatch.go`), plus independent `acp-thin` (`thin.go`) and `acp-fat` (`fat_plan.go`, `fat_exec.go`, `sessions.go`, `stage.go`) orchestration.
- `internal/plugin/` — Method router (`HandleMethod`), conversation routing/scheduler (`conversations.go`), `print` execution (`print.go`), and management routes (`management.go`).
- `flake.nix`, `dev/`, `nix/` — Nix builds, `treefmt` (`gofmt` + `nixfmt`), Zig CC portable builds, ABI smoke test, Windows `go vet`, and frontend test checks.
- `scripts/` — `abi_smoke.c` and `accounts_page_test.mjs`.
- `.github/workflows/` — `ci.yml`, `release.yml`, and `codeql.yml`.

## Building & Testing

### With Nix

```bash
nix develop          # Enter dev shell (go, gopls, gcc, nodejs, git)
nix build            # Build native shared library into ./result
nix flake check      # Run treefmt, go vet, go test -race, ABI smoke, accounts-page test, Windows vet, and portable builds
nix fmt              # Format Go and Nix files (gofmt + nixfmt)
```

Cross-compile portable binaries from Linux via Zig CC:

```bash
nix build .#portable-linux-amd64
nix build .#portable-linux-arm64
nix build .#portable-windows-amd64
nix build .#portable-windows-arm64
```

### Without Nix

Requires Go `1.23+`, a working C toolchain (plugin build and ABI smoke test), and Node.js (accounts page tests):

```bash
gofmt -w cmd internal
CGO_ENABLED=1 go vet ./...
CGO_ENABLED=0 GOOS=windows go vet ./internal/...
CGO_ENABLED=1 go test -race -v ./...
CGO_ENABLED=1 go build -buildmode=c-shared -ldflags="-X github.com/adeebahmad01/cliproxy-antigravity/internal/config.Version=$(tr -d '[:space:]' < VERSION)" -o /tmp/cliproxy-antigravity.so ./cmd/plugin
cc -O2 -Wall -Wextra -Werror scripts/abi_smoke.c -o /tmp/abi_smoke -ldl
EXPECTED_PLUGIN_VERSION="$(tr -d '[:space:]' < VERSION)" /tmp/abi_smoke /tmp/cliproxy-antigravity.so
node --test scripts/accounts_page_test.mjs
```

All tests must stay deterministic, offline, and never invoke a real `agy` binary.

## CI & Releases

- **`ci.yml`**: Runs `nix flake check --print-build-logs` and Zig CC portable builds on Linux (`ubuntu-latest`), and runs Go tests/builds on Apple Silicon (`macos-15`, natively for `darwin/arm64` and cross-compiled via `clang -arch x86_64` for `darwin/amd64`), checking `lipo -archs` and `otool -L` for unwanted `/opt/homebrew`, `/usr/local`, or `/nix/store` links.
- **`release.yml`**: Triggered on `v*` tags (verified against `VERSION`). Builds all 6 platform archives (`cliproxy-antigravity_<version>_<os>_<arch>.zip`), generates `checksums.txt`, and publishes the GitHub Release.
- **`codeql.yml`**: Exports the Nix devShell toolchain and runs CodeQL Go analysis.

## Syncing with Upstream

This fork tracks [`adeebahmad01/cliproxy-antigravity`](https://github.com/adeebahmad01/cliproxy-antigravity) as `upstream`:

```bash
git fetch upstream
git log --oneline upstream/main
git cherry-pick <commit>   # absorb upstream changes per PR; the local internal/ layout differs from upstream's flat layout
```

After resolving any cherry-pick conflicts against `cmd/plugin/` and `internal/`:
1. If `go.mod` or `go.sum` changed, update `vendorHash` in `nix/package.nix`.
2. Update `VERSION` and `CHANGELOG.md` if syncing an upstream release.
3. Run `nix flake check` to verify Go tests (including `-race`), Windows vet, ABI smoke tests, frontend tests, formatting, and portable builds before pushing.
