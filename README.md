# Android Desk

Android app with a local Go dashboard. **This is experimental and not suitable for real-money trading.** Live buys and sells are disabled; existing live positions require manual management and reconciliation outside the app. The live market feed lacks authority, LP-lock and holder data, so its candidates fail the safety filter. Demo data is not substituted when the live feed fails. Paper and dry-run are simulations, not proof that real trades would succeed.

## Build

The GitHub Actions workflow builds `desk.aar` with gomobile and an Android debug APK (Android 7 / API 24 or newer). Run the workflow manually on the branch or build locally with Go, gomobile, Android SDK/NDK, Java 17 and Gradle 8.7, following `.github/workflows/build-apk.yml`. The APK is a debug build, not a signed release.

## Android configuration

Tap **Pengaturan .env / AI**, edit one `KEY=VALUE` per line, and save to restart the desk. See `.env.example`. Configuration is stored in app-private storage, not encrypted separately; Android backup and screenshots are disabled. Never use a valuable wallet or share your API keys. An existing external `.env` is copied to private storage on first use; delete the old external copy yourself. New versions store dashboard state in private storage; old external state is not automatically migrated.

## Optional AI advice

The previous xAI configuration did not actually make AI requests. Enable the new optional integration using:

```dotenv
DESK_LLM_ENABLED=true
DESK_LLM_BASE_URL=https://api.openai.com/v1
DESK_LLM_MODEL=gpt-4o-mini
DESK_LLM_API_KEY=your-provider-key
```

Use any HTTPS provider supporting the OpenAI-compatible `POST /v1/chat/completions` API, such as xAI, OpenAI, or another compatible service (set its base URL and model). Native Anthropic/Gemini APIs are not supported unless accessed through a compatible gateway. `XAI_API_KEY` and `DESK_GROK_MODEL` are fallback settings. API use may be billed by your provider. Once per cycle, if a candidate passes the filter, the app sends only numeric market metrics and records a short advisory in the log; the response never changes scores or trading decisions. Failures leave deterministic behavior unchanged. Live candidates currently fail the filter pending verified safety data, so advice is normally generated only in demo mode.

## Known limitations

No background-service lifecycle guarantees: Android may stop the desk when the activity is closed or the process is killed. The app cannot reliably monitor positions in the background. There is no transaction confirmation/reconciliation, verified token safety feed, or full independent security audit. Never rely on the dashboard to manage real assets. The app requires internet to obtain live market data or call a provider; it does not include an API subscription or payment mechanism.
