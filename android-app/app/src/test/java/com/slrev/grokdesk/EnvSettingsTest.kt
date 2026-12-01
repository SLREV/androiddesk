package com.slrev.grokdesk

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class EnvSettingsTest {
    @Test
    fun parseHandlesQuotedValuesAndInlineComments() {
        val raw = """
            # Comment line
            export DESK_MODE="live" # trailing comment
            DESK_EXECUTION_MODE='live' # live mode
            DESK_LIVE_CONFIRM=I_UNDERSTAND_REAL_MONEY
            DESK_LLM_GATE=veto
            DESK_MAX_LIVE_TRADE_USD=5
            DESK_MIN_SOL_FOR_GAS=0.03
            DESK_TX_CONFIRM_TIMEOUT_SEC=60
            DESK_MAX_PRICE_IMPACT_PCT=4
            DESK_RUGCHECK_BASE_URL=https://api.rugcheck.xyz
            AI_GATEWAY_API_KEY="vck_secret_123" # prod key
            DESK_LLM_PROVIDER=vercel
            DESK_LLM_ENABLED=true
            DESK_INTERVAL_SEC=45
            DESK_GROK_COOLDOWN_SEC=600
        """.trimIndent()

        val map = EnvSettings.parseMap(raw)
        assertEquals("live", map["DESK_MODE"])
        assertEquals("live", map["DESK_EXECUTION_MODE"])
        assertEquals("vck_secret_123", map["AI_GATEWAY_API_KEY"])

        val cfg = EnvSettings.parse(raw)
        assertEquals("live", cfg.mode)
        assertEquals("live", cfg.executionMode)
        assertEquals("I_UNDERSTAND_REAL_MONEY", cfg.liveConfirm)
        assertEquals("veto", cfg.llmGate)
        assertEquals("5", cfg.maxLiveTradeUsd)
        assertEquals("0.03", cfg.minSolForGas)
        assertEquals("60", cfg.txConfirmTimeoutSec)
        assertEquals("4", cfg.maxPriceImpactPct)
        assertEquals("https://api.rugcheck.xyz", cfg.rugCheckBaseUrl)
        assertEquals("vercel", cfg.llmProvider)
        assertTrue(cfg.llmEnabled)
        assertTrue(cfg.hasAiGatewayKey)
        assertFalse(cfg.hasLlmApiKey)
        assertEquals("45", cfg.intervalSec)
        assertEquals("600", cfg.llmCooldownSec)
    }

    @Test
    fun applyPreservesCommentsCustomKeysAndMaskedSecrets() {
        val original = """
            # Header comment
            CUSTOM_FLAG=keep_me
            DESK_MODE=demo
            DESK_LLM_API_KEY=existing_secret
            XAI_API_KEY=old_xai_secret
            SOLANA_PRIVATE_KEY=existing_priv
        """.trimIndent() + "\n"

        val input = EnvFormInput(
            mode = "live",
            executionMode = "live",
            liveConfirm = EnvSettings.LIVE_CONFIRM_PHRASE,
            intervalSec = "30",
            llmEnabled = true,
            llmProvider = "vercel",
            llmGate = "veto",
            llmBaseUrl = "",
            llmModel = "openai/gpt-4o-mini",
            llmCooldownSec = "300",
            llmApiKey = SecretChange(SecretAction.KEEP),
            aiGatewayKey = SecretChange(SecretAction.REPLACE, "vck_new"),
            clearXaiApiKey = true,
            solanaRpcUrl = "https://mainnet.helius-rpc.com/?api-key=test123",
            solanaPublicKey = "So11111111111111111111111111111111111111112",
            solanaPrivateKey = SecretChange(SecretAction.CLEAR),
            maxLiveTradeUsd = "3.5",
            minSolForGas = "0.02",
            slippageBps = "150",
            priorityFeeLamports = "50000",
            txConfirmTimeoutSec = "45",
            maxPriceImpactPct = "5",
            rugCheckBaseUrl = "https://api.rugcheck.xyz"
        )

        assertNull(EnvSettings.validate(input))
        val updated = EnvSettings.apply(original, input)
        assertTrue(updated.contains("# Header comment"))
        val map = EnvSettings.parseMap(updated)
        assertEquals("keep_me", map["CUSTOM_FLAG"])
        assertEquals("existing_secret", map["DESK_LLM_API_KEY"])
        assertEquals("vck_new", map["AI_GATEWAY_API_KEY"])
        assertFalse(map.containsKey("XAI_API_KEY"))
        assertFalse(map.containsKey("SOLANA_PRIVATE_KEY"))
        assertEquals("vercel", map["DESK_LLM_PROVIDER"])
        assertEquals("veto", map["DESK_LLM_GATE"])
        assertEquals("live", map["DESK_EXECUTION_MODE"])
        assertEquals(EnvSettings.LIVE_CONFIRM_PHRASE, map["DESK_LIVE_CONFIRM"])
        assertEquals("https://mainnet.helius-rpc.com/?api-key=test123", map["SOLANA_RPC_URL"])
        assertEquals("2", map["DESK_FIXED_TRADE_USD"])
    }

    @Test
    fun validateEnforcesHttpsLiveConfirmAndNumericBounds() {
        val base = EnvFormInput(
            mode = "live",
            executionMode = "live",
            liveConfirm = EnvSettings.LIVE_CONFIRM_PHRASE,
            intervalSec = "30",
            llmEnabled = true,
            llmProvider = "openai-compatible",
            llmGate = "veto",
            llmBaseUrl = "https://api.openai.com/v1",
            llmModel = "gpt-4o-mini",
            llmCooldownSec = "300",
            solanaRpcUrl = "https://mainnet.helius-rpc.com/?api-key=demo"
        )
        assertNull(EnvSettings.validate(base))
        assertNotNull(EnvSettings.validate(base.copy(executionMode = "invalid")))
        assertNotNull(EnvSettings.validate(base.copy(liveConfirm = "WRONG_PHRASE")))
        assertNotNull(EnvSettings.validate(base.copy(llmGate = "auto")))
        assertNotNull(EnvSettings.validate(base.copy(llmBaseUrl = "http://api.openai.com/v1")))
        assertNotNull(EnvSettings.validate(base.copy(solanaRpcUrl = "http://127.0.0.1:8899")))
        assertNotNull(EnvSettings.validate(base.copy(rugCheckBaseUrl = "http://api.rugcheck.xyz")))
        assertNotNull(EnvSettings.validate(base.copy(intervalSec = "NaN")))
        assertNotNull(EnvSettings.validate(base.copy(intervalSec = "1")))
        assertNotNull(EnvSettings.validate(base.copy(llmCooldownSec = "-5")))
        assertNotNull(EnvSettings.validate(base.copy(maxLiveTradeUsd = "0")))
        assertNotNull(EnvSettings.validate(base.copy(fixedTradeUsd = "0.01")))
        assertNull(EnvSettings.validate(base.copy(fixedTradeUsd = "0")))
        assertNull(EnvSettings.validate(base.copy(fixedTradeUsd = "2.5")))
        assertNotNull(EnvSettings.validate(base.copy(minSolForGas = "0.001")))
        assertNotNull(EnvSettings.validate(base.copy(txConfirmTimeoutSec = "5")))
        assertNotNull(EnvSettings.validate(base.copy(maxPriceImpactPct = "50")))
        assertNotNull(EnvSettings.validate(base.copy(minLiquidityUsd = "1000")))
        assertNotNull(EnvSettings.validate(base.copy(maxTop10Pct = "80")))
        assertNotNull(EnvSettings.validate(base.copy(minLpLockedPct = "10")))
        assertNotNull(EnvSettings.validate(base.copy(maxChange1hPct = "500")))
        assertNotNull(EnvSettings.validate(base.copy(solanaPublicKey = "not-base58-0OIl")))
        assertNotNull(EnvSettings.validate(base.copy(llmApiKey = SecretChange(SecretAction.REPLACE, "bad\nkey"))))
    }

    @Test
    fun vercelPresetRetainsOtherSettings() {
        val raw = "DESK_MODE=demo\nSOLANA_RPC_URL=https://api.mainnet-beta.solana.com\n"
        val updated = EnvSettings.applyVercelPreset(raw)
        val map = EnvSettings.parseMap(updated)
        assertEquals("vercel", map["DESK_LLM_PROVIDER"])
        assertEquals("true", map["DESK_LLM_ENABLED"])
        assertEquals("openai/gpt-4o-mini", map["DESK_LLM_MODEL"])
        assertEquals("https://api.mainnet-beta.solana.com", map["SOLANA_RPC_URL"])
        assertTrue(map.containsKey("AI_GATEWAY_API_KEY"))
    }

    @Test
    fun normalizePrivateKeyCompactsMultilineJsonArray() {
        val multiline = "[\n  1, 2, 3,\n  4, 5, 6\n]"
        assertEquals("[1,2,3,4,5,6]", EnvSettings.normalizePrivateKey(multiline))

        val input = EnvFormInput(
            mode = "live",
            executionMode = "live",
            liveConfirm = EnvSettings.LIVE_CONFIRM_PHRASE,
            intervalSec = "30",
            llmEnabled = false,
            llmProvider = "vercel",
            llmBaseUrl = "https://api.x.ai/v1",
            llmModel = "openai/gpt-4o-mini",
            llmCooldownSec = "300",
            solanaRpcUrl = "https://mainnet.helius-rpc.com/?api-key=abc",
            solanaPrivateKey = SecretChange(SecretAction.REPLACE, multiline)
        )
        assertNull(EnvSettings.validate(input))
        val written = EnvSettings.apply("", input)
        assertEquals("[1,2,3,4,5,6]", EnvSettings.parseMap(written)["SOLANA_PRIVATE_KEY"])
    }

    @Test
    fun diagnoseLiveStatusReportsMissingLocksAndArmedState() {
        val missing = EnvSettings.parse(
            """
            DESK_MODE=demo
            DESK_EXECUTION_MODE=live
            SOLANA_RPC_URL=https://api.mainnet-beta.solana.com
            """.trimIndent()
        )
        val (armedMissing, msgMissing) = EnvSettings.diagnoseLiveStatus(missing)
        assertFalse(armedMissing)
        assertTrue(msgMissing.contains("DESK_MODE"))
        assertTrue(msgMissing.contains(EnvSettings.LIVE_CONFIRM_PHRASE))
        assertTrue(msgMissing.contains("SOLANA_PRIVATE_KEY"))

        val ready = EnvSettings.parse(
            """
            DESK_MODE=live
            DESK_EXECUTION_MODE=live
            DESK_LIVE_CONFIRM=I_UNDERSTAND_REAL_MONEY
            SOLANA_RPC_URL=https://api.mainnet-beta.solana.com
            SOLANA_PRIVATE_KEY=[1,2,3]
            DESK_MAX_LIVE_TRADE_USD=2
            """.trimIndent()
        )
        val (armedReady, msgReady) = EnvSettings.diagnoseLiveStatus(ready)
        assertTrue(armedReady)
        assertTrue(msgReady.contains("AKTIF"))
    }

    @Test
    fun xaiModePreservesOpenRouterCredentialsAndNormalizesHandles() {
        val original = """
            DESK_MODE=live
            DESK_LLM_PROVIDER=openai-compatible
            DESK_LLM_BASE_URL=https://openrouter.ai/api/v1
            DESK_LLM_MODEL=qwen/qwen3-coder:free
            DESK_LLM_API_KEY=sk-or-v1-keepme
        """.trimIndent() + "\n"

        val input = EnvFormInput(
            mode = "live",
            executionMode = "paper",
            intervalSec = "8",
            llmEnabled = true,
            llmProvider = "xai",
            llmBaseUrl = "https://openrouter.ai/api/v1",
            llmModel = "qwen/qwen3-coder:free",
            llmCooldownSec = "300",
            xaiModel = "grok-4-1-fast",
            xaiXSearch = true,
            xaiWebSearch = false,
            xaiAllowedHandles = "@lookonchain, solana, @LOOKONCHAIN, bad-handle!",
            xaiApiKey = SecretChange(SecretAction.REPLACE, "xai-test-key-123")
        )
        assertNull(EnvSettings.validate(input))
        val updated = EnvSettings.apply(original, input)
        val map = EnvSettings.parseMap(updated)
        assertEquals("xai", map["DESK_LLM_PROVIDER"])
        assertEquals("grok-4-1-fast", map["DESK_XAI_MODEL"])
        assertEquals("true", map["DESK_XAI_X_SEARCH"])
        assertEquals("false", map["DESK_XAI_WEB_SEARCH"])
        assertEquals("lookonchain,solana", map["DESK_XAI_ALLOWED_HANDLES"])
        assertEquals("xai-test-key-123", map["XAI_API_KEY"])
        // OpenRouter settings remain untouched for instant switch-back.
        assertEquals("https://openrouter.ai/api/v1", map["DESK_LLM_BASE_URL"])
        assertEquals("qwen/qwen3-coder:free", map["DESK_LLM_MODEL"])
        assertEquals("sk-or-v1-keepme", map["DESK_LLM_API_KEY"])

        val reparsed = EnvSettings.parse(updated)
        assertEquals("xai", reparsed.llmProvider)
        assertEquals("grok-4-1-fast", reparsed.xaiModel)
        assertTrue(reparsed.xaiXSearch)
        assertFalse(reparsed.xaiWebSearch)
        assertEquals("lookonchain,solana", reparsed.xaiAllowedHandles)
        assertTrue(reparsed.hasXaiApiKey)
        assertTrue(reparsed.hasLlmApiKey)

        // Invalid handles rejected
        assertNotNull(EnvSettings.validate(input.copy(xaiAllowedHandles = "!!!bad!!!")))
    }

    @Test
    fun trenchesSettingsParseValidateAndApply() {
        val input = EnvFormInput(
            mode = "live",
            executionMode = "paper",
            intervalSec = "8",
            llmEnabled = false,
            llmProvider = "openai-compatible",
            llmBaseUrl = "https://openrouter.ai/api/v1",
            llmModel = "openai/gpt-4o-mini",
            llmCooldownSec = "300",
            trenchesEnabled = true,
            trenchesMaxAgeMin = "180",
            maxOpenPositions = "6"
        )
        assertNull(EnvSettings.validate(input))
        assertNotNull(EnvSettings.validate(input.copy(trenchesMaxAgeMin = "-1")))
        assertNotNull(EnvSettings.validate(input.copy(trenchesMaxAgeMin = "2000")))
        assertNotNull(EnvSettings.validate(input.copy(maxOpenPositions = "0")))
        assertNotNull(EnvSettings.validate(input.copy(maxOpenPositions = "25")))

        val written = EnvSettings.apply("DESK_MODE=live\n", input)
        val map = EnvSettings.parseMap(written)
        assertEquals("true", map["DESK_TRENCHES_ENABLED"])
        assertEquals("180", map["DESK_TRENCHES_MAX_AGE_MIN"])
        assertEquals("6", map["DESK_MAX_OPEN_POSITIONS"])

        val cfg = EnvSettings.parse(written)
        assertTrue(cfg.trenchesEnabled)
        assertEquals("180", cfg.trenchesMaxAgeMin)
        assertEquals("6", cfg.maxOpenPositions)
    }
}
