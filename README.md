# Android Desk · 6-Agent Solana Trading Desk

Android app + local Go 6-agent Solana trading desk (**Scout → Filter → Analyst → Executor → Risk → Logger**) with automated on-chain Jupiter v6 execution, fail-closed on-chain token safety checks, and structured LLM API risk gating.

> **High-risk experimental software:** Automated on-chain meme-token trading can lose 100% of allocated funds due to volatility, MEV, rug pulls, RPC outages, or mobile background restrictions. Always test in `paper` / `dryrun` first and use a dedicated **burner wallet** with a strict `DESK_MAX_LIVE_TRADE_USD` cap.

## 6-Agent On-Chain Pipeline

1. **Scout**: Scans live Solana pairs from DexScreener and verifies every candidate passing liquidity/momentum thresholds against **both** Solana RPC (`getAccountInfo` `jsonParsed` — classic SPL Token program, revoked mint & freeze authorities, positive supply) and **RugCheck HTTPS API** (non-rugged, `>=90%` LP locked/burned, non-AMM top-10, dev & insider distribution). Any incomplete or unreachable check fails **closed** (`DataComplete=false`).
2. **Sizing**: every new position uses a **fixed USD amount** (`DESK_FIXED_TRADE_USD`, default `$2`) instead of a percentage of equity, so cost per trade stays predictable; it is clamped by the spendable SOL balance and by `DESK_MAX_LIVE_TRADE_USD`. Set `DESK_FIXED_TRADE_USD=0` to restore the legacy 8%-of-equity mode.
3. **Filter**: Enforces 8 deterministic fail-closed rules (`liq >= $40k`, mint/freeze revoked, LP burned/locked, `top10 <= 25%`, `dev <= 3%`, `bundled <= 10%`, `1h change <= +35%` via `DESK_MAX_CHANGE_1H_PCT` (anti-pump), complete data).
4. **Analyst + LLM API Gate**: Scores survivors (`70+` gate) and optionally calls an HTTPS OpenAI-compatible or Vercel AI Gateway LLM (`DESK_LLM_GATE=advisory` for structured logging or `DESK_LLM_GATE=veto` for bounded `ScoreDelta [-15, +5]` and fail-closed `AVOID` veto). Respects `DESK_GROK_COOLDOWN_SEC` and emergency `STOP`.
5. **Executor**: Supports `paper`, `dryrun` (Jupiter quote + `simulateTransaction`), and `live` on-chain execution protected by a **6-condition double-lock** (`IsLiveExecutionArmed`):
   - `DESK_EXECUTION_MODE=live`
   - `DESK_LIVE_CONFIRM=I_UNDERSTAND_REAL_MONEY`
   - `DESK_MODE=live`
   - Valid HTTPS `SOLANA_RPC_URL` (supports provider query keys such as Helius `?api-key=...`)
   - Valid Ed25519 `SOLANA_PRIVATE_KEY`
   - `DESK_MAX_LIVE_TRADE_USD > 0` and `DESK_MIN_SOL_FOR_GAS >= 0.005`
   Position marks come from the **Jupiter Price API v3** (batch, one request per cycle) with **DexScreener** as fallback; every position carries `price_source`, `last_price_unix`, and a `price_stale` flag, so a cached/slow pair price can no longer make the dashboard lag behind Phantom or silently hide a stop. `DESK_PRICE_STALE_SEC` (default `120`) controls when the dashboard shows "⚠️ basi" and the log emits `HARGA BASI`. The stop loss is configurable with `DESK_STOP_LOSS_PCT` (default `-6`, range `-25..-1`).
   Before signing, every Solana Legacy or Versioned (v0) transaction is parsed and verified in pure Go (`pkg/desk/solana_tx.go`): fee payer must match the wallet pubkey, top-level programs must be on the strict allowlist (including a mandatory Jupiter v6 instruction), cumulative `SystemProgram` SOL outflow must stay within `lamports + 0.05 SOL` rent buffer, non-allowlisted System opcodes and SPL `SetAuthority` are rejected, preflight `simulateTransaction` must succeed, and `getSignatureStatuses` + SPL token balance reconciliation confirm the fill.
6. **Rent reclaimer (ATA cleanup)**: every new token account locks `~0.0015 SOL` of rent, which is a large share of a small position's cost. When a live position is fully sold (manual **Close**, automated exit, or ghost reconciliation) the bot signs a dedicated `SPL CloseAccount` transaction (`pkg/desk/rent.go`, re-verified in pure Go — only `CloseAccount` on the wallet's own accounts, rent always returned to the wallet) so the rent comes back immediately. The dashboard exposes the same sweep on demand via **Klaim Rent** → `POST /api/control {"action":"reclaim_rent"}`, which closes every zero-balance token account (Token + Token-2022) in batches of up to 12 per transaction. Disable the automatic part with `DESK_AUTO_CLOSE_ATA=false`.
7. **Risk**: Continuously monitors open positions with hard stop (`-6%`), **continuous trailing ratchet** (`DESK_TRAIL_ARM_PCT` default `10`, `DESK_TRAIL_GIVEBACK_PCT` default `10` → floor = peak − giveback, monotonically increasing, breakeven lock `+2%` after peak `+15%`, instead of the old four fixed tiers), max hold (`4h`), **take-profit ladder** (`DESK_TAKE_PROFIT_PCT` default `+30%` selling `DESK_TAKE_PROFIT_FRAC` default `50%`, then `DESK_TAKE_PROFIT2_PCT` default `+100%` selling the remainder), automated on-chain exit, manual close (`POST /api/control` `close_position`), automatic **ghost-position reconciliation** (`DESK_GHOST_RECONCILE_SEC`) and manual release (`force_close_position`) for positions whose token was sold outside the bot, and `-15%` daily circuit breaker (`STOP`). Unconfirmed live sells keep positions open for retry rather than dropping real balances.
8. **Logger**: Persists atomic `state.json` and rotated `desk_log.jsonl` audit trails and broadcasts real-time SSE updates.

## Build APK

GitHub Actions builds on pull requests, pushes to `main`, and manual dispatch (`go vet ./...`, `go test -race ./...`, `./scripts/build-apk.sh`, unit tests & APK artifacts).

For a local build on Linux/macOS, install Go 1.24, Java 17, Gradle 8.7, Android SDK platform 34, Android NDK, and Android command-line tools. Set `ANDROID_HOME` (and `ANDROID_NDK_HOME` if needed), then run:

```sh
go vet ./...
go test -race ./...
./scripts/build-apk.sh
```

## Gear Icon (⚙) Settings & Diagnostics

Tap the gear icon (**⚙**) in the Android top bar or Web Dashboard header to manage `.env` across **Desk & Live**, **API LLM**, and **Wallet & RPC**:
- **API LLM**: Supports OpenAI, xAI, custom HTTPS OpenAI-compatible endpoints, and the **Vercel AI Gateway** preset (`https://ai-gateway.vercel.sh/v1`), with an instant **Tes Koneksi AI** (`POST /api/llm/test`) button.
- **Wallet & RPC**: Checks live SOL balance, signer readiness, and exact 6-lock status via **Cek Saldo & Status Wallet** (`GET /api/wallet`).
- **Security**: API keys and `SOLANA_PRIVATE_KEY` are never returned to the browser, stored in app-private storage with Android cloud/D2D backups disabled, protected by `FLAG_SECURE`, CSRF/Origin checks, rate-limited auth, and `127.0.0.1`-only cleartext network policy.

## Ghost Positions (Token Dijual di Luar Bot)

Open positions live in the bot's own ledger (`data/state.json`), so selling a token manually from Phantom (or any other wallet/terminal) is invisible to the bot. Until it is reconciled, that position keeps occupying a slot of `DESK_MAX_OPEN_POSITIONS` and every automated exit fails with `saldo token 0 atau gagal baca SPL balance`, blocking new entries with `Slot penuh (n/m posisi terbuka)`.

Three independent safety nets fix this:

1. **Automatic reconcile** (`pkg/desk/agents.go`): every `DESK_GHOST_RECONCILE_SEC` seconds (default `60`, `0` disables) each live position older than 90s is re-checked on-chain via `getTokenAccountsByOwner`. **Two consecutive zero readings** are required, so a flaky or partial RPC response can never drop a funded position; the second confirmation closes it as `external_close` (PnL recorded as an estimate from the last known price) and frees the slot immediately. RPC errors fail open — the streak is kept and nothing is released unless the node explicitly reports `0`.
2. **Manual release**: every `LIVE` row in the dashboard has a **Lepas** button → `POST /api/control {"action":"force_close_position","position_id":"POS-0001"}`. No swap is sent; the server re-verifies the on-chain balance and answers `409` when the token is still held (use **Close** instead, which sells via Jupiter).
3. **Forced reset**: `POST /api/reset` with body `{"force":true}` resets state even with live positions present, but only when every live position verifies as zero-balance (`409` otherwise).

## Foreground Service & Limitations

Open the app and tap **Mulai** to run the `dataSync` foreground service. Android/OEM battery policies, Doze, reboot restrictions, or Android 15+ `dataSync` timeouts can still pause background execution; do not rely solely on a mobile device for unattended high-value capital management.
