package com.digitrob.digitdns.ui.stream

import androidx.compose.foundation.clickable
import androidx.compose.foundation.gestures.detectTapGestures
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.selection.toggleable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.WindowInsets
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.lazy.items
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.ArrowDownward
import androidx.compose.material.icons.filled.ArrowUpward
import androidx.compose.material.icons.filled.Clear
import androidx.compose.material.icons.filled.Pause
import androidx.compose.material.icons.filled.Refresh
import androidx.compose.material.icons.filled.Person
import androidx.compose.material.icons.filled.PersonAdd
import androidx.compose.material.icons.filled.PlayArrow
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.Button
import androidx.compose.material3.Icon
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.rememberModalBottomSheetState
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Scaffold
import androidx.compose.material3.SnackbarHostState
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.PlainTooltip
import androidx.compose.material3.TooltipDefaults
import androidx.compose.material3.TooltipBox
import androidx.compose.material3.rememberTooltipState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.layout.onGloballyPositioned
import androidx.compose.ui.layout.positionInRoot
import androidx.compose.ui.hapticfeedback.HapticFeedbackType
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.platform.LocalClipboardManager
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.text.rememberTextMeasurer
import androidx.compose.ui.platform.LocalHapticFeedback
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.onLongClick
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.AnnotatedString
import androidx.compose.ui.text.SpanStyle
import androidx.compose.ui.text.buildAnnotatedString
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.withStyle
import androidx.compose.ui.text.style.TextDecoration
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.scale
import com.digitrob.digitdns.ui.components.CountryFlag
import com.digitrob.digitdns.ui.components.DnsDetailsDialog as SharedDnsDetailsDialog
import com.digitrob.digitdns.ui.components.formatLatencyMs
import com.digitrob.digitdns.ui.components.toDnsDetails
import com.digitrob.digitdns.ui.components.PanelDialog
import java.util.Locale
import kotlinx.coroutines.launch
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.IntSize
import androidx.compose.ui.unit.sp
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.hilt.navigation.compose.hiltViewModel
import androidx.lifecycle.compose.LifecycleResumeEffect
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import com.digitrob.digitdns.R
import com.digitrob.digitdns.core.notifications.QueryEvent
import com.digitrob.digitdns.data.stream.StreamStatus
import com.digitrob.digitdns.ui.components.PanelCard
import com.digitrob.digitdns.ui.components.PanelRefreshBox
import com.digitrob.digitdns.ui.components.PanelRowDefaults
import com.digitrob.digitdns.ui.components.PanelHeaderMeta
import com.digitrob.digitdns.ui.components.PanelScreenHeader
import com.digitrob.digitdns.ui.components.PanelSnackbarHost
import com.digitrob.digitdns.ui.components.RouteAction
import com.digitrob.digitdns.ui.components.RouteActionMenu
import com.digitrob.digitdns.ui.components.StatusBadge
import com.digitrob.digitdns.ui.components.rememberStandardStatusPillWidth
import com.digitrob.digitdns.ui.clients.ClientDetailViewModel
import com.digitrob.digitdns.ui.clients.NewClientDialog
import com.digitrob.digitdns.domain.model.Client
import com.digitrob.digitdns.ui.components.showPanelToast
import com.digitrob.digitdns.ui.theme.DigitDnsTheme
import com.digitrob.digitdns.ui.theme.PanelMono
import com.digitrob.digitdns.ui.theme.actionBadgeColor
import com.digitrob.digitdns.ui.theme.protocolColor
import com.digitrob.digitdns.ui.theme.protocolLabel

/**
 * The Live Query Log tab, matching the panel's top-level `Live Query Log`.
 *
 * Each row mirrors the panel's columns — TIME · CLIENT/ACCOUNT · PROTO · QUERY DOMAIN
 * · RULE MATCHED · ACTION · LATENCY — collapsed onto a phone's width as two lines: the
 * domain over who asked and how, then the action badge, rule and latency. The full
 * seven-column table would need horizontal scrolling, which on a live, shifting feed is
 * worse than a compact row.
 *
 * The feed is the shared [com.digitrob.digitdns.data.stream.LiveQueryStream], the same
 * socket that feeds the notifications, so opening this tab never opens a second
 * connection. Pause freezes the visible snapshot without stopping the stream, and a
 * per-row menu applies the panel's quick actions (Proxy/Block/Direct/Remove).
 */
@Composable
@Suppress("LongMethod")
fun LiveQueryLogScreen(viewModel: LiveQueryLogViewModel = hiltViewModel()) {
    val state by viewModel.state.collectAsStateWithLifecycle()
    val snackbar = remember { SnackbarHostState() }
    val listState = rememberLazyListState()
    val clientActions: LiveClientActionsViewModel = hiltViewModel()
    val clientActionsState by clientActions.state.collectAsStateWithLifecycle()
    var clientTarget by remember { mutableStateOf<LiveClientTarget?>(null) }
    var assignTarget by remember { mutableStateOf<LiveClientTarget?>(null) }
    var createClientIp by remember { mutableStateOf<String?>(null) }
    val clipboard = LocalClipboardManager.current
    val haptics = LocalHapticFeedback.current
    val scope = rememberCoroutineScope()
    val domainCopied = stringResource(R.string.live_log_domain_copied)
    // Long-pressing a domain is the phone's equivalent of selecting the text:
    // copy it and confirm with the same toast the row menu uses.
    val copyDomain: (String) -> Unit = { domain ->
        clipboard.setText(AnnotatedString(domain))
        haptics.performHapticFeedback(HapticFeedbackType.LongPress)
        scope.launch { snackbar.showPanelToast(domainCopied) }
    }

    LifecycleResumeEffect(Unit) {
        viewModel.onResume()
        onPauseOrDispose { viewModel.onPause() }
    }

    LaunchedEffect(state.refreshTick) {
        if (state.refreshTick > 0) {
            listState.scrollToItem(0)
        }
    }

    // The stream buffer changes up to four times a second. Filtering and sorting it
    // once per relevant state change keeps the lazy list from rebuilding the same
    // sequence on every read during composition.
    val visible = remember(state.source, state.actionFilter, state.search, state.sort) {
        state.visible
    }
    val actionPillWidth = rememberStandardStatusPillWidth()

    // Live feed: keep the list pinned to the top as new entries arrive, but only
    // when the user is already at the top so reading older rows is not hijacked.
    // scrollToItem rather than animateScrollToItem: a new query every few hundred
    // milliseconds must not start (and supersede) a scroll animation each time.
    val atTop = listState.firstVisibleItemIndex == 0 &&
        listState.firstVisibleItemScrollOffset == 0
    LaunchedEffect(state.buffer.size, atTop) {
        if (!state.paused && state.buffer.isNotEmpty() && atTop) {
            listState.scrollToItem(0)
        }
    }

    LaunchedEffect(state.message) {
        val message = state.message ?: return@LaunchedEffect
        snackbar.showPanelToast(message)
        viewModel.consumeMessage()
    }

    LaunchedEffect(clientActionsState.message) {
        val message = clientActionsState.message ?: return@LaunchedEffect
        snackbar.showPanelToast(message)
        clientActions.dismissMessage()
    }

    Scaffold(snackbarHost = { PanelSnackbarHost(snackbar) }, contentWindowInsets = WindowInsets(0)) { padding ->
        Column(modifier = Modifier.fillMaxSize().padding(padding)) {
            PanelScreenHeader(
                actions = { QueryCountHeader(state.source.size) },
            )
            LogToolbar(state, viewModel)
            PanelRefreshBox(
                isRefreshing = state.isRefreshing,
                onRefresh = viewModel::refresh,

                modifier = Modifier.fillMaxSize(),
            ) {
                if (visible.isEmpty()) {
                    EmptyState(state)
                } else {
                    LazyColumn(modifier = Modifier.fillMaxSize(), state = listState) {
                        items(visible, key = { it.id }, contentType = { 0 }) { event ->
                            QueryRow(
                                event = event,
                                change = state.changeFor(event),
                                onAction = { action, targets ->
                                    viewModel.applyQuickAction(event.domain, action, targets)
                                },
                                onCopyDomain = copyDomain,
                                onOpenClient = { clientTarget = it },
                                patterns = state.patterns,
                                actionPillWidth = actionPillWidth,
                            )
                        }
                    }
                }
            }
        }
    }

    clientTarget?.let { target ->
        ClientActionSheet(
            target = target,
            onDismiss = { clientTarget = null },
            onCreate = {
                createClientIp = target.ip
                clientTarget = null
            },
            onAssign = {
                assignTarget = target
                clientTarget = null
            },
            onCopy = { ip ->
                clipboard.setText(AnnotatedString(ip))
                scope.launch { snackbar.showPanelToast("$ip copied.") }
            },
        )
    }

    assignTarget?.let { target ->
        AssignClientSheet(
            target = target,
            clients = clientActionsState.clients,
            loading = clientActionsState.loading,
            assigning = clientActionsState.assigning,
            error = clientActionsState.error,
            onDismiss = {
                assignTarget = null
                clientActions.dismissMessage()
            },
            onAssign = { client, move ->
                clientActions.assign(client.id, client.name, target.ip, move) {
                    viewModel.relabelClient(target.ip, client.name)
                    assignTarget = null
                }
            },
        )
    }

    createClientIp?.let { ip ->
        NewClientDialog(
            origin = clientActionsState.origin,
            initialIp = ip,
            onDismiss = { createClientIp = null },
            onCreated = {
                createClientIp = null
                clientActions.load()
            },
            viewModel = hiltViewModel(key = ClientDetailViewModel.CREATE_VIEWMODEL_KEY),
        )
    }
}

@Composable
private fun StreamStatusChip(status: StreamStatus) {
    val colors = DigitDnsTheme.colors
    val (label, tone) = when (status) {
        StreamStatus.LIVE -> "Live" to colors.success
        StreamStatus.CONNECTING -> "Connecting" to colors.warning
        StreamStatus.RETRYING -> "Retrying" to colors.warning
        StreamStatus.AUTH_FAILED -> "Sign-in needed" to colors.danger
        StreamStatus.STOPPED -> "Stopped" to MaterialTheme.colorScheme.onSurfaceVariant
        StreamStatus.IDLE -> "Idle" to MaterialTheme.colorScheme.onSurfaceVariant
    }
    StatusBadge(label, tone, uppercase = true)
}

@Composable
private fun QueryCountHeader(count: Int) {
    // Match the 24 dp height of the Updated/Online cluster so the two baselines
    // line up, and pin the width so a growing count cannot move the text.
    Box(
        modifier = Modifier.width(80.dp).height(24.dp),
        contentAlignment = Alignment.CenterStart,
    ) {
        PanelHeaderMeta(
            text = pluralStringResource(R.plurals.stream_query_count, count, count),
            modifier = Modifier.fillMaxWidth(),
        )
    }
}

@Suppress("LongMethod")
@Composable
private fun LogToolbar(state: LiveQueryLogUiState, viewModel: LiveQueryLogViewModel) {
    Column(modifier = Modifier.fillMaxWidth().padding(horizontal = 8.dp, vertical = 4.dp)) {
        Row(
            modifier = Modifier.fillMaxWidth(),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(0.dp),
        ) {
            TextButton(
                onClick = viewModel::reload,
                modifier = Modifier.weight(1f),
                contentPadding = PaddingValues(horizontal = 4.dp, vertical = 4.dp),
            ) {
                Icon(Icons.Filled.Refresh, contentDescription = null, modifier = Modifier.size(18.dp))
                Spacer(Modifier.width(4.dp))
                Text("Reload", style = MaterialTheme.typography.labelMedium, maxLines = 1)
            }
            TextButton(
                onClick = viewModel::toggleSort,
                modifier = Modifier.weight(1f),
                contentPadding = PaddingValues(horizontal = 4.dp, vertical = 4.dp),
            ) {
                Icon(
                    if (state.sort == LogSort.Newest) Icons.Filled.ArrowDownward else Icons.Filled.ArrowUpward,
                    contentDescription = null,
                    modifier = Modifier.size(18.dp),
                )
                Spacer(Modifier.width(4.dp))
                Text(
                    if (state.sort == LogSort.Newest) "Newest" else "Oldest",
                    style = MaterialTheme.typography.labelMedium,
                    maxLines = 1,
                )
            }
            TextButton(
                onClick = { viewModel.setPaused(!state.paused) },
                modifier = Modifier.weight(1f),
                contentPadding = PaddingValues(horizontal = 4.dp, vertical = 4.dp),
            ) {
                Icon(
                    if (state.paused) Icons.Filled.PlayArrow else Icons.Filled.Pause,
                    contentDescription = null,
                    modifier = Modifier.size(18.dp),
                )
                Spacer(Modifier.width(4.dp))
                Text(
                    if (state.paused) "Resume" else "Pause",
                    style = MaterialTheme.typography.labelMedium,
                    maxLines = 1,
                )
            }
            TextButton(
                onClick = viewModel::clear,
                modifier = Modifier.weight(1f),
                contentPadding = PaddingValues(horizontal = 4.dp, vertical = 4.dp),
            ) {
                Icon(Icons.Filled.Clear, contentDescription = null, modifier = Modifier.size(18.dp))
                Spacer(Modifier.width(4.dp))
                Text("Clear", style = MaterialTheme.typography.labelMedium, maxLines = 1)
            }
        }

        Column(
            modifier = Modifier.fillMaxWidth().padding(top = 8.dp),
            verticalArrangement = Arrangement.spacedBy(8.dp),
        ) {
            OutlinedTextField(
                value = state.search,
                onValueChange = viewModel::onSearchChange,
                label = { Text("Search domain") },
                singleLine = true,
                modifier = Modifier.fillMaxWidth(),
            )
            ActionFilterChips(
                selected = state.actionFilter,
                status = state.status,
                hideLanReverse = state.hideLanReverse,
                onHideLanReverseChange = viewModel::setHideLanReverse,
                onSelect = viewModel::onActionFilterChange,
            )
        }
    }
}

/**
 * Action filters as status pills rather than a popup. The old dropdown anchored
 * to the right edge and Compose flipped it to the opposite side when it ran out
 * of room; a chip row has no popup to misplace and uses the same colour language
 * as the action badges in the rows below.
 */
@Composable
private fun ActionFilterChips(
    selected: ActionFilter,
    status: StreamStatus,
    hideLanReverse: Boolean,
    onHideLanReverseChange: (Boolean) -> Unit,
    onSelect: (ActionFilter) -> Unit,
) {
    Row(
        modifier = Modifier.fillMaxWidth(),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Row(
            modifier = Modifier.weight(1f),
            horizontalArrangement = Arrangement.spacedBy(4.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            ActionFilter.entries.forEach { filter ->
                val tone = when (filter) {
                    ActionFilter.All -> MaterialTheme.colorScheme.primary
                    ActionFilter.Proxy -> DigitDnsTheme.colors.purple
                    ActionFilter.Direct -> DigitDnsTheme.colors.success
                    ActionFilter.Block -> MaterialTheme.colorScheme.error
                }
                val active = filter == selected
                val shape = RoundedCornerShape(999.dp)
                Box(
                    modifier = Modifier
                        .clip(shape)
                        .background(if (active) tone.copy(alpha = 0.16f) else MaterialTheme.colorScheme.surface)
                        .border(
                            width = 1.dp,
                            color = if (active) tone.copy(alpha = 0.55f) else MaterialTheme.colorScheme.outlineVariant,
                            shape = shape,
                        )
                        .clickable { onSelect(filter) }
                        .padding(horizontal = 7.dp, vertical = 4.dp),
                ) {
                    Text(
                        text = filter.name,
                        style = MaterialTheme.typography.labelSmall.copy(fontWeight = FontWeight.Bold),
                        color = if (active) tone else MaterialTheme.colorScheme.onSurfaceVariant,
                        maxLines = 1,
                    )
                }
            }
        }
        Spacer(Modifier.width(4.dp))
        Row(
            modifier = Modifier
                .toggleable(
                    value = hideLanReverse,
                    role = Role.Switch,
                    onValueChange = onHideLanReverseChange,
                )
                .semantics { contentDescription = "Hide LAN queries" },
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(2.dp),
        ) {
            Box(
                modifier = Modifier.size(width = 36.dp, height = 24.dp),
                contentAlignment = Alignment.Center,
            ) {
                Switch(
                    checked = hideLanReverse,
                    onCheckedChange = null,
                    modifier = Modifier.scale(0.65f),
                )
            }
            Text(
                "Hide LAN",
                style = MaterialTheme.typography.labelSmall,
                maxLines = 1,
            )
        }
        Spacer(Modifier.width(4.dp))
        // The connection state belongs at the trailing edge of the filter row.
        // It used to sit at the end of the scrolling button row above, which put
        // it off-screen on a phone exactly when an operator needed it.
        StreamStatusChip(status)
    }
}

@Composable
private fun EmptyState(state: LiveQueryLogUiState) {
    Box(modifier = Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
        Text(
            text = if (state.source.isEmpty()) {
                "Waiting for queries…"
            } else {
                "No queries match the filter."
            },
            style = MaterialTheme.typography.bodyMedium,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
    }
}

/** The live-log pill is a status column, not a sentence: long relay actions get
 * a compact label so every pill stays close to the width of the Domains list
 * status badges. The full label remains in the tooltip/quick-action menu. */
private fun liveActionLabel(action: String): String = when (action.uppercase(Locale.ROOT)) {
    "PROXY_IPV6_SINK" -> "IPv6"
    "PROXY_HTTPS_SINK" -> "HTTPS"
    "PROXY_FAILED" -> "Failed"
    "RATELIMIT" -> "Rate"
    "SERVFAIL" -> "Fail"
    "BLOCK" -> "Block"
    else -> queryActionStyle(action).label
}

@Composable
@Suppress("LongMethod", "CyclomaticComplexMethod")
private fun QueryRow(
    event: QueryEvent,
    change: QueryActionChange?,
    onAction: (RouteAction, List<String>) -> Unit,
    onCopyDomain: (String) -> Unit,
    onOpenClient: (LiveClientTarget) -> Unit,
    patterns: Set<String>,
    actionPillWidth: Dp,
) {
    var menuOpen by remember { mutableStateOf(false) }
    var relayOpen by remember(event.id) { mutableStateOf(false) }
    // Read-only DNS response detail for this row. Kept separate from relayOpen so
    // the two dialogs never stack, and keyed on the query id so a recycled row
    // never inherits the previous query's open state.
    var infoOpen by remember(event.id) { mutableStateOf(false) }
    var rowSize by remember { mutableStateOf(IntSize.Zero) }
    var rowY by remember { mutableStateOf(0f) }
    Box(modifier = Modifier.onGloballyPositioned { coords -> rowSize = coords.size; rowY = coords.positionInRoot().y }) {
        PanelCard(
            modifier = Modifier
                .fillMaxWidth()
                .padding(horizontal = 12.dp, vertical = 4.dp)
                .heightIn(min = PanelRowDefaults.height),
            verticalPadding = 8.dp,
            contentPadding = 8.dp,
            contentAlignment = Alignment.CenterStart,
            highlighted = menuOpen,
        ) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                verticalAlignment = Alignment.CenterVertically,
                // Keep the fixed action pill and the trailing pictogram visually
                // joined: the pictogram's offset closes the remaining gap.
                horizontalArrangement = Arrangement.spacedBy(0.dp),
            ) {
            // Keep the left text at its old margin while the trailing pictogram
            // moves closer to the card edge.
            Spacer(Modifier.width(8.dp))
            Row(
                modifier = Modifier.weight(1f),
                verticalAlignment = Alignment.Bottom,
            ) {
            val registered = event.accountName.isNotBlank() &&
                !event.accountName.equals("Public", ignoreCase = true)
            val clientLine = when {
                event.clientIp.isBlank() -> event.accountName.ifBlank { "unknown" }
                registered && event.deviceName.isNotBlank() ->
                    "${event.deviceName} · ${event.accountName} · ${event.clientIp}"
                registered -> "${event.accountName} · ${event.clientIp}"
                else -> "${event.clientIp} · Unregistered"
            }
            Column(modifier = Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(2.dp)) {
                val copyLabel = stringResource(R.string.live_log_domain_copied)
                val infoLabel = stringResource(R.string.live_log_info_desc)
                Text(
                    text = event.domain.ifBlank { "—" },
                    // Tap opens the DNS-response popup; long-press copies the name.
                    // Tapping the domain replaces the old (i) button, which cost a
                    // 32 dp slot on every row. pointerInput keeps both gestures on
                    // one target; the semantics actions keep them reachable through
                    // TalkBack.
                    modifier = Modifier
                        .pointerInput(event.domain) {
                            detectTapGestures(
                                onTap = { if (event.domain.isNotBlank()) infoOpen = true },
                                onLongPress = {
                                    if (event.domain.isNotBlank()) onCopyDomain(event.domain)
                                },
                            )
                        }
                        .semantics {
                            onClick(label = infoLabel) {
                                if (event.domain.isNotBlank()) infoOpen = true
                                event.domain.isNotBlank()
                            }
                            onLongClick(label = copyLabel) {
                                if (event.domain.isNotBlank()) onCopyDomain(event.domain)
                                event.domain.isNotBlank()
                            }
                        },
                    style = MaterialTheme.typography.bodyLarge,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
                // The transport that resolved the name; the client transport is only
                // shown when nothing upstream was involved. Only that token is
                // coloured, so the rest of the line stays at the muted body colour.
                val resolvedBy = event.upstreamProtocol.ifBlank { event.protocol }
                val protocolTint = protocolColor(resolvedBy)
                Text(
                    text = buildAnnotatedString {
                        append(clientLine)
                        if (resolvedBy.isNotBlank()) {
                            append(" · ")
                            withStyle(SpanStyle(color = protocolTint, fontWeight = FontWeight.SemiBold)) {
                                append(protocolLabel(resolvedBy))
                            }
                        }
                        if (event.latencyMs > 0) append(" · ${formatLatencyMs(event.latencyMs)}")
                        if (event.upstream.isNotBlank()) append(" · via ${event.upstream}")
                        if (event.timestamp.isNotBlank()) {
                            val t = event.timestamp.substringAfter('T').substringBefore('.').trimEnd('Z')
                            append(" · $t")
                        }
                    },
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
            }
            }

            Spacer(Modifier.width(8.dp))
            // Relay flag + status badge. The DNS detail opens from the domain text
            // on the left, so no per-row info button is spent on it; the flag
            // explains the exit and the badge opens the routing menu.
            Row(
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(6.dp),
            ) {
                if (event.action.equals("PROXY", ignoreCase = true) && event.relayCountry.isNotBlank()) {
                    val relayLabel = event.relayAgentName.ifBlank { event.relayCountry }
                    val relayDescription = stringResource(R.string.live_log_relay_desc, relayLabel)
                    Box(
                        modifier = Modifier
                            .size(32.dp)
                            .clip(RoundedCornerShape(4.dp))
                            .clickable { relayOpen = true }
                            .semantics { contentDescription = relayDescription },
                        contentAlignment = Alignment.Center,
                    ) {
                        CountryFlag(
                            country = event.relayCountry,
                            width = 18.dp,
                            height = 13.dp,
                        )
                    }
                }
                ActionBadge(
                    action = event.action,
                    change = change,
                    domain = event.domain,
                    onClick = { menuOpen = true },
                    enabled = event.domain.isNotBlank(),
                    width = actionPillWidth,
                )
            }
            // The client pictogram gets its own trailing slot, outside both the
            // weighted text column and the relay/status group. Its x-position is
            // therefore the row's right edge regardless of how wide the action
            // pill is, so the same column lines up down the whole live log.
            if (event.clientIp.isNotBlank()) {
                val personRegistered = event.accountName.isNotBlank() &&
                    !event.accountName.equals("Public", ignoreCase = true)
                val clientDescription = if (personRegistered) {
                    "Manage client ${event.accountName.ifBlank { event.clientIp }} (${event.clientIp})"
                } else {
                    "Add client ${event.clientIp} to a user"
                }
                Box(
                    modifier = Modifier
                        .size(32.dp)
                        .clip(CircleShape)
                        .clickable {
                            onOpenClient(
                                LiveClientTarget(
                                    ip = event.clientIp,
                                    name = event.accountName,
                                    kind = if (personRegistered) LiveClientKind.Registered else LiveClientKind.Unregistered,
                                ),
                            )
                        }
                        .semantics { contentDescription = clientDescription },
                    contentAlignment = Alignment.Center,
                ) {
                    Icon(
                        imageVector = if (personRegistered) Icons.Filled.Person else Icons.Filled.PersonAdd,
                        contentDescription = null,
                        tint = MaterialTheme.colorScheme.onSurfaceVariant,
                        modifier = Modifier.size(16.dp),
                    )
                }
            }
        }

        }
        if (infoOpen) {
            SharedDnsDetailsDialog(event.toDnsDetails(), onDismiss = { infoOpen = false })
        }
        if (relayOpen) {
            RelayDetailsDialog(event, onDismiss = { relayOpen = false })
        }
        RouteActionMenu(
            domain = event.domain,
            expanded = menuOpen,
            onDismiss = { menuOpen = false },
            onAction = onAction,
            allowRemove = false,
            patterns = patterns,
            anchorSize = rowSize,
            anchorY = rowY,
        )
    }
}



/** The read-only relay explanation opened by the small flag in a live-log row. */
@Composable
private fun RelayDetailsDialog(event: QueryEvent, onDismiss: () -> Unit) {
    val country = event.relayCountry.trim().uppercase(Locale.US)
    val countryLabel = if (country.length == 2) {
        Locale("", country).getDisplayCountry(Locale.getDefault()).ifBlank { country }
    } else {
        ""
    }
    val name = event.relayAgentName.ifBlank { countryLabel.ifBlank { stringResource(R.string.relay_this_server) } }
    PanelDialog(
        onDismissRequest = onDismiss,
        solid = true,
        title = { Text(stringResource(R.string.live_log_relay_title)) },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(10.dp),
                ) {
                    CountryFlag(country = country, width = 28.dp, height = 21.dp)
                    Column {
                        Text(name, style = MaterialTheme.typography.bodyLarge, fontWeight = FontWeight.SemiBold)
                        if (countryLabel.isNotBlank()) {
                            Text(
                                countryLabel,
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                        }
                    }
                }
                Text(
                    stringResource(R.string.live_log_relay_body),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
        },
        confirmButton = {
            TextButton(onClick = onDismiss) { Text(stringResource(R.string.action_close)) }
        },
    )
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
@Suppress("LongParameterList")
private fun ActionBadge(
    action: String,
    change: QueryActionChange?,
    domain: String,
    onClick: () -> Unit,
    enabled: Boolean,
    width: Dp,
) {
    val colors = DigitDnsTheme.colors
    val style = queryActionStyle(action)
    val color = actionBadgeColor(style)
    val badgeColor = if (change == null) color else colors.textMuted.copy(alpha = 0.55f)
    val decoration = if (change == null) null else TextDecoration.LineThrough
    val tooltip = change?.let {
        "Quick actions for $domain; rule changed to ${it.to} " +
            "(this row shows the result at query time)"
    }
    val badge: @Composable () -> Unit = {
        StatusBadge(
            text = liveActionLabel(action),
            color = badgeColor,
            modifier = Modifier.width(width),
            textDecoration = decoration,
            // Same chip typography as the Domains list: 10 sp, bold, tracked,
            // and uppercase.
            uppercase = true,
        )
    }
    val clickModifier = if (enabled) Modifier.clickable(onClick = onClick) else Modifier
    if (tooltip == null) {
        Box(modifier = clickModifier) { badge() }
    } else {
        TooltipBox(
            positionProvider = TooltipDefaults.rememberPlainTooltipPositionProvider(),
            tooltip = { PlainTooltip { Text(tooltip) } },
            state = rememberTooltipState(),
        ) {
            Box(modifier = clickModifier.semantics { contentDescription = tooltip }) { badge() }
        }
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun ClientActionSheet(
    target: LiveClientTarget,
    onDismiss: () -> Unit,
    onCreate: () -> Unit,
    onAssign: () -> Unit,
    onCopy: (String) -> Unit,
) {
    val sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true)
    ModalBottomSheet(onDismissRequest = onDismiss, sheetState = sheetState) {
        Column(
            modifier = Modifier.fillMaxWidth().padding(horizontal = 20.dp, vertical = 8.dp),
            verticalArrangement = Arrangement.spacedBy(10.dp),
        ) {
            Text(
                text = if (target.kind == LiveClientKind.Registered) "Registered client" else "Unregistered client",
                style = MaterialTheme.typography.labelMedium,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            Text(
                text = target.ip,
                style = MaterialTheme.typography.titleLarge.copy(fontFamily = PanelMono),
                color = MaterialTheme.colorScheme.onSurface,
            )
            Text(
                text = if (target.kind == LiveClientKind.Registered) {
                    "Assigned to ${target.name.ifBlank { "a user" }}"
                } else {
                    "No user owns this address yet."
                },
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            if (target.kind == LiveClientKind.Unregistered) {
                Button(onClick = onCreate, modifier = Modifier.fillMaxWidth()) {
                    Icon(Icons.Filled.PersonAdd, contentDescription = null, modifier = Modifier.size(16.dp))
                    Spacer(Modifier.width(6.dp))
                    Text("Create new user")
                }
            }
            OutlinedButton(onClick = onAssign, modifier = Modifier.fillMaxWidth()) {
                Icon(Icons.Filled.Person, contentDescription = null, modifier = Modifier.size(16.dp))
                Spacer(Modifier.width(6.dp))
                Text(if (target.kind == LiveClientKind.Registered) "Move to another user" else "Add to existing user")
            }
            TextButton(onClick = { onCopy(target.ip) }, modifier = Modifier.fillMaxWidth()) {
                Text("Copy IP")
            }
            Spacer(Modifier.height(8.dp))
        }
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
@Suppress("LongMethod", "CyclomaticComplexMethod")
private fun AssignClientSheet(
    target: LiveClientTarget,
    clients: List<Client>,
    loading: Boolean,
    assigning: Boolean,
    error: String?,
    onDismiss: () -> Unit,
    onAssign: (Client, Boolean) -> Unit,
) {
    var query by remember { mutableStateOf("") }
    var pendingMove by remember { mutableStateOf<Client?>(null) }
    val sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true)
    val move = target.kind == LiveClientKind.Registered
    val filtered = remember(clients, query) {
        val needle = query.trim().lowercase(Locale.US)
        if (needle.isBlank()) {
            clients
        } else {
            clients.filter { client ->
                client.name.lowercase(Locale.US).contains(needle) ||
                    client.id.lowercase(Locale.US).contains(needle) ||
                    client.allowedIps.any { it.lowercase(Locale.US).contains(needle) }
            }
        }
    }

    ModalBottomSheet(onDismissRequest = onDismiss, sheetState = sheetState) {
        Column(
            modifier = Modifier.fillMaxWidth().padding(horizontal = 20.dp, vertical = 8.dp),
            verticalArrangement = Arrangement.spacedBy(10.dp),
        ) {
            Text(
                text = if (move) "Move ${target.ip}" else "Add ${target.ip}",
                style = MaterialTheme.typography.titleMedium,
                color = MaterialTheme.colorScheme.onSurface,
            )
            Text(
                text = "Choose an existing user.",
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            OutlinedTextField(
                value = query,
                onValueChange = { query = it },
                label = { Text("Search users") },
                singleLine = true,
                modifier = Modifier.fillMaxWidth(),
            )
            when {
                loading -> Text("Loading users…", style = MaterialTheme.typography.bodySmall)
                filtered.isEmpty() -> Text(
                    text = if (clients.isEmpty()) "No users yet." else "No user matches that search.",
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                else -> androidx.compose.foundation.lazy.LazyColumn(
                    modifier = Modifier.fillMaxWidth().heightIn(max = 360.dp),
                    verticalArrangement = Arrangement.spacedBy(6.dp),
                ) {
                    items(filtered, key = { it.id }) { client ->
                        val current = move && client.name == target.name
                        val border = if (current) {
                            MaterialTheme.colorScheme.primary.copy(alpha = 0.45f)
                        } else {
                            MaterialTheme.colorScheme.outlineVariant
                        }
                        Row(
                            modifier = Modifier
                                .fillMaxWidth()
                                .clip(RoundedCornerShape(12.dp))
                                .background(
                                    if (current) {
                                        MaterialTheme.colorScheme.primary.copy(alpha = 0.10f)
                                    } else {
                                        MaterialTheme.colorScheme.surfaceVariant.copy(alpha = 0.35f)
                                    },
                                )
                                .border(1.dp, border, RoundedCornerShape(12.dp))
                                .clickable(enabled = !current && !assigning) {
                                    if (move) pendingMove = client else onAssign(client, false)
                                }
                                .padding(vertical = 8.dp, horizontal = 10.dp),
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(10.dp),
                        ) {
                            Box(
                                modifier = Modifier
                                    .size(32.dp)
                                    .clip(CircleShape)
                                    .background(MaterialTheme.colorScheme.surface)
                                    .border(1.dp, border, CircleShape),
                                contentAlignment = Alignment.Center,
                            ) {
                                Icon(
                                    imageVector = Icons.Filled.Person,
                                    contentDescription = null,
                                    tint = if (current) {
                                        MaterialTheme.colorScheme.primary
                                    } else {
                                        MaterialTheme.colorScheme.onSurfaceVariant
                                    },
                                    modifier = Modifier.size(18.dp),
                                )
                            }
                            Column(modifier = Modifier.weight(1f)) {
                                Text(
                                    text = client.name.ifBlank { client.id },
                                    style = MaterialTheme.typography.bodyMedium,
                                    color = MaterialTheme.colorScheme.onSurface,
                                    maxLines = 1,
                                    overflow = TextOverflow.Ellipsis,
                                )
                                Text(
                                    text = "${client.id} · ${clientStateLabel(client)}",
                                    style = MaterialTheme.typography.labelSmall,
                                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                                    maxLines = 1,
                                )
                            }
                            Text(
                                text = clientDeviceSummary(client) + if (current) " · Current" else "",
                                style = MaterialTheme.typography.labelSmall,
                                color = if (current) {
                                    MaterialTheme.colorScheme.primary
                                } else {
                                    MaterialTheme.colorScheme.onSurfaceVariant
                                },
                            )
                        }
                    }
                }
            }
            error?.takeIf { it.isNotBlank() }?.let {
                Text(
                    text = it,
                    style = MaterialTheme.typography.bodySmall,
                    color = DigitDnsTheme.colors.danger,
                )
            }
            if (assigning) {
                Text(
                    text = "Saving…",
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            Spacer(Modifier.height(8.dp))
        }
    }

    pendingMove?.let { client ->
        PanelDialog(
            onDismissRequest = { pendingMove = null },
            title = { Text("Move ${target.ip}?") },
            text = {
                Text(
                    "Move ${target.ip} from ${target.name.ifBlank { "the current user" }} " +
                        "to ${client.name.ifBlank { client.id }}? The old account loses this " +
                        "address immediately and the new account starts being billed for its queries.",
                )
            },
            confirmButton = {
                TextButton(
                    onClick = {
                        pendingMove = null
                        onAssign(client, true)
                    },
                ) { Text("Move") }
            },
            dismissButton = {
                TextButton(onClick = { pendingMove = null }) { Text(stringResource(R.string.action_cancel)) }
            },
        )
    }
}

private fun clientDeviceSummary(client: Client): String {
    // CIDRs are network entries, not subscriber devices; the service excludes
    // them from MaxDevices too.
    val hosts = client.allowedIps.count { !it.contains('/') }
    val max = client.maxDevices
    val limit = when {
        max < 0 -> "Unlimited"
        max == 0 -> "Limit 1"
        else -> "Limit $max"
    }
    return "$hosts devices · $limit"
}

private fun clientStateLabel(client: Client): String = when {
    !client.enabled -> "Disabled"
    client.quotaExceeded -> "No quota"
    client.isExpired -> "Expired"
    else -> "Active"
}
