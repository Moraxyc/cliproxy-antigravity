# Accounts & Quotas

## Multiple Accounts

`agy` stores its login, settings, and sessions in `$HOME/.gemini/antigravity-cli`. To serve multiple Antigravity accounts, each account uses its own `HOME` directory. The plugin invokes `agy` with `HOME` and `USERPROFILE` pointing at the account's home, sets `AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1`, and on Linux isolates D-Bus/Secret Service (`DBUS_SESSION_BUS_ADDRESS=/dev/null`, `SSH_CONNECTION=127.0.0.1 1 127.0.0.1 22`) so accounts never collide in the desktop keyring.

### Adding Accounts via the CLIProxyAPI Panel

The plugin registers an **Antigravity accounts** sidebar page and an **Antigravity CLI** card on the OAuth login page (supported on Linux and macOS):

1. Click **Add account**, copy or open the Google sign-in URL, and sign in.
2. Paste the returned Google authorization code (on the sidebar page) or full callback URL (on the OAuth card).
3. The plugin runs official `agy` sign-in inside a fresh home under `accounts_dir` (default `~/.agy-accounts`) and writes an auth JSON file in CLIProxyAPI's `auth-dir`.

Panel notes:
- The page lists accounts one page at a time (20/50/100 per page), supports filtering by email, and loads usage limits per account on demand (**Show limits**) instead of probing every account on page load.
- **Hide email addresses** masks emails, auth filenames, and home paths in the browser view only and clears/hides the email search box.
- **Disable** takes an account out of rotation and retires its `model.for_auth` registrations.
- **Remove** deletes the auth file while keeping the signed-in home on disk, writing a `.cpa-auth-file-issued` marker so `accounts_dir` will not recreate a deleted auth file on restart.

### Adding Accounts Manually

1. Sign in to each account in its own directory:

   ```bash
   mkdir -p ~/.agy-accounts/work ~/.agy-accounts/personal
   HOME=~/.agy-accounts/work agy
   HOME=~/.agy-accounts/personal agy
   ```

2. Set `accounts_dir` in `config.yaml` (or create `antigravity-<name>.json` files manually in `auth-dir` with `"type": "agy"` and `"home": "/path/to/home"`):

   ```yaml
   plugins:
     configs:
       cliproxy-antigravity:
         accounts_dir: "~/.agy-accounts"
   ```

Without an enabled `agy` auth file, no `agy` models are registered. An auth file omitting `home` uses the CLIProxyAPI process `HOME`.

`POST /v8/management/plugins/cliproxy-antigravity/models/refresh` re-registers static and per-account models with CLIProxyAPI. Discovery can reuse the account catalog (1 minute) and the resident ACP worker’s model list (1 hour).

### Routing Across Accounts

For new chats without `conversation_id`, CLIProxyAPI selects an eligible account using `routing.strategy` (`round-robin`, `fill-first`, or `weighted-round-robin` with numeric `weight` fields in auth files). Warm ACP turns emit `X-AGY-ACP-Transcript` for soft affinity and fall back cleanly when the pinned account is cooling down.

## Usage Limits & Quota Headers

With `limits_tracking: true` (default), the plugin reads weekly and 5-hour quotas per model group via `agy usage --json` (falling back to `/usage` on older CLI builds) and exposes them in three ways:

1. **Management API**:
   - `GET /v0/management/agy/limits` (default account, or `?file=<auth-file.json>` for a single Antigravity account; add `&refresh=1` to bypass the cache)
   - `GET /v0/management/agy/accounts` (account list with host runtime status, host-registered models, and already-cached limits without probing; add `?limits=1` to probe missing limits with concurrency capped at 4, or `?refresh=1` to force-refresh)
   - `POST /v0/management/agy/accounts/reset-cooldown` (clears plugin local cooldown cache and calls `host.routing.reset_cooldown` for the matching `auth_index` or `file` without modifying token files)
2. **CLIProxyAPI Quota API**: Use `GET`, `POST`, or `DELETE` on `/v8/management/plugins/cliproxy-antigravity/quota` to describe, fetch, or reset quota. `quota.reset` clears the plugin's local runtime exhaustion cache and marks cached usage limits stale (remote Antigravity quota still refreshes on Google's schedule). If `agy usage` reports an account verification challenge, `quota.fetch` returns the non-retryable `agy_validation_required` plugin error (including the validated Google continuation URL when available) instead of serving stale cached quota, and `/v0/management/agy/{accounts,limits}` expose `code: "agy_validation_required"` and `verification_url` for the accounts page without disabling or cooling the credential.
3. **Response Headers** (forwarded when `requests.passthrough-headers: true` is set in CLIProxyAPI):
   - `X-AGY-Limit-Group`
   - `X-AGY-Limit-Weekly-Remaining`, `X-AGY-Limit-Weekly-Reset` (and `5h` / window equivalents)
   - `X-Antigravity-Quota-5h-Remaining-Fraction`, `X-Antigravity-Quota-5h-Reset`
   - `X-Antigravity-Quota-1d-Remaining-Fraction`, `X-Antigravity-Quota-1d-Reset`
   - `X-Antigravity-Quota-7d-Remaining-Fraction`, `X-Antigravity-Quota-7d-Reset`

Background usage polling skips cooling accounts and accounts with all known quota groups exhausted until reset. After a terminal account error, polling pauses for 15 minutes. Explicit invalidation and binary changes bypass these checks.

### Error Classification & Runtime Cooldowns

- Client payload faults return `request_scoped` (`400`) without cooling down credentials; unrecognized models return `model_not_found` (`404`); pre-connection network/dial/TLS errors return `transient_transport` (`502`) so CLIProxyAPI retries without cooling credentials.
- Server-side `503` / `MODEL_CAPACITY_EXHAUSTED` / leading `⚠` capacity banners preserve HTTP `503` (`agy_service_unavailable`, defaulting to a 120s cooldown when `agy` omits a retry delay) without marking account quota caches stale.
- With both `limits_tracking` and `enforce_limits` enabled, ACP and print requests (streaming or not) check quota before generation. A zero remaining fraction in an enabled bucket with a future reset blocks every listed model for that account. Unknown or ambiguous models and prefix-only matches are not blocked, and a generic 429 or capacity error alone cannot establish group exhaustion. On a cold or invalidated cache requests wait up to 750 ms for a shared usage probe; if it is slow or fails the plugin uses the last known limits until their reset, or allows generation when there is no confirmed exhaustion, and a slow probe continues in the background. A successful refresh replaces the previous limits so recovery can take effect before reset.
- Quota/rate-limit errors (`agy_rate_limit` / `agy_quota_exhausted`, HTTP `429`) extract `retry_after_seconds` from `AGY_ERROR` stderr payloads, reset phrases/timestamps, JSON `retry_delay` / `quota_reset_delay` fields, or inline `⚠` warning banners, and stay scoped to the affected model or quota group.
- Account-wide plugin cooldowns (`agy_account_cooling`, HTTP `429`) apply only to retryable invalid-license rejections (`agy_license_unavailable`, 30s default) and retire that account's resident ACP worker. Resetting cooldown via the Accounts page or `quota.reset` clears both quota exhaustion and license cooldown entries.
- Pure eligibility/verification rejections (`agy_account_not_eligible` / `validation_required`) stay retryable HTTP `403` and never disable credentials. Mixed `403` payloads combining verification wording with strict policy denials (such as `AI_POLICY_REQUIRED`, `UNSUPPORTED_CLIENT`, `ACCOUNT_SUSPENDED`, or an earlier `TOS_VIOLATION` record) stay terminal and never downgrade into retryable `validation_required` failover. Terms of Service auto-disabling (`auto_disable_tos: true`) is opt-in, requires a structured upstream `TOS_VIOLATION` / `SERVICE_SUSPENDED` reason plus an explicit account `home`, persists via `host.auth.save`, and returns retryable HTTP `503` (`agy_tos_disabled`) for silent same-request failover once confirmed.
- Streaming failures propagate structured `error_detail` via `host.stream.close` to preserve their HTTP status and `retry_after_seconds`.
