package com.slrev.grokdesk

import org.junit.Assert.*
import org.junit.Test

class EnvSettingsTest {
    @Test fun preserveUnrelatedEntriesAndReplaceDuplicates() {
        val initial = "# comment\nOTHER=keep\nexport DESK_LLM_MODEL=old\nDESK_LLM_MODEL=\"second\"\nSOLANA_PRIVATE_KEY=secret\n"
        assertEquals("second", EnvSettings.value(initial, "DESK_LLM_MODEL"))
        val result = EnvSettings.set(initial, "DESK_LLM_MODEL", "openai/gpt-4o-mini")
        assertEquals("openai/gpt-4o-mini", EnvSettings.value(result, "DESK_LLM_MODEL"))
        assertEquals("secret", EnvSettings.value(result, "SOLANA_PRIVATE_KEY"))
        assertTrue(result.contains("# comment\nOTHER=keep\n"))
        assertEquals(1, result.lines().count { it.startsWith("DESK_LLM_MODEL=") })
        assertFalse(result.contains("export DESK_LLM_MODEL="))
    }

    @Test fun secretsCanBeRemovedWithoutDeletingOtherSettings() {
        val initial = "# SOLANA_PRIVATE_KEY=example\nSOLANA_PRIVATE_KEY=one\nexport SOLANA_PRIVATE_KEY=two\nAI_GATEWAY_API_KEY=untouched\n"
        val result = EnvSettings.remove(initial, "SOLANA_PRIVATE_KEY")
        assertNull(EnvSettings.value(result, "SOLANA_PRIVATE_KEY"))
        assertEquals("untouched", EnvSettings.value(result, "AI_GATEWAY_API_KEY"))
        assertTrue(result.contains("# SOLANA_PRIVATE_KEY=example"))
    }

    @Test fun parsesDotEnvQuotesAndComments() {
        val text = "ONE='hello # there'\nTWO=value # comment\nTHREE=\"quoted\"\n"
        assertEquals("hello # there", EnvSettings.value(text, "ONE"))
        assertEquals("value", EnvSettings.value(text, "TWO"))
        assertEquals("quoted", EnvSettings.value(text, "THREE"))
        assertFalse(EnvSettings.validValue("line\nOTHER=evil"))
        assertFalse(EnvSettings.validValue("line\rOTHER=evil"))
        assertFalse(EnvSettings.validValue("value # would be truncated"))
        assertTrue(EnvSettings.validValue("[1, 2, 3]"))
    }
}
