package com.slrev.grokdesk

import java.net.URI

enum class SecretAction { KEEP, REPLACE, CLEAR }

data class SecretChange(
    val action: SecretAction = SecretAction.KEEP,
    val value: String = ""
)

data class EnvConfig(
    val mode: String = "demo",
    val executionMode: String = "paper",
    val liveConfirm: String = "",
    val intervalSec: String = "30",
    val llmEnabled: Boolean = false,
    val llmProvider: String = "openai-compatible",
    val llmGate: String = "advisory",
    val llmBaseUrl: String = "https://api.x.ai/v1",
    val llmModel: String = "grok-4.7",
    val llmCooldownSec: String = "300",
    val hasLlmApiKey: Boolean = false,
    val hasAiGatewayKey: Boolean = false,
    val hasXaiApiKey: Boolean = false,
    val solanaRpcUrl: String = "",
    val solanaPublicKey: String = "",
    val hasSolanaPrivateKey: Boolean = false,
    val hasJupiterApiKey: Boolean = false,
    val maxLiveTradeUsd: String = "2",
    val fixedTradeUsd: String = "2",
    val minSolForGas: String = "0.02",
    val slippageBps: String = "150",
    val priorityFeeLamports: String = "10000",
    val txConfirmTimeoutSec: String = "45",
    val maxPriceImpactPct: String = "5",
    val rugCheckBaseUrl: String = "https://api.rugcheck.xyz",
    val minLiquidityUsd: String = "40000",
    val maxTop10Pct: String = "25",
    val minLpLockedPct: String = "90",
    val maxChange1hPct: String = "35",
    val takeProfitPct: String = "30",
    val takeProfitFracPct: String = "50",
    val trailGivebackPct: String = "10",
    val stopLossPct: String = "-6",
    val allowSafeToken2022: Boolean = false,
    val xaiModel: String = "grok-4-1-fast",
    val xaiXSearch: Boolean = true,
    val xaiWebSearch: Boolean = false,
    val xaiAllowedHandles: String = "",
    val trenchesEnabled: Boolean = false,
    val trenchesMaxAgeMin: String = "360",
    val maxOpenPositions: String = "3"
)

data class EnvFormInput(
    val mode: String,
    val executionMode: String,
    val intervalSec: String,
    val llmEnabled: Boolean,
    val llmProvider: String,
    val llmBaseUrl: String,
    val llmModel: String,
    val llmCooldownSec: String,
    val llmApiKey: SecretChange = SecretChange(),
    val aiGatewayKey: SecretChange = SecretChange(),
    val clearXaiApiKey: Boolean = false,
    val solanaRpcUrl: String = "",
    val solanaPublicKey: String = "",
    val solanaPrivateKey: SecretChange = SecretChange(),
    val slippageBps: String = "150",
    val priorityFeeLamports: String = "10000",
    val liveConfirm: String = "",
    val llmGate: String = "advisory",
    val maxLiveTradeUsd: String = "2",
    val fixedTradeUsd: String = "2",
    val minSolForGas: String = "0.02",
    val txConfirmTimeoutSec: String = "45",
    val maxPriceImpactPct: String = "5",
    val rugCheckBaseUrl: String = "https://api.rugcheck.xyz",
    val jupiterApiKey: SecretChange = SecretChange(),
    val minLiquidityUsd: String = "40000",
    val maxTop10Pct: String = "25",
    val minLpLockedPct: String = "90",
    val maxChange1hPct: String = "35",
    val takeProfitPct: String = "30",
    val takeProfitFracPct: String = "50",
    val trailGivebackPct: String = "10",
    val stopLossPct: String = "-6",
    val allowSafeToken2022: Boolean = false,
    val xaiModel: String = "grok-4-1-fast",
    val xaiXSearch: Boolean = true,
    val xaiWebSearch: Boolean = false,
    val xaiAllowedHandles: String = "",
    val xaiApiKey: SecretChange = SecretChange(),
    val trenchesEnabled: Boolean = false,
    val trenchesMaxAgeMin: String = "360",
    val maxOpenPositions: String = "3"
)

object EnvSettings {
    const val MAX_ENV_BYTES = 65536
    const val LIVE_CONFIRM_PHRASE = "I_UNDERSTAND_REAL_MONEY"
    const val VERCEL_BASE_URL = "https://ai-gateway.vercel.sh/v1"
    const val DEFAULT_VERCEL_MODEL = "openai/gpt-4o-mini"
    const val XAI_BASE_URL = "https://api.x.ai/v1"
    const val DEFAULT_XAI_MODEL = "grok-4-1-fast"
    const val DEFAULT_RUGCHECK_URL = "https://api.rugcheck.xyz"
    private const val B58_ALPHABET = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

    const val DEFAULT_ENV = """# Default aman: Paper trading. Untuk on-chain live, aktifkan via ikon Pengaturan.
DESK_MODE=demo
DESK_EXECUTION_MODE=paper
DESK_INTERVAL_SEC=30
DESK_GROK_COOLDOWN_SEC=300
DESK_MAX_OPEN_POSITIONS=3
DESK_MAX_LIVE_TRADE_USD=2
DESK_MIN_SOL_FOR_GAS=0.02
DESK_TX_CONFIRM_TIMEOUT_SEC=45
DESK_MAX_PRICE_IMPACT_PCT=5
DESK_RUGCHECK_BASE_URL=https://api.rugcheck.xyz

# API LLM (OpenAI-compatible / xAI / Vercel AI Gateway)
DESK_LLM_ENABLED=false
DESK_LLM_GATE=advisory
DESK_LLM_BASE_URL=https://api.x.ai/v1
DESK_LLM_MODEL=grok-4.7
DESK_LLM_API_KEY=
# Vercel preset: DESK_LLM_PROVIDER=vercel dan AI_GATEWAY_API_KEY=...
# Solana burner wallet & RPC HTTPS:
# SOLANA_RPC_URL=
# SOLANA_PUBLIC_KEY=
# SOLANA_PRIVATE_KEY=
# DESK_LIVE_CONFIRM=
"""

    fun isValidEnvKey(key: String): Boolean {
        if (key.isEmpty()) return false
        for (i in key.indices) {
            val c = key[i]
            val ok = if (i == 0) {
                (c in 'A'..'Z') || (c in 'a'..'z') || c == '_'
            } else {
                (c in 'A'..'Z') || (c in 'a'..'z') || (c in '0'..'9') || c == '_'
            }
            if (!ok) return false
        }
        return true
    }

    fun hasControlChars(value: String): Boolean =
        value.any { it == '\r' || it == '\n' || it == '\u0000' }

    fun normalizePrivateKey(raw: String): String {
        val trimmed = raw.trim().trim('"', '\'')
        if (trimmed.isEmpty()) return ""
        if (trimmed.startsWith("[") && trimmed.endsWith("]")) {
            val compact = trimmed.filterNot { it == '\r' || it == '\n' || it == '\t' || it == ' ' }
            if (compact.length >= 3 && compact.substring(1, compact.length - 1).all { it in '0'..'9' || it == ',' }) {
                return compact
            }
        }
        return trimmed
    }

    fun diagnoseLiveStatus(cfg: EnvConfig): Pair<Boolean, String> {
        if (cfg.executionMode != "live") {
            return false to "Mode saat ini: ${cfg.executionMode.uppercase()} (simulasi)"
        }
        val missing = mutableListOf<String>()
        if (cfg.mode != "live") missing.add("Feed Pasar (DESK_MODE) harus Live")
        if (cfg.liveConfirm != LIVE_CONFIRM_PHRASE) missing.add("Konfirmasi $LIVE_CONFIRM_PHRASE belum dicentang/diisi")
        if (!isValidHttpsRpcUrl(cfg.solanaRpcUrl)) missing.add("SOLANA_RPC_URL HTTPS belum valid")
        if (!cfg.hasSolanaPrivateKey) missing.add("SOLANA_PRIVATE_KEY belum diisi")
        val maxTrade = cfg.maxLiveTradeUsd.toDoubleOrNull() ?: 0.0
        if (!maxTrade.isFinite() || maxTrade <= 0.0) missing.add("DESK_MAX_LIVE_TRADE_USD harus > 0")
        return if (missing.isEmpty()) {
            true to "LIVE ON-CHAIN AKTIF · Semua 6 syarat terpenuhi"
        } else {
            false to "LIVE TERKUNCI — lengkapi: ${missing.joinToString("; ")}"
        }
    }

    fun parseValue(raw: String): String {
        val value = raw.trim()
        if (value.isEmpty()) return ""
        if (value[0] == '"' || value[0] == '\'') {
            val quote = value[0]
            val end = value.indexOf(quote, startIndex = 1)
            if (end >= 1) {
                val inner = value.substring(1, end)
                val rest = value.substring(end + 1).trim()
                if (rest.isEmpty() || rest.startsWith("#")) {
                    return inner
                }
            }
        }
        val commentIdx = value.indexOf(" #")
        return if (commentIdx >= 0) value.substring(0, commentIdx).trim() else value
    }

    fun parseMap(text: String): Map<String, String> {
        val result = linkedMapOf<String, String>()
        for (rawLine in text.lineSequence()) {
            val trimmed = rawLine.trim()
            if (trimmed.isEmpty() || trimmed.startsWith("#")) continue
            val candidate = trimmed.removePrefix("export ").trimStart()
            val eqIdx = candidate.indexOf('=')
            if (eqIdx <= 0) continue
            val key = candidate.substring(0, eqIdx).trim()
            if (!isValidEnvKey(key)) continue
            val value = parseValue(candidate.substring(eqIdx + 1))
            if (!hasControlChars(value)) {
                result[key] = value
            }
        }
        return result
    }

    fun parse(text: String): EnvConfig {
        val map = parseMap(text)
        val mode = if (map["DESK_MODE"]?.trim()?.lowercase() == "live") "live" else "demo"
        val execRaw = map["DESK_EXECUTION_MODE"]?.trim()?.lowercase() ?: "paper"
        val executionMode = when (execRaw) {
            "live" -> "live"
            "dryrun" -> "dryrun"
            else -> "paper"
        }
        val providerRaw = map["DESK_LLM_PROVIDER"]?.trim()?.lowercase() ?: "openai-compatible"
        val llmProvider = when (providerRaw) {
            "vercel" -> "vercel"
            "xai" -> "xai"
            else -> "openai-compatible"
        }
        val gateRaw = map["DESK_LLM_GATE"]?.trim()?.lowercase() ?: "advisory"
        val llmGate = if (gateRaw == "veto") "veto" else "advisory"
        val defaultModel = if (llmProvider == "vercel") DEFAULT_VERCEL_MODEL else (map["DESK_GROK_MODEL"]?.ifBlank { null } ?: "grok-4.7")
        val rugUrl = map["DESK_RUGCHECK_BASE_URL"]?.ifBlank { null }
            ?: map["DESK_RUGCHECK_URL"]?.ifBlank { null }
            ?: DEFAULT_RUGCHECK_URL
        return EnvConfig(
            mode = mode,
            executionMode = executionMode,
            liveConfirm = map["DESK_LIVE_CONFIRM"]?.trim() ?: "",
            intervalSec = map["DESK_INTERVAL_SEC"]?.ifBlank { null } ?: "30",
            llmEnabled = map["DESK_LLM_ENABLED"]?.trim().equals("true", ignoreCase = true),
            llmProvider = llmProvider,
            llmGate = llmGate,
            llmBaseUrl = map["DESK_LLM_BASE_URL"]?.ifBlank { null } ?: XAI_BASE_URL,
            llmModel = map["DESK_LLM_MODEL"]?.ifBlank { null } ?: defaultModel,
            llmCooldownSec = map["DESK_GROK_COOLDOWN_SEC"]?.ifBlank { null } ?: "300",
            hasLlmApiKey = !map["DESK_LLM_API_KEY"].isNullOrBlank(),
            hasAiGatewayKey = !map["AI_GATEWAY_API_KEY"].isNullOrBlank(),
            hasXaiApiKey = !map["XAI_API_KEY"].isNullOrBlank(),
            solanaRpcUrl = map["SOLANA_RPC_URL"]?.trim() ?: "",
            solanaPublicKey = map["SOLANA_PUBLIC_KEY"]?.trim() ?: "",
            hasSolanaPrivateKey = !map["SOLANA_PRIVATE_KEY"].isNullOrBlank(),
            hasJupiterApiKey = !map["DESK_JUPITER_API_KEY"].isNullOrBlank() || !map["JUPITER_API_KEY"].isNullOrBlank(),
            maxLiveTradeUsd = map["DESK_MAX_LIVE_TRADE_USD"]?.ifBlank { null } ?: "2",
            fixedTradeUsd = map["DESK_FIXED_TRADE_USD"]?.ifBlank { null } ?: "2",
            minSolForGas = map["DESK_MIN_SOL_FOR_GAS"]?.ifBlank { null } ?: "0.02",
            slippageBps = map["DESK_SLIPPAGE_BPS"]?.ifBlank { null } ?: "150",
            priorityFeeLamports = map["DESK_PRIORITY_FEE_LAMPORTS"]?.ifBlank { null } ?: "10000",
            txConfirmTimeoutSec = map["DESK_TX_CONFIRM_TIMEOUT_SEC"]?.ifBlank { null } ?: "45",
            maxPriceImpactPct = map["DESK_MAX_PRICE_IMPACT_PCT"]?.ifBlank { null } ?: "5",
            rugCheckBaseUrl = rugUrl,
            minLiquidityUsd = map["DESK_MIN_LIQUIDITY_USD"]?.ifBlank { null } ?: "40000",
            maxTop10Pct = map["DESK_MAX_TOP10_PCT"]?.ifBlank { null } ?: "25",
            minLpLockedPct = map["DESK_MIN_LP_LOCKED_PCT"]?.ifBlank { null } ?: "90",
            maxChange1hPct = map["DESK_MAX_CHANGE_1H_PCT"]?.ifBlank { null } ?: "35",
            takeProfitPct = map["DESK_TAKE_PROFIT_PCT"]?.ifBlank { null } ?: "30",
            takeProfitFracPct = map["DESK_TAKE_PROFIT_FRAC"]?.ifBlank { null }?.toDoubleOrNull()
                ?.let { if (it <= 1.0) (it * 100).toInt().toString() else it.toInt().toString() } ?: "50",
            trailGivebackPct = map["DESK_TRAIL_GIVEBACK_PCT"]?.ifBlank { null } ?: "10",
            stopLossPct = map["DESK_STOP_LOSS_PCT"]?.ifBlank { null } ?: "-6",
            allowSafeToken2022 = map["DESK_ALLOW_SAFE_TOKEN2022"]?.trim().equals("true", ignoreCase = true),
            xaiModel = map["DESK_XAI_MODEL"]?.ifBlank { null } ?: DEFAULT_XAI_MODEL,
            xaiXSearch = !map["DESK_XAI_X_SEARCH"]?.trim().equals("false", ignoreCase = true),
            xaiWebSearch = map["DESK_XAI_WEB_SEARCH"]?.trim().equals("true", ignoreCase = true),
            xaiAllowedHandles = map["DESK_XAI_ALLOWED_HANDLES"]?.trim() ?: "",
            trenchesEnabled = map["DESK_TRENCHES_ENABLED"]?.trim().equals("true", ignoreCase = true),
            trenchesMaxAgeMin = map["DESK_TRENCHES_MAX_AGE_MIN"]?.ifBlank { null } ?: "360",
            maxOpenPositions = map["DESK_MAX_OPEN_POSITIONS"]?.ifBlank { null } ?: "3"
        )
    }

    fun normalizeXHandles(raw: String): List<String> {
        if (raw.isBlank()) return emptyList()
        val seen = linkedSetOf<String>()
        val out = mutableListOf<String>()
        for (part in raw.split(',', ';', ' ', '\t', '\n', '\r')) {
            val h = part.trim().removePrefix("@")
            if (h.isEmpty() || h.length > 15) continue
            if (!h.all { (it in 'a'..'z') || (it in 'A'..'Z') || (it in '0'..'9') || it == '_' }) continue
            if (seen.add(h.lowercase())) {
                out.add(h)
                if (out.size >= 10) break
            }
        }
        return out
    }

    fun isValidHttpsUrl(raw: String): Boolean {
        val trimmed = raw.trim()
        if (trimmed.isEmpty() || hasControlChars(trimmed)) return false
        return try {
            val uri = URI(trimmed)
            uri.scheme.equals("https", ignoreCase = true) &&
                !uri.host.isNullOrBlank() &&
                uri.userInfo == null &&
                uri.rawQuery == null &&
                uri.rawFragment == null
        } catch (_: Exception) {
            false
        }
    }

    fun isValidHttpsRpcUrl(raw: String): Boolean {
        val trimmed = raw.trim()
        if (trimmed.isEmpty() || hasControlChars(trimmed)) return false
        return try {
            val uri = URI(trimmed)
            uri.scheme.equals("https", ignoreCase = true) &&
                !uri.host.isNullOrBlank() &&
                uri.userInfo == null &&
                uri.rawFragment == null
        } catch (_: Exception) {
            false
        }
    }

    fun isValidSolanaAddress(raw: String): Boolean {
        val trimmed = raw.trim()
        if (trimmed.length !in 32..44) return false
        return trimmed.all { B58_ALPHABET.indexOf(it) >= 0 }
    }

    fun validate(input: EnvFormInput): String? {
        val mode = input.mode.trim().lowercase()
        if (mode != "demo" && mode != "live") return "Mode pasar harus demo atau live."

        val execMode = input.executionMode.trim().lowercase()
        if (execMode != "paper" && execMode != "dryrun" && execMode != "live") {
            return "Mode eksekusi harus paper, dryrun, atau live."
        }

        val liveConfirm = input.liveConfirm.trim()
        if (liveConfirm.isNotEmpty() && liveConfirm != LIVE_CONFIRM_PHRASE) {
            return "DESK_LIVE_CONFIRM harus persis $LIVE_CONFIRM_PHRASE atau dikosongkan."
        }

        val interval = input.intervalSec.trim().toDoubleOrNull()
        if (interval == null || !interval.isFinite() || interval < 2.0 || interval > 86400.0) {
            return "Interval harus angka antara 2 dan 86400 detik."
        }

        val cooldown = input.llmCooldownSec.trim().toDoubleOrNull()
        if (cooldown == null || !cooldown.isFinite() || cooldown < 0.0 || cooldown > 86400.0) {
            return "Cooldown AI harus angka antara 0 dan 86400 detik."
        }

        val provider = input.llmProvider.trim().lowercase()
        if (provider != "openai-compatible" && provider != "xai" && provider != "vercel") {
            return "Provider AI tidak dikenali."
        }

        val gate = input.llmGate.trim().lowercase()
        if (gate != "advisory" && gate != "veto") {
            return "Mode Gate AI harus advisory atau veto."
        }

        if (provider == "openai-compatible") {
            val baseUrl = input.llmBaseUrl.trim()
            if (baseUrl.isNotEmpty() && !isValidHttpsUrl(baseUrl)) {
                return "DESK_LLM_BASE_URL harus berupa URL HTTPS yang valid."
            }
        }

        if (hasControlChars(input.llmModel.trim()) || hasControlChars(input.xaiModel.trim())) {
            return "Nama model AI tidak valid."
        }

        val rawHandles = input.xaiAllowedHandles.trim()
        if (rawHandles.isNotEmpty()) {
            if (hasControlChars(rawHandles) || normalizeXHandles(rawHandles).isEmpty()) {
                return "DESK_XAI_ALLOWED_HANDLES berisi handle X tidak valid (gunakan huruf/angka/underscore, maks 10 akun)."
            }
        }

        val rpcUrl = input.solanaRpcUrl.trim()
        if (rpcUrl.isNotEmpty() && !isValidHttpsRpcUrl(rpcUrl)) {
            return "SOLANA_RPC_URL harus berupa URL HTTPS yang valid."
        }

        val pubKey = input.solanaPublicKey.trim()
        if (pubKey.isNotEmpty() && !isValidSolanaAddress(pubKey)) {
            return "SOLANA_PUBLIC_KEY bukan alamat Base58 Solana yang valid."
        }

        val maxTrade = input.maxLiveTradeUsd.trim().toDoubleOrNull()
        if (maxTrade == null || !maxTrade.isFinite() || maxTrade <= 0.0 || maxTrade > 10000.0) {
            return "Maks trade live (USD) harus antara 0.1 dan 10000."
        }

        val fixedTrade = input.fixedTradeUsd.trim().toDoubleOrNull()
        if (fixedTrade == null || !fixedTrade.isFinite() || fixedTrade < 0.0 || (fixedTrade > 0.0 && fixedTrade < 0.05) || fixedTrade > 10000.0) {
            return "Ukuran per trade (USD) harus 0 (pakai % equity) atau antara 0.05 dan 10000."
        }

        val stopLoss = input.stopLossPct.trim().toDoubleOrNull()
        if (stopLoss == null || !stopLoss.isFinite() || stopLoss >= 0.0 || stopLoss < -25.0) {
            return "Stop loss (%) harus antara -25 dan -1."
        }
        val tp1 = input.takeProfitPct.trim().toDoubleOrNull()
        if (tp1 == null || !tp1.isFinite() || tp1 < 10.0 || tp1 > 1000.0) {
            return "Take-profit 1 (%) harus antara 10 dan 1000."
        }
        val tp1Frac = input.takeProfitFracPct.trim().toDoubleOrNull()
        if (tp1Frac == null || !tp1Frac.isFinite() || tp1Frac < 10.0 || tp1Frac > 100.0) {
            return "Porsi jual di TP1 harus antara 10% dan 100%."
        }
        val trailGive = input.trailGivebackPct.trim().toDoubleOrNull()
        if (trailGive == null || !trailGive.isFinite() || trailGive < 3.0 || trailGive > 50.0) {
            return "Trailing giveback harus antara 3% dan 50%."
        }

        val minGas = input.minSolForGas.trim().toDoubleOrNull()
        if (minGas == null || !minGas.isFinite() || minGas < 0.005 || minGas > 10.0) {
            return "Cadangan gas SOL harus antara 0.005 dan 10."
        }

        val slippage = input.slippageBps.trim().toIntOrNull()
        if (slippage == null || slippage !in 1..5000) {
            return "Slippage (BPS) harus antara 1 dan 5000."
        }

        val priorityFee = input.priorityFeeLamports.trim().toIntOrNull()
        if (priorityFee == null || priorityFee !in 0..10_000_000) {
            return "Priority fee harus antara 0 dan 10000000 lamports."
        }

        val confirmTimeout = input.txConfirmTimeoutSec.trim().toIntOrNull()
        if (confirmTimeout == null || confirmTimeout !in 10..180) {
            return "Timeout konfirmasi TX harus antara 10 dan 180 detik."
        }

        val maxImpact = input.maxPriceImpactPct.trim().toDoubleOrNull()
        if (maxImpact == null || !maxImpact.isFinite() || maxImpact < 0.5 || maxImpact > 25.0) {
            return "Maks price impact (%) harus antara 0.5 dan 25."
        }

        val rugUrl = input.rugCheckBaseUrl.trim()
        if (rugUrl.isNotEmpty() && !isValidHttpsUrl(rugUrl)) {
            return "DESK_RUGCHECK_BASE_URL harus berupa URL HTTPS yang valid."
        }

        val minLiq = input.minLiquidityUsd.trim().toDoubleOrNull()
        if (minLiq == null || !minLiq.isFinite() || minLiq < 5000.0 || minLiq > 500000.0) {
            return "Min Likuiditas USD harus antara 5000 dan 500000."
        }

        val maxTop10 = input.maxTop10Pct.trim().toDoubleOrNull()
        if (maxTop10 == null || !maxTop10.isFinite() || maxTop10 < 10.0 || maxTop10 > 50.0) {
            return "Maks Top 10 Holder (%) harus antara 10 dan 50."
        }

        val minLp = input.minLpLockedPct.trim().toDoubleOrNull()
        if (minLp == null || !minLp.isFinite() || minLp < 50.0 || minLp > 100.0) {
            return "Min LP Locked/Burned (%) harus antara 50 dan 100."
        }

        val maxChg1h = input.maxChange1hPct.trim().toDoubleOrNull()
        if (maxChg1h == null || !maxChg1h.isFinite() || maxChg1h < 20.0 || maxChg1h > 300.0) {
            return "Maks Pump 1 Jam (%) harus antara 20 dan 300."
        }

        val trenchesAge = input.trenchesMaxAgeMin.trim().toDoubleOrNull()
        if (trenchesAge == null || !trenchesAge.isFinite() || trenchesAge < 0.0 || trenchesAge > 1440.0) {
            return "Maks Umur Pool Trenches harus antara 0 dan 1440 menit."
        }

        val maxOpenPos = input.maxOpenPositions.trim().toIntOrNull()
        if (maxOpenPos == null || maxOpenPos !in 1..20) {
            return "Maks Posisi Terbuka harus angka bulat antara 1 dan 20."
        }

        val normalizedPriv = if (input.solanaPrivateKey.action == SecretAction.REPLACE) {
            normalizePrivateKey(input.solanaPrivateKey.value)
        } else {
            input.solanaPrivateKey.value
        }
        val secretValues = listOf(
            input.llmApiKey.value,
            input.aiGatewayKey.value,
            input.xaiApiKey.value,
            normalizedPriv,
            input.jupiterApiKey.value
        )
        if (secretValues.any { hasControlChars(it) }) {
            return "Nilai rahasia tidak boleh mengandung baris baru atau karakter kontrol."
        }

        return null
    }

    fun apply(existingText: String, input: EnvFormInput): String {
        val updates = linkedMapOf<String, String>()
        val removals = linkedSetOf<String>()

        val provider = when (input.llmProvider.trim().lowercase()) {
            "vercel" -> "vercel"
            "xai" -> "xai"
            else -> "openai-compatible"
        }
        val execMode = when (input.executionMode.trim().lowercase()) {
            "live" -> "live"
            "dryrun" -> "dryrun"
            else -> "paper"
        }
        val llmGate = if (input.llmGate.trim().lowercase() == "veto") "veto" else "advisory"

        updates["DESK_MODE"] = if (input.mode.trim().lowercase() == "live") "live" else "demo"
        updates["DESK_EXECUTION_MODE"] = execMode
        val lc = input.liveConfirm.trim()
        if (lc.isNotEmpty()) updates["DESK_LIVE_CONFIRM"] = lc else removals.add("DESK_LIVE_CONFIRM")
        updates["DESK_INTERVAL_SEC"] = input.intervalSec.trim()
        updates["DESK_GROK_COOLDOWN_SEC"] = input.llmCooldownSec.trim()
        updates["DESK_LLM_ENABLED"] = if (input.llmEnabled) "true" else "false"
        updates["DESK_LLM_PROVIDER"] = provider
        updates["DESK_LLM_GATE"] = llmGate

        if (provider == "openai-compatible" && input.llmBaseUrl.trim().isNotEmpty()) {
            updates["DESK_LLM_BASE_URL"] = input.llmBaseUrl.trim()
        }
        if (provider != "xai") {
            val model = input.llmModel.trim()
            if (model.isNotEmpty()) {
                updates["DESK_LLM_MODEL"] = model
            }
        }
        val xaiModel = input.xaiModel.trim()
        if (xaiModel.isNotEmpty()) {
            updates["DESK_XAI_MODEL"] = xaiModel
        }
        updates["DESK_XAI_X_SEARCH"] = if (input.xaiXSearch) "true" else "false"
        updates["DESK_XAI_WEB_SEARCH"] = if (input.xaiWebSearch) "true" else "false"
        val normalizedHandles = normalizeXHandles(input.xaiAllowedHandles)
        if (normalizedHandles.isNotEmpty()) {
            updates["DESK_XAI_ALLOWED_HANDLES"] = normalizedHandles.joinToString(",")
        } else {
            removals.add("DESK_XAI_ALLOWED_HANDLES")
        }

        applySecret("DESK_LLM_API_KEY", input.llmApiKey, updates, removals)
        applySecret("AI_GATEWAY_API_KEY", input.aiGatewayKey, updates, removals)
        if (input.clearXaiApiKey || input.xaiApiKey.action == SecretAction.CLEAR) {
            removals.add("XAI_API_KEY")
        } else {
            applySecret("XAI_API_KEY", input.xaiApiKey, updates, removals)
        }

        val rpcUrl = input.solanaRpcUrl.trim()
        if (rpcUrl.isNotEmpty()) updates["SOLANA_RPC_URL"] = rpcUrl else removals.add("SOLANA_RPC_URL")

        val pubKey = input.solanaPublicKey.trim()
        if (pubKey.isNotEmpty()) updates["SOLANA_PUBLIC_KEY"] = pubKey else removals.add("SOLANA_PUBLIC_KEY")

        val normalizedPrivChange = if (input.solanaPrivateKey.action == SecretAction.REPLACE) {
            SecretChange(SecretAction.REPLACE, normalizePrivateKey(input.solanaPrivateKey.value))
        } else {
            input.solanaPrivateKey
        }
        applySecret("SOLANA_PRIVATE_KEY", normalizedPrivChange, updates, removals)
        applySecret("DESK_JUPITER_API_KEY", input.jupiterApiKey, updates, removals)
        if (input.jupiterApiKey.action == SecretAction.CLEAR) {
            removals.add("JUPITER_API_KEY")
        }

        updates["DESK_MAX_LIVE_TRADE_USD"] = input.maxLiveTradeUsd.trim()
        updates["DESK_FIXED_TRADE_USD"] = input.fixedTradeUsd.trim()
        updates["DESK_MIN_SOL_FOR_GAS"] = input.minSolForGas.trim()
        updates["DESK_SLIPPAGE_BPS"] = input.slippageBps.trim()
        updates["DESK_PRIORITY_FEE_LAMPORTS"] = input.priorityFeeLamports.trim()
        updates["DESK_TX_CONFIRM_TIMEOUT_SEC"] = input.txConfirmTimeoutSec.trim()
        updates["DESK_MAX_PRICE_IMPACT_PCT"] = input.maxPriceImpactPct.trim()
        val rugUrl = input.rugCheckBaseUrl.trim()
        if (rugUrl.isNotEmpty()) updates["DESK_RUGCHECK_BASE_URL"] = rugUrl else removals.add("DESK_RUGCHECK_BASE_URL")
        updates["DESK_MIN_LIQUIDITY_USD"] = input.minLiquidityUsd.trim()
        updates["DESK_MAX_TOP10_PCT"] = input.maxTop10Pct.trim()
        updates["DESK_MIN_LP_LOCKED_PCT"] = input.minLpLockedPct.trim()
        updates["DESK_MAX_CHANGE_1H_PCT"] = input.maxChange1hPct.trim()
        updates["DESK_TAKE_PROFIT_PCT"] = input.takeProfitPct.trim()
        updates["DESK_TAKE_PROFIT_FRAC"] = ((input.takeProfitFracPct.trim().toDoubleOrNull() ?: 50.0) / 100.0).toString()
        updates["DESK_TRAIL_GIVEBACK_PCT"] = input.trailGivebackPct.trim()
        updates["DESK_STOP_LOSS_PCT"] = input.stopLossPct.trim()
        updates["DESK_ALLOW_SAFE_TOKEN2022"] = if (input.allowSafeToken2022) "true" else "false"
        updates["DESK_TRENCHES_ENABLED"] = if (input.trenchesEnabled) "true" else "false"
        updates["DESK_TRENCHES_MAX_AGE_MIN"] = input.trenchesMaxAgeMin.trim()
        updates["DESK_MAX_OPEN_POSITIONS"] = input.maxOpenPositions.trim()

        return updateRawText(existingText, updates, removals)
    }

    fun applyVercelPreset(existingText: String): String {
        val map = parseMap(existingText)
        val updates = linkedMapOf(
            "DESK_LLM_PROVIDER" to "vercel",
            "DESK_LLM_ENABLED" to "true",
            "DESK_LLM_MODEL" to DEFAULT_VERCEL_MODEL
        )
        if (!map.containsKey("AI_GATEWAY_API_KEY")) {
            updates["AI_GATEWAY_API_KEY"] = ""
        }
        return updateRawText(existingText, updates, emptySet())
    }

    fun updateRawText(existingText: String, updates: Map<String, String>, removals: Set<String>): String {
        val normalized = existingText.replace("\r\n", "\n")
        val sourceLines = normalized.split("\n").toMutableList()
        while (sourceLines.isNotEmpty() && sourceLines.last().isEmpty()) {
            sourceLines.removeAt(sourceLines.lastIndex)
        }

        val written = mutableSetOf<String>()
        val out = mutableListOf<String>()

        for (rawLine in sourceLines) {
            val trimmed = rawLine.trim()
            if (trimmed.isNotEmpty() && !trimmed.startsWith("#")) {
                val candidate = trimmed.removePrefix("export ").trimStart()
                val eqIdx = candidate.indexOf('=')
                if (eqIdx > 0) {
                    val key = candidate.substring(0, eqIdx).trim()
                    if (key in removals) {
                        continue
                    }
                    if (key in updates) {
                        if (written.add(key)) {
                            out.add(formatEnvLine(key, updates.getValue(key)))
                        }
                        continue
                    }
                }
            }
            out.add(rawLine)
        }

        for ((key, value) in updates) {
            if (key !in removals && written.add(key)) {
                out.add(formatEnvLine(key, value))
            }
        }

        return if (out.isEmpty()) "" else out.joinToString("\n", postfix = "\n")
    }

    private fun applySecret(
        key: String,
        change: SecretChange,
        updates: MutableMap<String, String>,
        removals: MutableSet<String>
    ) {
        when (change.action) {
            SecretAction.CLEAR -> removals.add(key)
            SecretAction.REPLACE -> {
                val trimmed = change.value.trim()
                if (trimmed.isNotEmpty()) {
                    updates[key] = trimmed
                }
            }
            SecretAction.KEEP -> Unit
        }
    }

    private fun formatEnvLine(key: String, value: String): String {
        val needsQuotes = value.contains(" #") || value.startsWith(" ") || value.endsWith(" ")
        return if (needsQuotes && !value.contains('"')) "$key=\"$value\"" else "$key=$value"
    }
}
