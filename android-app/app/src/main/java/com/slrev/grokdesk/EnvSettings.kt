package com.slrev.grokdesk

/** Edits only selected .env entries and preserves all unrelated lines. */
internal object EnvSettings {
    private fun entry(line: String): Pair<String, String>? {
        var text = line.trim()
        if (text.isEmpty() || text.startsWith('#')) return null
        if (text.startsWith("export ")) text = text.removePrefix("export ").trimStart()
        val separator = text.indexOf('=')
        if (separator <= 0) return null
        return text.substring(0, separator).trim() to text.substring(separator + 1).trim()
    }

    fun value(text: String, key: String): String? {
        val raw = text.lineSequence().mapNotNull(::entry).filter { it.first == key }.lastOrNull()?.second ?: return null
        return if (raw.length >= 2 && ((raw.first() == '"' && raw.last() == '"') || (raw.first() == '\'' && raw.last() == '\''))) {
            raw.substring(1, raw.length - 1)
        } else raw.substringBefore(" #").trim()
    }

    fun set(text: String, key: String, value: String): String {
        val lines = text.lines().filterNot { entry(it)?.first == key }.toMutableList()
        while (lines.isNotEmpty() && lines.last().isEmpty()) lines.removeAt(lines.lastIndex)
        lines.add("$key=$value")
        return lines.joinToString("\n", postfix = "\n")
    }

    fun remove(text: String, key: String): String {
        val lines = text.lines().filterNot { entry(it)?.first == key }.toMutableList()
        while (lines.isNotEmpty() && lines.last().isEmpty()) lines.removeAt(lines.lastIndex)
        return lines.joinToString("\n", postfix = "\n")
    }

    fun validValue(value: String): Boolean = !value.contains('\n') && !value.contains('\r') && !value.contains(" #")
}
