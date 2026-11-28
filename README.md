# Android Desk

Android app with a local Go dashboard. **This is experimental and not suitable for real-money trading.** Live buys and sells are disabled; existing live positions require manual management and reconciliation outside the app. The live market feed lacks authority, LP-lock and holder data, so its candidates fail the safety filter. Demo data is not substituted when the live feed fails. Paper and dry-run are simulations, not proof that real trades would succeed.

## Build APK

GitHub Actions builds on pull requests, pushes to `main`, and manual dispatch. Download the **GrokBotDesk-APK** artifact from a successful workflow run; it contains `app-debug.apk`, a debug-signed APK, not a signed release. The workflow runs Android local unit tests and compiles an Android instrumentation test APK, but does not run instrumentation tests on an emulator.

For a local build on Linux/macOS, install Go 1.24, Java 17, Gradle 8.7, Android SDK platform 34, Android NDK, and the Android command-line tools. Set `ANDROID_HOME` (and, if necessary, `ANDROID_NDK_HOME`), then run:

```sh
go test ./...
./scripts/build-apk.sh
```

The script installs a pinned gomobile version, builds the Go AAR in a temporary module, and builds the APK at `android-app/app/build/outputs/apk/debug/app-debug.apk`. Dependencies need network access. To run the instrumentation test on a connected emulator/device, after building run `cd android-app && gradle connectedDebugAndroidTest`.

## Foreground service

Open the app and tap **Mulai layanan**. The foreground notification remains visible while the desk is active, including after the app's screen closes; use **Hentikan** in the app or notification to stop it. Allow notifications on Android 13+ so the notification is visible in the notification drawer (the service can run without that permission). Saving settings reloads the running desk; otherwise settings apply on the next start. The app attempts to restart a previously enabled service after reboot, and uses Android's sticky restart after ordinary process termination. An explicit stop disables reboot restart.

This is **not a 24/7 guarantee**: Android or device vendors can restrict or kill foreground services, Doze can delay timers and network, reboot/background-start restrictions may block restart, and force-stop or the Android active-apps stop control may prevent automatic recovery. Android 15+ may also restrict data-sync services, particularly for apps targeting newer SDKs. If it stops, open the app and start it again. Battery optimization settings can affect behavior; no wake lock or battery-optimization exemption is requested. Continuous operation uses battery, data and potentially paid LLM calls. Do not rely on this app for time-critical or real-money position monitoring.

## Android configuration

Tap the small **gear icon** beside the service controls to open structured AI and Solana wallet settings. Enter a new API key or private key to replace it; leave the field blank to keep the saved key, or use the corresponding delete checkbox. Keys are masked in the form and are not prefilled. The advanced raw `.env` editor is available after an explicit warning and displays secrets in plain text. Saving restarts a running desk. See `.env.example`. Configuration and keys are stored in app-private storage, **not encrypted separately**; Android backup and screenshots are disabled. Never use a valuable wallet or share your keys. The private-key field is for configuration only: live trading remains locked and saving a key does not enable transactions. An existing external `.env` is copied to private storage on first use; delete the old external copy yourself. New versions store dashboard state in private storage; old external state is not automatically migrated.

## Optional AI advice

The previous xAI configuration did not actually make AI requests. Enable the new optional integration using:

```dotenv
DESK_LLM_ENABLED=true
DESK_LLM_BASE_URL=https://api.openai.com/v1
DESK_LLM_MODEL=gpt-4o-mini
DESK_LLM_API_KEY=your-provider-key
```

Use any HTTPS provider supporting the OpenAI-compatible `POST /v1/chat/completions` API, such as xAI, OpenAI, or another compatible service (set its base URL and model). Native Anthropic/Gemini APIs are not supported unless accessed through a compatible gateway. `XAI_API_KEY` and `DESK_GROK_MODEL` are fallback settings. API use may be billed by your provider. Once per cycle, if a candidate passes the filter, the app sends only numeric market metrics and records a short advisory in the log; the response never changes scores or trading decisions. Failures leave deterministic behavior unchanged. Live candidates currently fail the filter pending verified safety data, so advice is normally generated only in demo mode.

### Vercel AI Gateway

In Android settings, enable AI advice, choose **vercel**, enter your Vercel AI Gateway key and a model such as `openai/gpt-4o-mini`, and save. Other `.env` settings are retained. Alternatively, configure manually in the advanced editor:

```dotenv
DESK_LLM_PROVIDER=vercel
DESK_LLM_ENABLED=true
DESK_LLM_MODEL=openai/gpt-4o-mini
AI_GATEWAY_API_KEY=your-vercel-ai-gateway-key
```

The preset uses Vercel's fixed HTTPS endpoint `https://ai-gateway.vercel.sh/v1/chat/completions`, with a Gateway API key as a bearer token. It ignores `DESK_LLM_BASE_URL`, `DESK_LLM_API_KEY` and `XAI_API_KEY` so switching providers does not send an old provider's key to Vercel. Models use Vercel's `provider/model` IDs; availability and pricing depend on your Vercel account. See the [Vercel Chat Completions documentation](https://vercel.com/docs/ai-gateway/sdks-and-apis/openai-chat-completions) and [model catalog](https://vercel.com/ai-gateway/models). No Vercel deployment is required.

To use xAI or a custom OpenAI-compatible endpoint again, remove `DESK_LLM_PROVIDER` or set it to `openai-compatible` and configure `DESK_LLM_BASE_URL`, `DESK_LLM_MODEL`, and `DESK_LLM_API_KEY` (or the legacy xAI settings). An unknown provider name fails closed. API calls remain optional, may incur charges, and are advisory only; live trading remains disabled.

## Transaction safeguards and live readiness

For the requested future live mode, configuration is capped at **$1 per trade, $5 in purchases per day, and $2 in daily losses**; values may be reduced but not raised. These are currently configuration checks only: there is **no durable daily spending/loss ledger yet**, so the daily caps are not enforced against transactions. Live trading, signing and broadcasting remain locked. The Scout/Filter rejects missing or invalid security data; a verified token-risk source, including independent on-chain validation, has not yet been integrated.

Signing and transaction broadcast are blocked independently of execution mode, including direct broadcast calls. Dry-run quotes must match the requested mints, input and swap mode, have a valid minimum output and no more than 5% configured slippage. Invalid amounts, inconsistent 64-byte keypairs, malformed balances, failed or incomplete simulation responses and oversized responses are rejected. A STOP during a dry-run prevents recording a new position. Provider responses do not establish transaction safety, and dry-run SOL prices may use a fallback; simulation is not an on-chain confirmation.

Paper positions use a -6% hard stop and trailing floors of 0%, 12%, 35%, and 80% after peak gains of 12%, 25%, 60%, and 120%, respectively. These are simulated signals; when live-feed prices are unavailable, paper exits are deferred rather than based on stale quotes. They do not sell any real holdings and cannot guarantee execution at a particular price.

**Live trading is still disabled.** Before any live functionality can be considered, it needs verified token and liquidity data, trusted fresh prices and quote-age/price-impact checks, independent decoding and validation of transaction instructions and signers, fee and spending limits, preflight, confirmation and durable reconciliation of submitted/unknown transactions, and an independent security review. Previously opened live positions require manual reconciliation; do not rely on this app to manage them.

## Known limitations

Android may stop or delay the foreground service as described above. The app cannot reliably monitor positions around the clock. There is no transaction confirmation/reconciliation, verified token safety feed, or full independent security audit. Never rely on the dashboard to manage real assets. The app requires internet to obtain live market data or call a provider; it does not include an API subscription or payment mechanism.
