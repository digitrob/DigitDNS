@file:Suppress("MatchingDeclarationName")

package com.digitrob.digitdns.ui.rules

import java.net.Inet6Address
import java.net.InetAddress
import java.util.Locale

/** The record type the DNS Rewrites editor is set to. AUTO infers from the value. */
enum class RewriteType { AUTO, A, AAAA, CNAME }

/** Why a rewrite cannot be saved; the screen maps each to a string resource. */
enum class RewriteProblem { HOST, TARGET, A, AAAA, CNAME, SELF, BROKEN_IPV4 }

/** Hostnames are stored lower-case without a trailing dot, matching the server. */
fun normalizeRewriteHost(value: String): String =
    value.trim().lowercase(Locale.ROOT).trimEnd('.')

/** Address literals are kept as typed; a hostname target is canonicalised. */
fun normalizeRewriteTarget(value: String): String {
    val v = value.trim()
    return if (isIPAddress(v)) v else normalizeRewriteHost(v)
}

/** The badge the row shows: A, AAAA, CNAME, TXT, SPECIAL or empty. */
fun rewriteTypeOf(value: String): String {
    val v = value.trim()
    if (v.isEmpty()) return ""
    return when {
        v.uppercase(Locale.ROOT) in SPECIAL_RCODES -> "SPECIAL"
        v.startsWith("TXT ", ignoreCase = true) -> "TXT"
        isIPv4(v) -> "A"
        isIPAddress(v) -> "AAAA"
        else -> "CNAME"
    }
}

/**
 * Validate one rewrite the way the server does, returning the first problem or
 * null. The server validates the whole map again because only it can see a loop
 * that spans several entries.
 */
fun validateRewrite(domain: String, target: String, type: RewriteType): RewriteProblem? {
    val host = normalizeRewriteHost(domain)
    val value = normalizeRewriteTarget(target)
    return when {
        !RECORD_HOST.matches(host) -> RewriteProblem.HOST
        value.isEmpty() -> RewriteProblem.TARGET
        isBrokenIPv4(value) && !isIPv4(value) -> RewriteProblem.BROKEN_IPV4
        else -> validateTypedRewrite(host, value, type)
    }
}

private fun validateTypedRewrite(host: String, value: String, type: RewriteType): RewriteProblem? =
    when (type) {
        RewriteType.A -> validateA(value)
        RewriteType.AAAA -> validateAAAA(value)
        RewriteType.CNAME -> validateCname(host, value)
        RewriteType.AUTO -> validateAuto(host, value)
    }

private fun validateA(value: String): RewriteProblem? =
    if (isIPv4(value)) null else RewriteProblem.A

private fun validateAAAA(value: String): RewriteProblem? =
    if (isIPv6(value) && !isIPv4(value)) null else RewriteProblem.AAAA

private fun validateCname(host: String, value: String): RewriteProblem? = when {
    isIPAddress(value) || !RECORD_HOST.matches(value) -> RewriteProblem.CNAME
    value == host -> RewriteProblem.SELF
    else -> null
}

private fun validateAuto(host: String, value: String): RewriteProblem? = when {
    isIPAddress(value) -> null
    !RECORD_HOST.matches(value) || isBrokenIPv4(value) -> RewriteProblem.TARGET
    value == host -> RewriteProblem.SELF
    else -> null
}

/** The three outcomes of importing one DNS rewrite table. */
data class RecordImportResult(
    val merged: Map<String, String>,
    val added: Int,
    val updated: Int,
    val unchanged: Int,
    val invalid: List<String>,
) {
    val changed: Int get() = added + updated

    fun summary(): String {
        val parts = mutableListOf("$added added")
        if (updated > 0) parts += "$updated updated"
        if (unchanged > 0) parts += "$unchanged unchanged"
        if (invalid.isNotEmpty()) parts += "${invalid.size} invalid"
        return "DNS rewrites: ${parts.joinToString(", ")}."
    }
}

/**
 * Parse a pasted or uploaded `hostname address` table and merge it into the
 * existing DNS rewrites.
 *
 * The format matches the web panel: one pair per line, separated by whitespace,
 * commas, semicolons or `=`; `#` starts a comment; exact hostnames only. A target
 * may be an IPv4/IPv6 literal or a hostname (served as a CNAME). Existing hosts
 * are updated in place, identical hosts count as unchanged, and duplicate hosts
 * inside the import are rejected rather than letting the last line win.
 */
fun parseRecordImport(text: String, existing: Map<String, String>): RecordImportResult {
    val merged = LinkedHashMap(existing)
    val seen = HashSet<String>()
    var added = 0
    var updated = 0
    var unchanged = 0
    val invalid = mutableListOf<String>()

    text.lineSequence().forEach { raw ->
        val line = raw.substringBefore('#').trim()
        if (line.isEmpty()) return@forEach
        val parts = line.split(Regex("[\\s,;=]+")).filter { it.isNotEmpty() }
        if (parts.size != 2) {
            invalid += line
            return@forEach
        }
        val domain = normalizeRewriteHost(parts[0])
        val target = normalizeRewriteTarget(parts[1])
        if (validateRewrite(domain, target, RewriteType.AUTO) != null || !seen.add(domain)) {
            invalid += line
            return@forEach
        }
        val previous = merged[domain]
        when {
            previous == null -> {
                merged[domain] = target
                added++
            }
            normalizeRewriteTarget(previous) == target -> unchanged++
            else -> {
                merged[domain] = target
                updated++
            }
        }
    }
    return RecordImportResult(merged, added, updated, unchanged, invalid)
}

// A single label is allowed: "nas" is a normal local DNS name.
private val RECORD_HOST = Regex(
    "^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)*$",
)

private val SPECIAL_RCODES = setOf("NXDOMAIN", "REFUSED", "SERVFAIL")

// A four-part all-numeric value is a mistyped address, not a hostname. The
// server rejects it for the same reason.
private fun isBrokenIPv4(value: String): Boolean {
    val parts = value.split('.')
    return parts.size == IPV4_PARTS && parts.all { part -> part.isNotEmpty() && part.all(Char::isDigit) }
}

private fun isIPAddress(value: String): Boolean =
    isIPv4(value) || isIPv6(value)

private fun isIPv4(value: String): Boolean {
    val parts = value.split('.')
    if (parts.size != IPV4_PARTS) return false
    return parts.all { part ->
        part.isNotEmpty() && part.all(Char::isDigit) &&
            (part == "0" || !part.startsWith('0')) &&
            part.toIntOrNull()?.let { it in 0..MAX_OCTET } == true
    }
}

private fun isIPv6(value: String): Boolean {
    val legal = value.contains(':') && !value.contains('%') && value.all { c ->
        c.isDigit() || c == ':' || c == '.' || c.lowercaseChar() in 'a'..'f'
    }
    return legal && runCatching { InetAddress.getByName(value) is Inet6Address }.getOrDefault(false)
}

private const val IPV4_PARTS = 4
private const val MAX_OCTET = 255
