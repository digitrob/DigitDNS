package com.digitrob.digitdns.ui.components

import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.InlineTextContent
import androidx.compose.foundation.text.appendInlineContent
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Lan
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.PlainTooltip
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TooltipBox
import androidx.compose.material3.TooltipDefaults
import androidx.compose.material3.rememberTooltipState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.compositeOver
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.AnnotatedString
import androidx.compose.ui.text.Placeholder
import androidx.compose.ui.text.PlaceholderVerticalAlign
import androidx.compose.ui.text.buildAnnotatedString
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import com.digitrob.digitdns.R
import com.digitrob.digitdns.core.notifications.DnsAnswer
import com.digitrob.digitdns.core.notifications.QueryEvent
import com.digitrob.digitdns.ui.theme.DigitDnsTheme
import com.digitrob.digitdns.ui.theme.PanelMono
import com.digitrob.digitdns.ui.theme.protocolColor
import com.digitrob.digitdns.ui.theme.protocolLabel
import java.net.InetAddress
import java.util.Locale
import kotlinx.coroutines.launch

/**
 * Everything the shared DNS-response dialog shows, independent of which screen
 * produced it. The live log has a [QueryEvent]; history has a REST DTO. Mapping
 * both onto this model keeps the two dialogs byte-for-byte the same rather than
 * two copies that drift when one gains a field.
 */
data class DnsDetails(
    val domain: String = "",
    val latencyMs: Double = 0.0,
    val rcode: Int = 0,
    val action: String = "",
    val protocol: String = "",
    val upstreamProtocol: String = "",
    val upstream: String = "",
    val cached: Boolean = false,
    val qtype: Int = 0,
    val ruleMatched: String = "",
    val matchedPattern: String = "",
    val relayAgentName: String = "",
    val relayCountry: String = "",
    val answers: List<DnsAnswer> = emptyList(),
    val resolvedIPs: List<String> = emptyList(),
)

fun QueryEvent.toDnsDetails(): DnsDetails = DnsDetails(
    domain = domain,
    latencyMs = latencyMs,
    rcode = rcode,
    action = action,
    protocol = protocol,
    upstreamProtocol = upstreamProtocol,
    upstream = upstream,
    cached = cached,
    qtype = qtype,
    ruleMatched = ruleMatched,
    matchedPattern = matchedPattern,
    relayAgentName = relayAgentName,
    relayCountry = relayCountry,
    answers = answers,
    resolvedIPs = resolvedIPs,
)

/**
 * The read-only DNS response detail shared by the live log and query history.
 *
 * It is a compact custom dialog rather than [PanelDialog]: there is nothing to
 * confirm, so a button row would only add a way to dismiss something that already
 * closes on a tap outside or Back. The answer section is ONE Response field, one
 * record per line, so a CNAME chain reads top to bottom.
 */
@Composable
@Suppress("LongMethod", "CyclomaticComplexMethod")
fun DnsDetailsDialog(details: DnsDetails, onDismiss: () -> Unit) {
    val qtype = qtypeLabel(details.qtype)
    val rcode = rcodeLabel(details.rcode)
    val resolved = details.resolvedIPs.filter { it.isNotBlank() }
    val blockedSource = if (details.action.equals("BLOCK", ignoreCase = true)) {
        listOf(details.ruleMatched, details.matchedPattern)
            .map { it.trim() }
            .filter { it.isNotEmpty() }
            .joinToString(" · ")
    } else {
        ""
    }
    val relay = listOf(details.relayAgentName, details.relayCountry)
        .map { it.trim() }
        .filter { it.isNotEmpty() }
        .joinToString(" · ")

    val colors = DigitDnsTheme.colors
    Dialog(
        onDismissRequest = onDismiss,
        properties = DialogProperties(usePlatformDefaultWidth = true),
    ) {
        Surface(
            modifier = Modifier
                .fillMaxWidth()
                .heightIn(max = 560.dp),
            shape = RoundedCornerShape(12.dp),
            color = colors.bgCard.compositeOver(colors.bgMain),
            contentColor = colors.textMain,
        ) {
            Column(
                modifier = Modifier
                    .padding(start = 12.dp, end = 6.dp, top = 10.dp, bottom = 10.dp)
                    .verticalScroll(rememberScrollState()),
                verticalArrangement = Arrangement.spacedBy(5.dp),
            ) {
                Text(
                    text = stringResource(R.string.live_log_info_title),
                    style = MaterialTheme.typography.titleSmall,
                    fontWeight = FontWeight.Bold,
                    color = colors.textMain,
                )
                Text(
                    text = details.domain.ifBlank { "—" },
                    style = MaterialTheme.typography.bodySmall,
                    color = colors.info,
                    fontFamily = PanelMono,
                )
                HorizontalDivider(modifier = Modifier.padding(vertical = 2.dp))
                // The time is the answer latency, not the response body: label it
                // Latency. A cache hit or block is often below 1 ms, so the value
                // keeps decimals rather than rounding to "0 ms".
                DnsDetailRow(stringResource(R.string.live_log_info_latency), formatLatencyMs(details.latencyMs), colors.textMain)
                DnsDetailRow(stringResource(R.string.live_log_info_response_code), rcode.ifBlank { "NOERROR" }, colors.textMain)
                val answers = details.answers.filter { it.value.isNotBlank() }
                if (answers.isNotEmpty()) {
                    DnsResponseRows(stringResource(R.string.live_log_info_response), answers, colors.info)
                } else {
                    val responseBlock = when {
                        details.action.equals("BLOCK", ignoreCase = true) ->
                            stringResource(R.string.live_log_info_blocked_answer)
                        resolved.isNotEmpty() -> resolved.joinToString("\n") { ip -> "A: $ip" }
                        else -> stringResource(R.string.live_log_info_no_answers)
                    }
                    val responseColor = if (details.action.equals("BLOCK", ignoreCase = true)) {
                        colors.danger
                    } else {
                        colors.textMuted
                    }
                    DnsDetailRow(stringResource(R.string.live_log_info_response), responseBlock, responseColor)
                }
                DnsDetailRow(stringResource(R.string.live_log_info_status), details.action, colors.textMain)
                val clientProto = protocolLabel(details.protocol)
                if (clientProto.isNotBlank()) {
                    DnsDetailRow(stringResource(R.string.live_log_info_client), clientProto, protocolColor(details.protocol))
                }
                val resolutionProto = protocolLabel(details.upstreamProtocol)
                if (resolutionProto.isNotBlank()) {
                    DnsDetailRow(
                        stringResource(R.string.live_log_info_resolved_via),
                        resolutionProto,
                        protocolColor(details.upstreamProtocol),
                    )
                }
                if (details.upstream.isNotBlank()) {
                    DnsDetailRow(stringResource(R.string.live_log_info_upstream), details.upstream, colors.textMain)
                }
                if (details.cached) {
                    DnsDetailRow(
                        stringResource(R.string.live_log_info_cache),
                        stringResource(R.string.live_log_info_cache_hit),
                        colors.textMain,
                    )
                }
                if (qtype.isNotBlank()) {
                    DnsDetailRow(stringResource(R.string.live_log_info_qtype), qtype, colors.textMain)
                }
                if (blockedSource.isNotBlank()) {
                    DnsDetailRow(stringResource(R.string.live_log_info_blocked_by), blockedSource, colors.textMain)
                }
                val category = blocklistCategory(details.ruleMatched)
                if (category.isNotBlank()) {
                    DnsDetailRow(stringResource(R.string.live_log_info_category), category, colors.textMain)
                }
                if (relay.isNotBlank()) {
                    DnsDetailRow(stringResource(R.string.live_log_info_relay), relay, colors.textMain)
                }
            }
        }
    }
}

@Composable
private fun DnsDetailRow(label: String, value: String, valueColor: Color) {
    Row(
        modifier = Modifier.fillMaxWidth(),
        horizontalArrangement = Arrangement.spacedBy(10.dp),
        verticalAlignment = Alignment.Top,
    ) {
        Text(
            text = label,
            modifier = Modifier.width(84.dp),
            style = MaterialTheme.typography.bodySmall,
            color = DigitDnsTheme.colors.textMuted,
        )
        Text(
            text = value,
            style = MaterialTheme.typography.bodySmall,
            color = valueColor,
            fontFamily = PanelMono,
        )
    }
}

/**
 * The Response field when the server carried an answer section. One record per
 * line, and an address line gets the address's country flag — or a LAN glyph
 * for a private address. The marker describes the IP on that line, not the
 * domain: a CDN edge can sit in a different country from the site it serves.
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun DnsResponseRows(label: String, answers: List<DnsAnswer>, valueColor: Color) {
    val inline = mutableMapOf<String, InlineTextContent>()
    val body = buildAnnotatedString {
        answers.forEachIndexed { index, answer ->
            if (index > 0) append('\n')
            append("${answer.type.ifBlank { "?" }}: ${answer.value}")
            appendAnswerMarker(inline, index, answer)
            append(" (ttl=${answer.ttl})")
        }
    }
    Row(
        modifier = Modifier.fillMaxWidth(),
        horizontalArrangement = Arrangement.spacedBy(10.dp),
        verticalAlignment = Alignment.Top,
    ) {
        Text(
            text = label,
            modifier = Modifier.width(84.dp),
            style = MaterialTheme.typography.bodySmall,
            color = DigitDnsTheme.colors.textMuted,
        )
        Text(
            text = body,
            inlineContent = inline,
            modifier = Modifier.weight(1f),
            style = MaterialTheme.typography.bodySmall,
            color = valueColor,
            fontFamily = PanelMono,
            lineHeight = 14.sp,
        )
    }
}

/**
 * Appends the marker for one answer line: the country flag of an A/AAAA address,
 * or a LAN glyph when the address is private. A non-breaking space keeps it
 * attached to the address, so a wrapped line never starts with an icon.
 */
@OptIn(ExperimentalMaterial3Api::class)
private fun AnnotatedString.Builder.appendAnswerMarker(
    inline: MutableMap<String, InlineTextContent>,
    index: Int,
    answer: DnsAnswer,
) {
    val isAddress = answer.type == "A" || answer.type == "AAAA"
    val ip = answer.value.trim()
    if (isAddress && ip.isNotEmpty()) {
        val key = "answer-$index"
        if (isPrivateAnswerAddress(ip)) {
            append('\u00A0')
            appendInlineContent(key, LAN_ADDRESS_LABEL)
            inline[key] = lanMarkerContent()
        } else {
            val code = answer.country.trim().uppercase(Locale.ROOT)
            if (code.length == COUNTRY_CODE_LENGTH) {
                val name = Locale("", code).getDisplayCountry(Locale.getDefault())
                append('\u00A0')
                appendInlineContent(key, name)
                inline[key] = countryMarkerContent(code, name)
            }
        }
    }
}

private fun lanMarkerContent(): InlineTextContent = InlineTextContent(
    Placeholder(
        width = 12.sp,
        height = 12.sp,
        placeholderVerticalAlign = PlaceholderVerticalAlign.Center,
    ),
) {
    Icon(
        imageVector = Icons.Filled.Lan,
        contentDescription = LAN_ADDRESS_LABEL,
        tint = DigitDnsTheme.colors.textMuted,
        modifier = Modifier.fillMaxSize(),
    )
}

@OptIn(ExperimentalMaterial3Api::class)
private fun countryMarkerContent(code: String, name: String): InlineTextContent = InlineTextContent(
    Placeholder(
        width = 16.sp,
        height = 12.sp,
        placeholderVerticalAlign = PlaceholderVerticalAlign.Center,
    ),
) {
    val density = LocalDensity.current
    val scope = rememberCoroutineScope()
    val tooltip = rememberTooltipState()
    TooltipBox(
        positionProvider = TooltipDefaults.rememberPlainTooltipPositionProvider(),
        tooltip = { PlainTooltip { Text(name) } },
        state = tooltip,
    ) {
        CountryFlag(
            country = code,
            width = with(density) { 16.sp.toDp() },
            height = with(density) { 12.sp.toDp() },
            modifier = Modifier.clickable {
                scope.launch { tooltip.show() }
            },
        )
    }
}

/**
 * Whether an answer address is on a LAN, loopback, link-local or CGNAT range.
 * A private address has no GeoIP country, so it gets the LAN glyph instead of
 * an empty space where a flag would be.
 */
internal fun isPrivateAnswerAddress(ip: String): Boolean {
    val value = ip.trim()
    if (value.isEmpty()) return false
    return if (value.contains(':')) isPrivateIPv6Literal(value) else isPrivateIPv4Literal(value)
}

private fun isPrivateIPv4Literal(value: String): Boolean {
    val octets = value.split('.').map { it.toIntOrNull() ?: -1 }
    val valid = octets.size == IPV4_OCTET_COUNT && octets.all { it in IPV4_OCTET_RANGE }
    return valid && isPrivateIPv4(octets[0], octets[1])
}

private fun isPrivateIPv4(a: Int, b: Int): Boolean =
    a == RFC1918_TEN ||
        (a == RFC1918_172 && b in RFC1918_172_RANGE) ||
        (a == RFC1918_192 && b == RFC1918_168) ||
        a == LOOPBACK_127 ||
        (a == LINK_LOCAL_169 && b == LINK_LOCAL_254) ||
        (a == CGNAT_100 && b in CGNAT_RANGE) ||
        a == UNSPECIFIED_ZERO

private fun isPrivateIPv6Literal(value: String): Boolean {
    val address = try {
        InetAddress.getByName(value)
    } catch (_: Exception) {
        return false
    }
    val special = listOf(
        address.isAnyLocalAddress,
        address.isLoopbackAddress,
        address.isLinkLocalAddress,
        address.isSiteLocalAddress,
    ).any { it }
    val bytes = address.address
    val uniqueLocal = bytes.size == IPV6_BYTE_COUNT && (bytes[0].toInt() and ULA_MASK) == ULA_PREFIX
    return special || uniqueLocal
}

private const val LAN_ADDRESS_LABEL = "LAN address"
private const val COUNTRY_CODE_LENGTH = 2
private const val IPV4_OCTET_COUNT = 4
private const val IPV4_OCTET_MAX = 255
private val IPV4_OCTET_RANGE = 0..IPV4_OCTET_MAX
private const val RFC1918_TEN = 10
private const val RFC1918_172 = 172
private const val RFC1918_172_MIN = 16
private const val RFC1918_172_MAX = 31
private val RFC1918_172_RANGE = RFC1918_172_MIN..RFC1918_172_MAX
private const val RFC1918_192 = 192
private const val RFC1918_168 = 168
private const val LOOPBACK_127 = 127
private const val LINK_LOCAL_169 = 169
private const val LINK_LOCAL_254 = 254
private const val CGNAT_100 = 100
private const val CGNAT_MIN = 64
private const val CGNAT_MAX = 127
private val CGNAT_RANGE = CGNAT_MIN..CGNAT_MAX
private const val UNSPECIFIED_ZERO = 0
private const val IPV6_BYTE_COUNT = 16
private const val ULA_MASK = 0xFE
private const val ULA_PREFIX = 0xFC

private const val MS_IN_SECOND = 1000.0
private const val SUB_MILLISECOND = 1.0
private const val TEN_MILLISECONDS = 10.0

/**
 * Latency with sub-millisecond resolution. A cache hit, a block or a proxied name
 * is usually answered in well under a millisecond, and rounding those to "0 ms"
 * reads as a missing measurement. Below 1 ms this keeps three decimals.
 */
fun formatLatencyMs(ms: Double): String = when {
    ms <= 0.0 -> "0 ms"
    ms < SUB_MILLISECOND -> String.format(Locale.US, "%.3f ms", ms)
    ms < TEN_MILLISECONDS -> String.format(Locale.US, "%.2f ms", ms)
    ms < MS_IN_SECOND -> String.format(Locale.US, "%.1f ms", ms)
    else -> String.format(Locale.US, "%.1f s", ms / MS_IN_SECOND)
}

private val QTYPE_LABELS = mapOf(
    1 to "A", 2 to "NS", 5 to "CNAME", 6 to "SOA", 12 to "PTR", 15 to "MX", 16 to "TXT",
    28 to "AAAA", 33 to "SRV", 43 to "DS", 46 to "RRSIG", 48 to "DNSKEY", 64 to "SVCB",
    65 to "HTTPS", 255 to "ANY",
)

private val RCODE_LABELS = mapOf(
    0 to "NOERROR", 1 to "FORMERR", 2 to "SERVFAIL", 3 to "NXDOMAIN", 4 to "NOTIMP", 5 to "REFUSED",
)

/** A friendly category for a block, derived from the list name in rule_matched. */
fun blocklistCategory(rule: String): String {
    val r = rule.lowercase(Locale.US)
    if (r.isBlank()) return ""
    return when {
        Regex("malware|phish|threat|crypto|ransom|spam|botnet").containsMatchIn(r) -> "Malware"
        Regex("track|analytics|telemetry").containsMatchIn(r) -> "Tracker"
        Regex("\\bad|ads|advert|easylist|adblock|sponsor").containsMatchIn(r) -> "Ads"
        else -> ""
    }
}

fun qtypeLabel(value: Int): String = QTYPE_LABELS[value] ?: if (value > 0) "TYPE$value" else ""

fun rcodeLabel(value: Int): String = RCODE_LABELS[value] ?: if (value > 0) "RCODE$value" else ""
