@file:Suppress("MagicNumber", "ReturnCount")

package com.digitrob.digitdns.ui.stream

import java.util.Locale

/**
 * True for a private or local reverse-DNS name: RFC1918, CGNAT, loopback,
 * link-local and IPv6 ULA/link-local. The live log uses this to hide the LAN
 * reverse lookups that otherwise drown the useful rows.
 */
internal fun isPrivateReverseDomain(domain: String): Boolean {
    val name = domain.trim().lowercase(Locale.ROOT).removeSuffix(".")
    if (name.endsWith(".in-addr.arpa")) {
        return isPrivateIPv4Reverse(name.removeSuffix(".in-addr.arpa"))
    }
    if (name.endsWith(".ip6.arpa")) {
        return isPrivateIPv6Reverse(name.removeSuffix(".ip6.arpa"))
    }
    return false
}

private fun isPrivateIPv4Reverse(prefix: String): Boolean {
    val labels = prefix.split('.')
    if (labels.size < 4) return false
    val octets = labels.takeLast(4).map { it.toIntOrNull() ?: return false }
    if (octets.any { it !in 0..255 }) return false
    val a = octets[3]
    val b = octets[2]
    return a == 10 ||
        (a == 172 && b in 16..31) ||
        (a == 192 && b == 168) ||
        a == 127 ||
        (a == 169 && b == 254) ||
        (a == 100 && b in 64..127) ||
        a == 0
}

private fun isPrivateIPv6Reverse(prefix: String): Boolean {
    val labels = prefix.split('.')
    if (labels.size < 32) return false
    val nibbles = labels.takeLast(32).reversed()
    if (nibbles.any { it.length != 1 || it[0] !in "0123456789abcdef" }) return false
    val bytes = IntArray(16)
    for (i in 0 until 16) {
        bytes[i] = (hex(nibbles[i * 2][0]) shl 4) or hex(nibbles[i * 2 + 1][0])
    }
    if (bytes.all { it == 0 }) return true
    if (bytes.take(15).all { it == 0 } && bytes[15] == 1) return true
    if ((bytes[0] and 0xfe) == 0xfc) return true
    return bytes[0] == 0xfe && (bytes[1] and 0xc0) == 0x80
}

private fun hex(c: Char): Int = when (c) {
    in '0'..'9' -> c - '0'
    in 'a'..'f' -> c - 'a' + 10
    else -> 0
}
