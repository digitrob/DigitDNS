package com.digitrob.digitdns.ui

import com.digitrob.digitdns.core.network.RuleMatchDto
import com.digitrob.digitdns.core.network.RuleTestDto

/**
 * The rule tester and the explain screen show the same ordered decision. Keep the
 * wording in one pure helper so a phone never disagrees with itself about which
 * rule won when several matched.
 */

/** One ordered match, e.g. `DIRECT · Custom Direct · exact entry ads.example`. */
fun ruleMatchDetail(match: RuleMatchDto): String = buildList {
    add(match.action)
    if (match.rule.isNotBlank()) add(match.rule)
    if (match.pattern.isNotBlank()) {
        add(
            if (match.pattern.startsWith("*.")) {
                "parent wildcard ${match.pattern}"
            } else {
                "exact entry ${match.pattern}"
            },
        )
    }
    if (match.source.isNotBlank()) add("source ${match.source}")
}.joinToString(" · ")

/** A short name for the sentence that says which instruction won. */
private fun ruleMatchLabel(match: RuleMatchDto): String = when {
    match.rule.equals("Custom Direct", ignoreCase = true) -> "Custom Direct"
    match.rule.equals("Custom Block", ignoreCase = true) -> "Custom Block"
    else -> {
        val action = when (match.action.uppercase()) {
            "DIRECT" -> "Direct"
            "BLOCK" -> "Block"
            "PROXY" -> "Proxy"
            "CUSTOM" -> "Record"
            else -> match.action.ifBlank { "Direct" }
        }
        when (match.source.lowercase()) {
            "custom" -> "Custom $action"
            "blocklist" -> "Blocklist $action"
            "manual" -> "Manual $action"
            else -> action
        }
    }
}

/**
 * Explain the ordered matches in one sentence. Blank for the common single-match
 * case, so the compact card stays compact.
 */
fun ruleMatchSummary(matches: List<RuleMatchDto>, conflict: String = ""): String {
    if (matches.size < 2 && conflict.isBlank()) return ""
    val parts = mutableListOf<String>()
    matches.firstOrNull()?.let { parts += "${ruleMatchLabel(it)} wins" }
    matches.drop(1).forEach { parts += "${ruleMatchLabel(it)} also matched" }
    conflict.takeIf { it.isNotBlank() }?.let { parts += it.trimEnd('.', '!', '?', ' ') }
    return parts.joinToString("; ", postfix = ".")
}

fun ruleTestMatchesSummary(result: RuleTestDto): String =
    ruleMatchSummary(result.matches, result.conflict)

/** Join a source and its pattern without leaving a dangling separator. */
fun ruleDetailPair(first: String, second: String): String =
    listOf(first, second).filter { it.isNotBlank() }.joinToString(" · ")

/** How the winning pattern was written, kept out of the composable to cap complexity. */
fun ruleTestHow(pattern: String): String = when {
    pattern.startsWith("*.") -> "parent wildcard $pattern"
    pattern.isNotEmpty() -> "exact entry $pattern"
    else -> "no rule matched"
}

/** Source and query type are optional on old servers; omit them when absent. */
fun ruleTestOrigin(result: RuleTestDto): String = listOfNotNull(
    result.source.takeIf { it.isNotBlank() }?.let { "source $it" },
    result.qtype.takeIf { it.isNotBlank() }?.let { "query $it" },
).joinToString(" · ")

/** The compact card expands only when there is more than one decision to read. */
fun ruleTestNeedsDetails(result: RuleTestDto): Boolean =
    result.matches.size > 1 || result.conflict.isNotBlank()
