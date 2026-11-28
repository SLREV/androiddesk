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

## Known limitations

Android may stop or delay the foreground service as described above. The app cannot reliably monitor positions around the clock. There is no transaction confirmation/reconciliation, verified token safety feed, or full independent security audit. Never rely on the dashboard to manage real assets. The app requires internet to obtain live market data or call a provider; it does not include an API subscription or payment mechanism.
