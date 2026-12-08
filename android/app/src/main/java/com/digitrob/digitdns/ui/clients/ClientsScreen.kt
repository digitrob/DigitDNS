package com.digitrob.digitdns.ui.clients

import android.net.Uri
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.navigationBarsPadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.Send
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.Check
import androidx.compose.material.icons.filled.CheckCircle
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.Lock
import androidx.compose.material.icons.filled.MoreVert
import androidx.compose.material.icons.filled.Pause
import androidx.compose.material.icons.filled.PlayArrow
import androidx.compose.material.icons.filled.QrCode2
import androidx.compose.material.icons.filled.AllInclusive
import androidx.compose.material.icons.filled.ContentCopy
import androidx.compose.material.icons.filled.Edit
import androidx.compose.material.icons.filled.Monitor
import androidx.compose.material.icons.filled.Link
import androidx.compose.material.icons.filled.Timer
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.SnackbarHostState
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.compositeOver
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.draw.clip
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.ui.platform.LocalClipboardManager
import androidx.compose.ui.text.AnnotatedString
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import androidx.hilt.navigation.compose.hiltViewModel
import com.digitrob.digitdns.R
import androidx.lifecycle.compose.LifecycleResumeEffect
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import com.digitrob.digitdns.domain.model.Client
import com.digitrob.digitdns.domain.model.relayRelativeAge
import com.digitrob.digitdns.domain.model.ClientLinks
import com.digitrob.digitdns.ui.components.DigitDnsDropdownMenu
import com.digitrob.digitdns.ui.components.deviceIconOption
import com.digitrob.digitdns.ui.components.deviceIconOptions
import com.digitrob.digitdns.ui.components.PanelCard
import com.digitrob.digitdns.ui.components.PanelDialog
import com.digitrob.digitdns.ui.components.PanelRefreshBox
import com.digitrob.digitdns.ui.components.PanelScreenHeader
import com.digitrob.digitdns.ui.components.PanelSnackbarHost
import com.digitrob.digitdns.ui.components.PanelToggle
import com.digitrob.digitdns.ui.components.QrCode
import com.digitrob.digitdns.ui.components.SwipeToDeleteRow
import com.digitrob.digitdns.ui.components.QuotaBar
import com.digitrob.digitdns.ui.components.StatusBadge
import com.digitrob.digitdns.ui.components.clickableText
import com.digitrob.digitdns.ui.components.showPanelToast
import com.digitrob.digitdns.ui.formatBytes
import com.digitrob.digitdns.ui.formatCount
import com.digitrob.digitdns.ui.formatDayDelta
import com.digitrob.digitdns.ui.theme.DigitDnsTheme
import com.digitrob.digitdns.ui.theme.PanelMono
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch

/**
 * The client list: every subscriber, searchable, each showing the two things an
 * operator scans for — is it active, and how much quota is left.
 *
 * The quick actions (link, bot card, +30 days, lifetime) sit behind one ⋮ menu
 * on the row, the same way the web table keeps the row compact and pushes the
 * secondary actions into a popover. Tapping the row itself still opens the full
 * detail dialog.
 */
@Suppress("LongMethod")
@Composable
fun ClientsScreen(
    viewModel: ClientsViewModel = hiltViewModel(),
) {
    val state by viewModel.state.collectAsStateWithLifecycle()
    var showCreate by remember { mutableStateOf(false) }
    // The client being edited. The list stays on screen behind the popup, so the
    // operator closes it and carries on with the row they were reading.
    var editingClientId by remember { mutableStateOf<String?>(null) }
    // The account whose LAN-device popup is open. The dialog owns its own
    // loading state; the row only names the account.
    var devicesClient by remember { mutableStateOf<Client?>(null) }
    // Hoisted so the client can be loaded *before* the popup mounts; otherwise the
    // first frame is a small spinner (or the previous client) that the real form then
    // replaces, which reads as the window jumping.
    val detailViewModel: ClientDetailViewModel =
        hiltViewModel(key = ClientDetailViewModel.DETAIL_VIEWMODEL_KEY)

    val clipboard = LocalClipboardManager.current
    val snackbar = remember { SnackbarHostState() }
    val scope = rememberCoroutineScope()

    val copy: (String, String) -> Unit = { value, label ->
        clipboard.setText(AnnotatedString(value))
        scope.launch { snackbar.showPanelToast("$label copied.") }
    }

    // Refetch whenever the list comes back into view. The first resume follows the
    // ViewModel's own init refresh; running both would issue the same two calls twice.
    var firstResume by remember { mutableStateOf(true) }
    var resumed by remember { mutableStateOf(false) }
    LifecycleResumeEffect(Unit) {
        resumed = true
        if (firstResume) firstResume = false else viewModel.refresh()
        onPauseOrDispose { resumed = false }
    }

    // Last seen is persisted by the 30-second query flush. A silent refresh while
    // the screen is resumed keeps the relative label current without showing the
    // pull-to-refresh indicator or interrupting an in-flight quick action.
    LaunchedEffect(resumed) {
        if (!resumed) return@LaunchedEffect
        while (true) {
            delay(30_000)
            if (viewModel.state.value.busyId == null) viewModel.refresh()
        }
    }

    LaunchedEffect(state.message) {
        val message = state.message ?: return@LaunchedEffect
        snackbar.showPanelToast(message)
        viewModel.dismissMessage()
    }

    Box(modifier = Modifier.fillMaxSize()) {
        Column(modifier = Modifier.fillMaxSize()) {
            ClientsTopBar(
                query = state.query,
                allowAll = state.allowAll,
                onQueryChange = viewModel::onQueryChange,
                onNewClient = { showCreate = true },
                onAccessModeChange = viewModel::onAccessModeChange,
            )
            ClientRangeChips(
                selected = state.queryRange,
                onSelect = viewModel::setQueryRange,
            )

            PanelRefreshBox(
                isRefreshing = state.isRefreshing,
                onRefresh = { viewModel.refresh(userInitiated = true) },
                modifier = Modifier.fillMaxSize(),
            ) {
                ClientList(
                    state = state,
                    onOpen = {
                        detailViewModel.open(it)
                        editingClientId = it
                    },
                    onRenew = viewModel::renew,
                    onToggle = viewModel::toggle,
                    onMakeLifetime = viewModel::makeLifetime,
                    onDelete = viewModel::delete,
                    onCopy = copy,
                    onDevices = { devicesClient = it },
                    onSetIcon = viewModel::setIcon,
                )
            }
        }

        Box(modifier = Modifier.align(Alignment.BottomCenter)) {
            PanelSnackbarHost(hostState = snackbar)
        }
    }

    ClientDialogs(
        showCreate = showCreate,
        editingClientId = editingClientId,
        devicesClient = devicesClient,
        queryRange = state.queryRange,
        origin = state.origin,
        onCloseCreate = { showCreate = false },
        onCloseDetail = { editingClientId = null },
        onCloseDevices = {
            devicesClient = null
            viewModel.refresh()
        },
        onDevicesRange = viewModel::setQueryRange,
        onRefreshList = { viewModel.refresh() },
        detailViewModel = detailViewModel,
    )
}

/** The add action, search box and the server-wide "allow all" notice. */
@Composable
private fun ClientsTopBar(
    query: String,
    allowAll: Boolean,
    onQueryChange: (String) -> Unit,
    onNewClient: () -> Unit,
    onAccessModeChange: (Boolean) -> Unit,
) {
    PanelScreenHeader {
        IconButton(onClick = onNewClient) {
            Icon(Icons.Filled.Add, contentDescription = "New user")
        }
    }

    OutlinedTextField(
        value = query,
        onValueChange = onQueryChange,
        label = { Text(stringResource(R.string.clients_search_hint)) },
        singleLine = true,
        modifier = Modifier.fillMaxWidth().padding(horizontal = 12.dp),
    )

    Row(
        modifier = Modifier
            .fillMaxWidth()
            .padding(horizontal = 12.dp, vertical = 4.dp),
        horizontalArrangement = Arrangement.Center,
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Icon(
            Icons.Filled.Lock,
            contentDescription = null,
            tint = DigitDnsTheme.colors.success,
            modifier = Modifier.size(18.dp),
        )
        Spacer(Modifier.width(4.dp))
        Text(stringResource(R.string.clients_public_mode), style = MaterialTheme.typography.bodyMedium)
        Spacer(Modifier.width(8.dp))
        PanelToggle(
            checked = !allowAll,
            onCheckedChange = { onAccessModeChange(!it) },
        )
        Spacer(Modifier.width(8.dp))
        Text(stringResource(R.string.clients_whitelist_mode), style = MaterialTheme.typography.bodyMedium)
        Spacer(Modifier.width(4.dp))
        Icon(
            Icons.Filled.Lock,
            contentDescription = null,
            tint = DigitDnsTheme.colors.info,
            modifier = Modifier.size(18.dp),
        )
    }
}

/** The row callbacks grouped so the card's parameter list stays readable. */
private data class ClientRowActions(
    val onOpen: () -> Unit,
    val onToggle: () -> Unit,
    val onRenew: () -> Unit,
    val onMakeLifetime: () -> Unit,
    val onDevices: () -> Unit,
    val onSetIcon: (String) -> Unit,
    val onCopy: (String, String) -> Unit,
)

/** The selected range's count for one row. */
private data class ClientQueryWindow(
    val count: Long?,
    val approximate: Boolean,
    val unavailable: Boolean,
)

@Composable
private fun ClientRow(
    client: Client,
    origin: String,
    dnsAddress: String,
    busy: Boolean,
    query: ClientQueryWindow,
    deviceCount: Int,
    actions: ClientRowActions,
) {
    var showBotCard by remember { mutableStateOf(false) }
    var showQr by remember { mutableStateOf(false) }

    PanelCard(
        modifier = Modifier.fillMaxWidth().clickableText(actions.onOpen),
        verticalPadding = 8.dp,
    ) {
        Column(verticalArrangement = Arrangement.spacedBy(3.dp)) {
            ClientRowHeading(
                client = client,
                origin = origin,
                busy = busy,
                actions = actions,
                onShowBotCard = { showBotCard = true },
                onShowQr = { showQr = true },
            )
            ClientRowSummary(
                client = client,
                query = query,
                deviceCount = deviceCount,
                onDevices = actions.onDevices,
            )
        }
    }

    if (showBotCard) {
        BotCardDialog(
            client = client,
            origin = origin,
            dnsAddress = dnsAddress,
            onDismiss = { showBotCard = false },
            onCopy = actions.onCopy,
        )
    }

    if (showQr) {
        ClientQrDialog(
            client = client,
            origin = origin,
            onCopy = actions.onCopy,
            onDismiss = { showQr = false },
        )
    }
}

/** Name, status and the kebab menu — the top line of a roster row. */
@Composable
private fun ClientRowHeading(
    client: Client,
    origin: String,
    busy: Boolean,
    actions: ClientRowActions,
    onShowBotCard: () -> Unit,
    onShowQr: () -> Unit,
) {
    val colors = DigitDnsTheme.colors
    Row(verticalAlignment = Alignment.CenterVertically) {
        ClientIconPicker(client = client, onSetIcon = actions.onSetIcon)
        Spacer(Modifier.width(4.dp))
        Text(
            text = client.name.ifBlank { client.id },
            style = MaterialTheme.typography.titleSmall,
            color = MaterialTheme.colorScheme.onSurface,
            maxLines = 1,
            overflow = TextOverflow.Ellipsis,
            modifier = Modifier.weight(1f),
        )
        if (busy) {
            Spacer(Modifier.width(6.dp))
            CircularProgressIndicator(strokeWidth = 2.dp, modifier = Modifier.size(14.dp))
        }
        Spacer(Modifier.width(6.dp))
        StatusBadge(
            text = clientStatusLabel(client),
            color = clientStatusColor(client, colors),
        )
        Spacer(Modifier.width(2.dp))
        IconButton(
            onClick = actions.onOpen,
            modifier = Modifier.size(36.dp),
        ) {
            Icon(
                Icons.Filled.Edit,
                contentDescription = "Edit user",
                modifier = Modifier.size(17.dp),
            )
        }
        IconButton(
            onClick = actions.onToggle,
            enabled = !busy,
            modifier = Modifier.size(36.dp),
        ) {
            Icon(
                if (client.enabled) Icons.Filled.Pause else Icons.Filled.PlayArrow,
                contentDescription = if (client.enabled) "Disable user" else "Enable user",
                modifier = Modifier.size(17.dp),
            )
        }
        Spacer(Modifier.width(2.dp))
        ClientRowMenu(
            client = client,
            origin = origin,
            busy = busy,
            actions = actions,
            onShowBotCard = onShowBotCard,
            onShowQr = onShowQr,
        )
    }
}

/** The account pictogram, which doubles as its picker. */
@Composable
private fun ClientIconPicker(client: Client, onSetIcon: (String) -> Unit) {
    val colors = DigitDnsTheme.colors
    var iconMenu by remember { mutableStateOf(false) }
    val iconOptions = deviceIconOptions()
    val iconVisual = deviceIconOption(iconOptions, client.icon, fallback = "user")
    Box {
        IconButton(onClick = { iconMenu = true }, modifier = Modifier.size(30.dp)) {
            Icon(
                iconVisual.icon,
                contentDescription = "User pictogram: ${iconVisual.label}",
                tint = iconVisual.tone,
                modifier = Modifier.size(18.dp),
            )
        }
        DigitDnsDropdownMenu(
            expanded = iconMenu,
            onDismissRequest = { iconMenu = false },
            modifier = Modifier.widthIn(max = 300.dp),
        ) {
            iconOptions.forEach { option ->
                DropdownMenuItem(
                    text = {
                        Text(
                            option.label,
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurface,
                        )
                    },
                    leadingIcon = {
                        Icon(
                            option.icon,
                            contentDescription = null,
                            tint = option.tone,
                            modifier = Modifier.size(18.dp),
                        )
                    },
                    trailingIcon = {
                        if (option.key == iconVisual.key) {
                            Icon(
                                Icons.Filled.CheckCircle,
                                contentDescription = null,
                                tint = colors.success,
                                modifier = Modifier.size(18.dp),
                            )
                        }
                    },
                    onClick = {
                        iconMenu = false
                        if (option.key != iconVisual.key) onSetIcon(option.key)
                    },
                )
            }
        }
    }
}

/** The row menu: link, QR, bot, +30 days and lifetime, plus the link preview popup. */
@Suppress("LongMethod") // One menu with its anchored link-preview popup; splitting hides the grouping.
@Composable
private fun ClientRowMenu(
    client: Client,
    origin: String,
    busy: Boolean,
    actions: ClientRowActions,
    onShowBotCard: () -> Unit,
    onShowQr: () -> Unit,
) {
    var menuOpen by remember { mutableStateOf(false) }
    var showLink by remember { mutableStateOf(false) }
    val subscription = if (origin.isBlank()) "" else ClientLinks.subscriptionLink(origin, client)

    Box {
        IconButton(
            onClick = { menuOpen = true },
            modifier = Modifier.size(36.dp),
        ) {
            Icon(
                Icons.Filled.MoreVert,
                contentDescription = stringResource(R.string.clients_more_actions),
                modifier = Modifier.size(18.dp),
            )
        }
        DigitDnsDropdownMenu(expanded = menuOpen, onDismissRequest = { menuOpen = false }) {
            DropdownMenuItem(
                text = { Text(stringResource(R.string.clients_link)) },
                leadingIcon = { Icon(Icons.Filled.Link, contentDescription = null) },
                onClick = {
                    menuOpen = false
                    showLink = true
                },
            )
            DropdownMenuItem(
                text = { Text(stringResource(R.string.clients_show_qr)) },
                leadingIcon = { Icon(Icons.Filled.QrCode2, contentDescription = null) },
                enabled = origin.isNotBlank(),
                onClick = {
                    menuOpen = false
                    onShowQr()
                },
            )
            DropdownMenuItem(
                text = { Text(stringResource(R.string.clients_bot)) },
                leadingIcon = { Icon(Icons.AutoMirrored.Filled.Send, contentDescription = null) },
                enabled = origin.isNotBlank(),
                onClick = {
                    menuOpen = false
                    onShowBotCard()
                },
            )
            DropdownMenuItem(
                text = { Text(stringResource(R.string.clients_renew_30d)) },
                leadingIcon = { Icon(Icons.Filled.Timer, contentDescription = null) },
                enabled = !busy,
                onClick = {
                    menuOpen = false
                    actions.onRenew()
                },
            )
            DropdownMenuItem(
                text = { Text(stringResource(R.string.clients_lifetime)) },
                leadingIcon = { Icon(Icons.Filled.AllInclusive, contentDescription = null) },
                enabled = !busy && client.expiresAt != null,
                onClick = {
                    menuOpen = false
                    actions.onMakeLifetime()
                },
            )
        }
        // The old Link chip's popup, now anchored to the same menu button: the
        // full URL stays visible before copying because it is too long for a
        // toast and the operator may want to read it.
        DigitDnsDropdownMenu(expanded = showLink, onDismissRequest = { showLink = false }) {
            Text(
                text = subscription.ifBlank { "Subscription origin is not configured." },
                style = MaterialTheme.typography.bodySmall,
                modifier = Modifier.padding(horizontal = 12.dp, vertical = 8.dp).widthIn(max = 280.dp),
            )
            if (subscription.isNotBlank()) {
                DropdownMenuItem(
                    text = { Text(stringResource(R.string.clients_copy_link)) },
                    leadingIcon = { Icon(Icons.Filled.ContentCopy, contentDescription = null) },
                    onClick = {
                        showLink = false
                        actions.onCopy(subscription, "Subscription link")
                    },
                )
            }
        }
    }
}

/** Traffic and expiry, then queries and last seen, then the quota bar when capped.
 * The LAN-device chip is bottom-aligned in a fixed-width slot on the right, so a
 * one-digit and a four-digit device count cannot move it from row to row. */
@Composable
private fun ClientRowSummary(
    client: Client,
    query: ClientQueryWindow,
    deviceCount: Int,
    onDevices: () -> Unit,
) {
    Row(verticalAlignment = Alignment.Bottom) {
        Column(modifier = Modifier.weight(1f)) {
            Text(
                text = clientTrafficLine(client),
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
            )
            Text(
                text = clientActivityLine(client, query),
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
            )
            if (client.hasQuota) {
                QuotaBar(fraction = client.quotaFraction)
            }
        }
        Spacer(Modifier.width(8.dp))
        if (client.hasLanDevices) {
            DeviceCountChip(count = deviceCount, onClick = onDevices)
        } else {
            // Keep the activity text's right edge on the same line whether or not
            // this account has a LAN roster.
            Spacer(Modifier.width(64.dp))
        }
    }
}

/** The row's bottom-right LAN-device affordance: monitor icon + found count. */
@Composable
private fun DeviceCountChip(count: Int, onClick: () -> Unit) {
    val colors = DigitDnsTheme.colors
    Row(
        modifier = Modifier
            .width(64.dp)
            .heightIn(min = 26.dp)
            .clip(RoundedCornerShape(7.dp))
            .background(colors.bgTile)
            .border(1.dp, colors.borderColor, RoundedCornerShape(7.dp))
            .clickable(onClick = onClick)
            .padding(horizontal = 6.dp, vertical = 3.dp),
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.Center,
    ) {
        Icon(
            Icons.Filled.Monitor,
            contentDescription = "LAN devices",
            tint = colors.info,
            modifier = Modifier.size(15.dp),
        )
        if (count > 0) {
            Spacer(Modifier.width(4.dp))
            Text(
                text = formatCount(count),
                style = MaterialTheme.typography.labelSmall.copy(fontFamily = PanelMono),
                color = colors.info,
                maxLines = 1,
            )
        }
    }
}

/** The traffic and expiry line: the two numbers a reseller scans the list for. */
private fun clientTrafficLine(client: Client): String {
    val used = formatBytes(client.trafficUsedBytes)
    val traffic = if (client.hasQuota) {
        val limitBytes = (client.trafficLimitGb * Client.BYTES_PER_GB).toLong()
        "$used / ${formatBytes(limitBytes)}"
    } else {
        "$used used"
    }
    val expiry = client.daysUntilExpiry?.let { days ->
        if (days >= 0) "expires ${formatDayDelta(days)}" else "expired ${formatDayDelta(days)}"
    } ?: "Lifetime"
    return "$traffic · $expiry"
}

/** The activity line: queries in the selected range and when the account was last seen. */
private fun clientActivityLine(client: Client, query: ClientQueryWindow): String {
    val count = when {
        query.unavailable || query.count == null -> "—"
        query.approximate -> "~${formatCount(query.count)}"
        else -> formatCount(query.count)
    }
    val queries = "$count queries"
    val seen = client.lastSeen?.let { "last seen ${relayRelativeAge(it.toString())}" } ?: "never seen"
    return "$queries · $seen"
}

/** The QR bitmap is fixed so toggling the secret only redraws it, never resizes the card. */
private val QR_SIZE = 200.dp
private val QR_WARNING_HEIGHT = 30.dp

/** The subscription QR, with the same "include secret" option as the web card. */
@Suppress("LongMethod") // The QR, link, toggle, fixed warning slot and copy actions are one card.
@Composable
private fun ClientQrDialog(
    client: Client,
    origin: String,
    onCopy: (String, String) -> Unit,
    onDismiss: () -> Unit,
) {
    var includeSecret by remember { mutableStateOf(false) }
    val link = if (origin.isBlank()) "" else ClientLinks.subscriptionLink(origin, client)
    val secret = client.registerSecret
    val content = when {
        link.isBlank() -> ""
        includeSecret && secret.isNotBlank() ->
            "digitdns://sub?link=${Uri.encode(link)}&secret=${Uri.encode(secret)}"
        else -> link
    }
    // A hand-rolled dialog instead of PanelDialog/AlertDialog: the stock title,
    // text and action slots add ~80dp of empty padding around what is really just
    // a QR square and two short rows. Every slot below has a fixed height, so
    // toggling the secret only redraws the QR bitmap -- the card never resizes.
    val container = DigitDnsTheme.colors.bgCard.compositeOver(DigitDnsTheme.colors.bgMain)
    Dialog(onDismissRequest = onDismiss, properties = DialogProperties(usePlatformDefaultWidth = false)) {
        Box(
            modifier = Modifier
                .fillMaxSize()
                .navigationBarsPadding()
                .padding(horizontal = 20.dp),
            contentAlignment = Alignment.Center,
        ) {
            Surface(
                modifier = Modifier
                    .fillMaxWidth()
                    .widthIn(max = 300.dp),
                shape = RoundedCornerShape(14.dp),
                color = container,
            ) {
                Column(
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(start = 12.dp, end = 12.dp, top = 4.dp, bottom = 8.dp),
                    horizontalAlignment = Alignment.CenterHorizontally,
                    verticalArrangement = Arrangement.spacedBy(6.dp),
                ) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(
                            text = stringResource(R.string.clients_qr_title),
                            style = MaterialTheme.typography.titleSmall,
                            modifier = Modifier.weight(1f),
                        )
                        IconButton(onClick = onDismiss, modifier = Modifier.size(32.dp)) {
                            Icon(
                                Icons.Filled.Close,
                                contentDescription = stringResource(R.string.action_close),
                                modifier = Modifier.size(18.dp),
                            )
                        }
                    }
                    Box(
                        modifier = Modifier.size(QR_SIZE).clip(RoundedCornerShape(8.dp)),
                        contentAlignment = Alignment.Center,
                    ) {
                        if (content.isNotBlank()) {
                            QrCode(content = content, size = QR_SIZE)
                        } else {
                            Text(
                                text = stringResource(R.string.clients_qr_no_origin),
                                style = MaterialTheme.typography.bodySmall,
                                color = DigitDnsTheme.colors.warning,
                                textAlign = TextAlign.Center,
                            )
                        }
                    }
                    Text(
                        text = link,
                        style = MaterialTheme.typography.labelSmall.copy(fontFamily = PanelMono),
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                        // Full URL, wrapped: truncating it with an ellipsis hid the
                        // token, and the wrapped lines give the card its taller,
                        // portrait-rectangle shape.
                        modifier = Modifier.fillMaxWidth(),
                        textAlign = TextAlign.Center,
                    )
                    Row(
                        modifier = Modifier
                            .fillMaxWidth()
                            .height(32.dp)
                            .clip(RoundedCornerShape(6.dp))
                            .clickable(enabled = secret.isNotBlank()) { includeSecret = !includeSecret },
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        // A hand-drawn checkbox: material's has a mandatory 48dp
                        // touch target, which would be taller than this whole row.
                        val accent = MaterialTheme.colorScheme.primary
                        Box(
                            modifier = Modifier
                                .size(18.dp)
                                .clip(RoundedCornerShape(4.dp))
                                .background(if (includeSecret) accent else Color.Transparent)
                                .border(
                                    1.dp,
                                    if (includeSecret) accent else DigitDnsTheme.colors.borderColor,
                                    RoundedCornerShape(4.dp),
                                ),
                            contentAlignment = Alignment.Center,
                        ) {
                            if (includeSecret) {
                                Icon(
                                    Icons.Filled.Check,
                                    contentDescription = null,
                                    modifier = Modifier.size(13.dp),
                                    tint = DigitDnsTheme.colors.knob,
                                )
                            }
                        }
                        Spacer(Modifier.width(8.dp))
                        Text(
                            text = stringResource(R.string.clients_qr_include_secret),
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                    // Fixed-height warning slot so the message appearing cannot move
                    // the QR, the link or the buttons.
                    Box(
                        modifier = Modifier.fillMaxWidth().height(QR_WARNING_HEIGHT),
                        contentAlignment = Alignment.Center,
                    ) {
                        if (includeSecret && secret.isNotBlank()) {
                            Text(
                                text = stringResource(R.string.clients_qr_secret_warning),
                                style = MaterialTheme.typography.labelSmall,
                                color = DigitDnsTheme.colors.warning,
                                maxLines = 2,
                                overflow = TextOverflow.Ellipsis,
                                textAlign = TextAlign.Center,
                            )
                        }
                    }
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.spacedBy(8.dp, Alignment.CenterHorizontally),
                    ) {
                        OutlinedButton(
                            onClick = { onCopy(link, "Subscription link") },
                            enabled = link.isNotBlank(),
                            modifier = Modifier.height(34.dp),
                            contentPadding = PaddingValues(horizontal = 12.dp, vertical = 0.dp),
                        ) {
                            Text(
                                stringResource(R.string.clients_copy_link),
                                style = MaterialTheme.typography.labelMedium,
                            )
                        }
                        OutlinedButton(
                            onClick = { onCopy(secret, "Registration secret") },
                            enabled = includeSecret && secret.isNotBlank(),
                            modifier = Modifier.height(34.dp),
                            contentPadding = PaddingValues(horizontal = 12.dp, vertical = 0.dp),
                        ) {
                            Text(
                                stringResource(R.string.clients_qr_copy_secret),
                                style = MaterialTheme.typography.labelMedium,
                            )
                        }
                    }
                }
            }
        }
    }
}

/** The bot provisioning text, shown whole: it is meant to be copied, not read in the app. */
@Composable
private fun BotCardDialog(
    client: Client,
    origin: String,
    dnsAddress: String,
    onDismiss: () -> Unit,
    onCopy: (String, String) -> Unit,
) {
    val message = ClientLinks.telegramBotCard(
        client = client,
        origin = origin,
        dnsAddress = dnsAddress,
        expiresLabel = ClientLinks.expiryLabel(client.expiresAt),
    )
    PanelDialog(
        onDismissRequest = onDismiss,
        title = { Text(stringResource(R.string.clients_telegram_card)) },
        solid = true,
        text = {
            Text(
                text = message,
                style = MaterialTheme.typography.bodySmall.copy(fontFamily = FontFamily.Monospace),
                modifier = Modifier.fillMaxWidth().verticalScroll(rememberScrollState()),
            )
        },
        confirmButton = {
            TextButton(onClick = {
                onCopy(message, "Bot card")
                onDismiss()
            }) { Text(stringResource(R.string.action_copy)) }
        },
        dismissButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.action_close)) } },
    )
}

/** Days-to-expiry at or under which an account is shown as "Expiring" (amber). */
private const val EXPIRING_THRESHOLD_DAYS = 3L

private fun Client.isExpiringSoon(): Boolean =
    daysUntilExpiry?.let { it <= EXPIRING_THRESHOLD_DAYS } == true

/** The label a status badge shows, in priority order: the most blocking wins. */
private fun clientStatusLabel(client: Client): String = when {
    client.quotaExceeded -> "Quota"
    client.isExpired -> "Expired"
    !client.enabled -> "Disabled"
    client.isExpiringSoon() -> "Expiring"
    else -> "Active"
}

private fun clientStatusColor(client: Client, colors: com.digitrob.digitdns.ui.theme.ExtendedColors) = when {
    client.quotaExceeded || client.isExpired || !client.enabled -> colors.danger
    client.isExpiringSoon() -> colors.warning
    else -> colors.success
}

@Composable
private fun CenterBox(content: @Composable () -> Unit) {
    Column(
        modifier = Modifier.fillMaxSize(),
        verticalArrangement = Arrangement.Center,
        horizontalAlignment = Alignment.CenterHorizontally,
    ) { content() }
}

@Suppress("LongParameterList")
@Composable
private fun ClientList(
    state: ClientsUiState,
    onOpen: (String) -> Unit,
    onRenew: (Client, Int) -> Unit,
    onToggle: (Client) -> Unit,
    onMakeLifetime: (Client) -> Unit,
    onDelete: (Client) -> Unit,
    onCopy: (String, String) -> Unit,
    onDevices: (Client) -> Unit,
    onSetIcon: (Client, String) -> Unit,
) {
    val filtered = remember(state.clients, state.query) { state.filtered }
    Column(modifier = Modifier.fillMaxSize()) {
        state.error?.takeIf { state.clients.isNotEmpty() }?.let { message ->
            Text(
                text = message,
                color = DigitDnsTheme.colors.danger,
                style = MaterialTheme.typography.bodySmall,
                modifier = Modifier.padding(horizontal = 12.dp, vertical = 4.dp),
            )
        }
        when {
            state.isLoading && state.clients.isEmpty() -> CenterBox {
                CircularProgressIndicator(color = MaterialTheme.colorScheme.primary)
            }
            state.error != null && state.clients.isEmpty() -> CenterBox {
                Text(state.error!!, color = DigitDnsTheme.colors.danger)
            }
            filtered.isEmpty() -> CenterBox {
                Text(
                    text = if (state.query.isBlank()) "No clients yet." else "Nothing matches \"${state.query}\".",
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            else -> LazyColumn(
                modifier = Modifier.fillMaxSize(),
                contentPadding = androidx.compose.foundation.layout.PaddingValues(12.dp),
                verticalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                items(filtered, key = { it.id }) { client ->
                    SwipeToDeleteRow(
                        onDelete = { onDelete(client) },
                        confirmTitle = "Delete client?",
                        confirmText = "Their subscription link and whitelisted address stop working immediately. This cannot be undone.",
                        confirmLabel = "Delete",
                        // The row lives in a vertical list under a pull-to-refresh
                        // container. Material's default dismiss settles a diagonal
                        // gesture by velocity, which could open this dialog while the
                        // operator was actually pulling the list down.
                        strict = true,
                        enabled = !state.isRefreshing,
                    ) {
                        ClientRow(
                            client = client,
                            origin = state.origin,
                            dnsAddress = state.dnsAddress,
                            busy = state.busyId == client.id,
                            query = ClientQueryWindow(
                                count = state.queryCounts[client.id],
                                approximate = state.queryCountsApproximate,
                                unavailable = state.queryCountsUnavailable,
                            ),
                            deviceCount = state.deviceCounts[client.id] ?: client.deviceNames.size,
                            actions = ClientRowActions(
                                onOpen = { onOpen(client.id) },
                                onToggle = { onToggle(client) },
                                onRenew = { onRenew(client, 30) },
                                onMakeLifetime = { onMakeLifetime(client) },
                                onDevices = { onDevices(client) },
                                onSetIcon = { icon -> onSetIcon(client, icon) },
                                onCopy = onCopy,
                            ),
                        )
                    }
                }
            }
        }
    }
}

/**
 * Both client popups, kept out of the list body so the screen reads as list first.
 *
 * Each popup's view model is looked up here (under its own key) so both can live in
 * this tab's store: the create form resets itself when it mounts, and the detail form
 * loads whichever client it was opened for.
 */
@Suppress("LongParameterList")
@Composable
private fun ClientDialogs(
    showCreate: Boolean,
    editingClientId: String?,
    devicesClient: Client?,
    queryRange: com.digitrob.digitdns.domain.model.HistoryRange,
    origin: String,
    onCloseCreate: () -> Unit,
    onCloseDetail: () -> Unit,
    onCloseDevices: () -> Unit,
    onDevicesRange: (com.digitrob.digitdns.domain.model.HistoryRange) -> Unit,
    onRefreshList: () -> Unit,
    detailViewModel: ClientDetailViewModel,
) {
    if (showCreate) {
        NewClientDialog(
            origin = origin,
            onDismiss = onCloseCreate,
            onCreated = {
                onCloseCreate()
                // The list is behind the popup, so it never saw the new client.
                onRefreshList()
            },
            viewModel = hiltViewModel(key = ClientDetailViewModel.CREATE_VIEWMODEL_KEY),
        )
    }

    if (editingClientId != null) {
        ClientDetailDialog(
            clientId = editingClientId,
            origin = origin,
            onDismiss = onCloseDetail,
            onChanged = {
                onCloseDetail()
                // Saved or deleted behind the popup: the list never saw it.
                onRefreshList()
            },
            viewModel = detailViewModel,
        )
    }

    if (devicesClient != null) {
        ClientDevicesDialog(
            clientId = devicesClient.id,
            clientName = devicesClient.name.ifBlank { devicesClient.id },
            initialRange = queryRange,
            onRangeSelect = onDevicesRange,
            onDismiss = onCloseDevices,
        )
    }
}
