package com.digitrob.digitdns.ui.components

import androidx.compose.material3.MaterialTheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.remember
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.rememberTextMeasurer
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import com.digitrob.digitdns.R

/**
 * The one status-pill width used by every list. It is measured from the widest
 * Domains status label at the current font scale, so PROXY/PAUSED/BLOCKED/DIRECT
 * never resize the pill and the live log's action pills occupy the same column.
 */
@Composable
fun rememberStandardStatusPillWidth(): Dp {
    val style = MaterialTheme.typography.labelSmall.copy(fontWeight = FontWeight.Medium)
    val measurer = rememberTextMeasurer()
    val density = LocalDensity.current
    val labels = listOf(
        R.string.domains_status_proxy,
        R.string.domains_status_blocked,
        R.string.domains_status_paused,
        R.string.domains_status_direct,
    ).map { androidx.compose.ui.res.stringResource(it) }
    return remember(style, density, labels) {
        val widest = labels.maxOf { measurer.measure(it, style).size.width }
        with(density) { widest.toDp() } + 22.dp
    }
}
