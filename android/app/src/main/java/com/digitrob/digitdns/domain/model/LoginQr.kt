@file:Suppress("ReturnCount")

package com.digitrob.digitdns.domain.model

import java.net.URI
import java.net.URLDecoder
import java.nio.charset.StandardCharsets
import java.util.Locale

/**
 * One decoded login QR.
 *
 * Two intents share the scanner:
 *  - [Pair] is an admin fast-login ticket minted by an already-signed-in panel.
 *  - [Subscription] is a user subscription link (optionally with the out-of-band
 *    registration secret for one-scan provisioning).
 *
 * A plain `https://…/sub/…` QR is accepted as a subscription, so the panel can
 * print a QR that any phone camera can also open in a browser.
 */
sealed interface LoginQr {
    data class Pair(
        val origin: String,
        val adminPath: String,
        val ticket: String,
    ) : LoginQr

    data class Subscription(
        val link: SubscriberLink,
        val secret: String,
    ) : LoginQr
}

object LoginQrParser {

    fun parse(raw: String): LoginQr? {
        val text = raw.trim()
        if (text.isEmpty()) return null
        val lower = text.lowercase(Locale.ROOT)
        return when {
            lower.startsWith("digitdns://pair") -> parsePair(text)
            lower.startsWith("digitdns://sub") -> parseSubscription(text)
            else -> SubscriberLink.parse(text)?.let { LoginQr.Subscription(it, "") }
        }
    }

    private fun parsePair(raw: String): LoginQr? {
        val query = queryParams(raw) ?: return null
        val origin = query["o"].orEmpty().trim().trimEnd('/')
        val adminPath = query["p"].orEmpty().trim().trim('/')
        val ticket = query["t"].orEmpty().trim()
        if (origin.isEmpty() || adminPath.isEmpty() || ticket.isEmpty()) return null
        val uri = runCatching { URI(origin) }.getOrNull() ?: return null
        val scheme = uri.scheme?.lowercase(Locale.ROOT) ?: return null
        if ((scheme != "https" && scheme != "http") || uri.host.isNullOrBlank()) return null
        return LoginQr.Pair(origin = origin, adminPath = adminPath, ticket = ticket)
    }

    private fun parseSubscription(raw: String): LoginQr? {
        val query = queryParams(raw) ?: return null
        val link = SubscriberLink.parse(query["link"].orEmpty()) ?: return null
        return LoginQr.Subscription(link = link, secret = query["secret"].orEmpty())
    }

    private fun queryParams(raw: String): Map<String, String>? {
        val uri = runCatching { URI(raw) }.getOrNull() ?: return null
        val query = uri.rawQuery ?: return null
        val out = mutableMapOf<String, String>()
        for (part in query.split('&')) {
            if (part.isEmpty()) continue
            val idx = part.indexOf('=')
            val key = if (idx >= 0) part.substring(0, idx) else part
            val value = if (idx >= 0) part.substring(idx + 1) else ""
            out[decode(key)] = decode(value)
        }
        return out
    }

    private fun decode(value: String): String =
        runCatching { URLDecoder.decode(value, StandardCharsets.UTF_8.name()) }.getOrDefault(value)
}
