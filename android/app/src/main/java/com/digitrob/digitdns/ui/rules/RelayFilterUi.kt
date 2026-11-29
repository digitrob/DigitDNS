package com.digitrob.digitdns.ui.rules

import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.ArrowDropDown
import androidx.compose.material.icons.filled.CheckCircle
import androidx.compose.material.icons.filled.Home
import androidx.compose.material.icons.filled.Public
import androidx.compose.material.icons.filled.PublicOff
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import com.digitrob.digitdns.R
import com.digitrob.digitdns.ui.components.CountryFlag
import com.digitrob.digitdns.ui.components.DigitDnsDropdownMenu
import com.digitrob.digitdns.ui.theme.DigitDnsTheme

/**
 * The relay filter, beside the service filter. It narrows the Domains list to the
 * rows that effectively exit through one relay: a per-domain override, a service
 * default, This Server, or the blocked/direct rows that have no relay at all.
 * Counts are taken over the current status, service and search scope, so each
 * entry shows exactly how many rows selecting it would reveal.
 */
@Composable
@Suppress("LongMethod", "CyclomaticComplexMethod")
internal fun RelayFilterDropdown(
    state: RulesUiState,
    onSelect: (String?) -> Unit,
    modifier: Modifier = Modifier.widthIn(min = 150.dp),
) {
    var expanded by remember { mutableStateOf(false) }
    val selected = state.relayFilter
    val counts = state.relayCounts
    val selectedRelay = selected
        ?.takeIf { it != RELAY_LOCAL && it != RELAY_NONE }
        ?.let { state.lists.relayById(it) }
    val label = when (selected) {
        null -> stringResource(R.string.domains_relay_all)
        RELAY_LOCAL -> stringResource(R.string.relay_this_server)
        RELAY_NONE -> stringResource(R.string.domains_relay_none)
        else -> selectedRelay?.name?.ifBlank { selected } ?: selected
    }
    val country = when (selected) {
        RELAY_LOCAL -> state.serverCountry
        null, RELAY_NONE -> ""
        else -> selectedRelay?.country.orEmpty()
    }
    Box {
        OutlinedButton(onClick = { expanded = true }, modifier = modifier) {
            if (country.isNotBlank()) {
                CountryFlag(country = country, width = 22.dp, height = 16.dp)
            } else {
                Icon(
                    imageVector = if (selected == RELAY_NONE) Icons.Filled.PublicOff else Icons.Filled.Public,
                    contentDescription = null,
                    modifier = Modifier.size(18.dp),
                )
            }
            Spacer(Modifier.width(8.dp))
            Text(
                label,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
                modifier = Modifier.weight(1f, fill = false),
            )
            Icon(Icons.Filled.ArrowDropDown, contentDescription = stringResource(R.string.domains_relay_filter))
        }
        DigitDnsDropdownMenu(expanded = expanded, onDismissRequest = { expanded = false }) {
            relayFilterItem(
                selected = selected == null,
                label = stringResource(R.string.domains_relay_all),
                count = counts.values.sum(),
                icon = { Icon(Icons.Filled.Public, contentDescription = null, modifier = Modifier.size(20.dp)) },
                onClick = { expanded = false; onSelect(null) },
            )
            relayFilterItem(
                selected = selected == RELAY_LOCAL,
                label = stringResource(R.string.relay_this_server),
                count = counts[RELAY_LOCAL] ?: 0,
                icon = { relayFilterIcon(state.serverCountry, Icons.Filled.Home) },
                onClick = { expanded = false; onSelect(RELAY_LOCAL) },
            )

            val agents = state.relayAgents()
            if (agents.isNotEmpty()) {
                HorizontalDivider(Modifier.padding(vertical = 4.dp))
                agents.forEach { agent ->
                    relayFilterItem(
                        selected = selected == agent.id,
                        label = agent.name.ifBlank { agent.id },
                        count = counts[agent.id] ?: 0,
                        icon = { relayFilterIcon(agent.country, Icons.Filled.Public) },
                        onClick = { expanded = false; onSelect(agent.id) },
                    )
                }
            }

            val egresses = state.relayEgresses()
            if (egresses.isNotEmpty()) {
                HorizontalDivider(Modifier.padding(vertical = 4.dp))
                egresses.forEach { (id, egress) ->
                    relayFilterItem(
                        selected = selected == id,
                        label = "${egress.name.ifBlank { id }} · ${relayKindLabel(egress.kind)}",
                        count = counts[id] ?: 0,
                        icon = { relayFilterIcon(egress.country, Icons.Filled.Public) },
                        onClick = { expanded = false; onSelect(id) },
                    )
                }
            }

            if ((counts[RELAY_NONE] ?: 0) > 0) {
                HorizontalDivider(Modifier.padding(vertical = 4.dp))
                relayFilterItem(
                    selected = selected == RELAY_NONE,
                    label = stringResource(R.string.domains_relay_none),
                    count = counts[RELAY_NONE] ?: 0,
                    icon = { Icon(Icons.Filled.PublicOff, contentDescription = null, modifier = Modifier.size(20.dp)) },
                    onClick = { expanded = false; onSelect(RELAY_NONE) },
                )
            }
        }
    }
}

@Composable
private fun relayFilterItem(
    selected: Boolean,
    label: String,
    count: Int,
    icon: @Composable () -> Unit,
    onClick: () -> Unit,
) {
    DropdownMenuItem(
        text = {
            Text(
                "$label ($count)",
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
            )
        },
        leadingIcon = icon,
        trailingIcon = {
            if (selected) {
                Icon(
                    Icons.Filled.CheckCircle,
                    contentDescription = null,
                    tint = DigitDnsTheme.colors.success,
                    modifier = Modifier.size(20.dp),
                )
            }
        },
        onClick = onClick,
    )
}

@Composable
private fun relayFilterIcon(country: String, fallback: ImageVector) {
    if (country.isNotBlank()) {
        CountryFlag(country = country, width = 24.dp, height = 18.dp)
    } else {
        Icon(fallback, contentDescription = null, modifier = Modifier.size(20.dp))
    }
}

private fun relayKindLabel(kind: String): String = when (kind.lowercase()) {
    "wireguard" -> "WireGuard"
    else -> "SOCKS5"
}
