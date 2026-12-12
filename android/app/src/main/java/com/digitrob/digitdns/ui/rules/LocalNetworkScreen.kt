package com.digitrob.digitdns.ui.rules

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.Close
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.hilt.navigation.compose.hiltViewModel
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import com.digitrob.digitdns.ui.components.PanelCard
import com.digitrob.digitdns.ui.components.PanelRefreshBox
import com.digitrob.digitdns.ui.components.PanelToggle
import com.digitrob.digitdns.ui.components.SettingsLoadingSkeleton
import com.digitrob.digitdns.ui.theme.DigitDnsTheme
import com.digitrob.digitdns.ui.theme.PanelMono

/**
 * The Android counterpart of the web Settings → Local network card. Names under
 * a configured suffix are answered by the router that owns the DHCP leases, so
 * `nas.home.arpa` and private reverse lookups work without static records.
 */
@Composable
fun LocalNetworkScreen(viewModel: LocalNetworkViewModel = hiltViewModel()) {
    val state by viewModel.state.collectAsStateWithLifecycle()

    PanelRefreshBox(
        isRefreshing = state.isLoading,
        onRefresh = viewModel::load,
        modifier = Modifier.fillMaxSize(),
    ) {
        if (!state.loaded && state.isLoading) {
            SettingsLoadingSkeleton(cards = 2)
        } else {
            Column(
                modifier = Modifier
                    .fillMaxSize()
                    .verticalScroll(rememberScrollState())
                    .padding(12.dp),
                verticalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                LocalZonesCard(state, viewModel)
                SaveLocalZonesCard(state, viewModel)
            }
        }
    }
}

@Composable
private fun LocalZonesCard(state: LocalNetworkUiState, viewModel: LocalNetworkViewModel) {
    PanelCard(modifier = Modifier.fillMaxWidth()) {
        Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Text(
                text = "Local domains",
                style = MaterialTheme.typography.titleSmall,
                color = MaterialTheme.colorScheme.onSurface,
            )
            Text(
                text = "Forward names under these suffixes to your router, so DHCP names and " +
                    "reverse lookups work. They never fall back to a public resolver.",
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            if (state.zones.isEmpty()) {
                Text(
                    text = "No local domains yet. Add home.arpa or lan.",
                    style = MaterialTheme.typography.bodySmall,
                    color = DigitDnsTheme.colors.textMuted,
                )
            }
            state.zones.forEachIndexed { index, zone ->
                LocalZoneRowCard(
                    zone = zone,
                    enabled = !state.isSaving,
                    onSuffix = { viewModel.onSuffixChange(index, it) },
                    onUpstream = { viewModel.onUpstreamChange(index, it) },
                    onEnabled = { viewModel.onEnabledChange(index, it) },
                    onRemove = { viewModel.removeZone(index) },
                )
            }
            Button(onClick = viewModel::addZone, enabled = !state.isSaving) {
                Icon(Icons.Filled.Add, contentDescription = null)
                Text("Add local domain", modifier = Modifier.padding(start = 6.dp))
            }
        }
    }
}

@Composable
private fun LocalZoneRowCard(
    zone: LocalZoneRow,
    enabled: Boolean,
    onSuffix: (String) -> Unit,
    onUpstream: (String) -> Unit,
    onEnabled: (Boolean) -> Unit,
    onRemove: () -> Unit,
) {
    Column(
        modifier = Modifier
            .fillMaxWidth()
            .padding(vertical = 2.dp),
        verticalArrangement = Arrangement.spacedBy(4.dp),
    ) {
        Row(
            modifier = Modifier.fillMaxWidth(),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Text(
                text = "Local domain",
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                modifier = Modifier.weight(1f),
            )
            PanelToggle(checked = zone.enabled, onCheckedChange = { onEnabled(it) }, enabled = enabled)
            IconButton(onClick = onRemove, enabled = enabled) {
                Icon(Icons.Filled.Close, contentDescription = "Remove local domain")
            }
        }
        OutlinedTextField(
            value = zone.suffix,
            onValueChange = onSuffix,
            label = { Text("Suffix") },
            placeholder = { Text("home.arpa") },
            singleLine = true,
            enabled = enabled,
            textStyle = MaterialTheme.typography.bodySmall.copy(fontFamily = PanelMono),
            modifier = Modifier.fillMaxWidth(),
        )
        OutlinedTextField(
            value = zone.upstream,
            onValueChange = onUpstream,
            label = { Text("Local resolver") },
            placeholder = { Text("192.168.1.1") },
            singleLine = true,
            enabled = enabled,
            textStyle = MaterialTheme.typography.bodySmall.copy(fontFamily = PanelMono),
            modifier = Modifier.fillMaxWidth(),
        )
    }
}

@Composable
private fun SaveLocalZonesCard(state: LocalNetworkUiState, viewModel: LocalNetworkViewModel) {
    PanelCard(modifier = Modifier.fillMaxWidth()) {
        Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                Button(onClick = viewModel::save, enabled = !state.isSaving) {
                    if (state.isSaving) {
                        CircularProgressIndicator(modifier = Modifier.size(16.dp).padding(end = 4.dp))
                    }
                    Text(if (state.isSaving) "Saving…" else "Save local domains")
                }
                if (state.saved) {
                    Text(
                        text = "Saved",
                        style = MaterialTheme.typography.bodySmall,
                        color = DigitDnsTheme.colors.success,
                    )
                }
            }
            state.error?.let { message ->
                Text(
                    text = message,
                    style = MaterialTheme.typography.bodySmall,
                    color = DigitDnsTheme.colors.danger,
                    maxLines = 3,
                    overflow = TextOverflow.Ellipsis,
                )
            }
        }
    }
}
