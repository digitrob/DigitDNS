package com.digitrob.digitdns.ui.clients

import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.border
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.navigationBarsPadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.ArrowDropDown
import androidx.compose.material.icons.filled.Block
import androidx.compose.material.icons.filled.Check
import androidx.compose.material.icons.filled.CheckCircle
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.Edit
import androidx.compose.material.icons.filled.FilterAlt
import androidx.compose.material.icons.filled.Monitor
import androidx.compose.material.icons.filled.Person
import androidx.compose.material.icons.filled.Shield
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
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
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.compositeOver
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import androidx.hilt.navigation.compose.hiltViewModel
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import com.digitrob.digitdns.core.network.ClientDeviceDto
import com.digitrob.digitdns.core.network.FilterProfileDto
import com.digitrob.digitdns.domain.model.HistoryRange
import com.digitrob.digitdns.ui.components.DigitDnsDropdownMenu
import com.digitrob.digitdns.ui.components.deviceIconOption
import com.digitrob.digitdns.ui.components.deviceIconOptions
import com.digitrob.digitdns.ui.components.PanelCard
import com.digitrob.digitdns.ui.components.PanelDialog
import com.digitrob.digitdns.ui.components.PanelRowDefaults
import com.digitrob.digitdns.ui.components.PanelSnackbarHost
import com.digitrob.digitdns.ui.components.SwipeToDeleteRow
import com.digitrob.digitdns.ui.components.showPanelToast
import com.digitrob.digitdns.ui.formatCount
import com.digitrob.digitdns.ui.theme.DigitDnsTheme
import com.digitrob.digitdns.ui.theme.PanelMono

/**
 * Full-screen LAN-device card, mirroring the web popup.
 *
 * Every device row is two lines like the upstream resolver card: the friendly
 * name (or its inline field) on the first, the address and the selected range's
 * query count on the second. That keeps the whole row readable on a phone
 * without a horizontally scrolling table.
 */
@Suppress("LongMethod")
@Composable
fun ClientDevicesDialog(
    clientId: String,
    clientName: String,
    initialRange: HistoryRange,
    onRangeSelect: (HistoryRange) -> Unit,
    onDismiss: () -> Unit,
    viewModel: ClientDevicesViewModel = hiltViewModel(key = DEVICES_VIEWMODEL_KEY),
) {
    val state by viewModel.state.collectAsStateWithLifecycle()
    val snackbar = remember { SnackbarHostState() }
    var showAddDialog by remember { mutableStateOf(false) }
    val colors = DigitDnsTheme.colors

    LaunchedEffect(clientId) {
        viewModel.open(clientId, clientName, initialRange)
    }
    LaunchedEffect(state.message) {
        val message = state.message ?: return@LaunchedEffect
        snackbar.showPanelToast(message)
        viewModel.dismissMessage()
    }

    Dialog(
        onDismissRequest = onDismiss,
        properties = DialogProperties(usePlatformDefaultWidth = false),
    ) {
        Surface(
            // Match the User Details popup: a wide card inset from the screen
            // edges, not a full-screen sheet. The device list alone scrolls.
            modifier = Modifier
                .fillMaxWidth(0.96f)
                // Leave a clear margin above the system navigation area; 98% of
                // the dialog window sat too close to the bottom edge on phones.
                .fillMaxHeight(0.90f)
                .navigationBarsPadding()
                .imePadding(),
            shape = RoundedCornerShape(12.dp),
            color = colors.bgCard.compositeOver(colors.bgMain),
            contentColor = MaterialTheme.colorScheme.onSurfaceVariant,
        ) {
            Box(modifier = Modifier.fillMaxSize()) {
                Column(modifier = Modifier.fillMaxSize().padding(4.dp)) {
                    DevicePopupHeader(
                        name = state.clientName.ifBlank { clientName },
                        found = state.devices.size,
                        canAdd = state.eligible && state.tracking != "off",
                        onAdd = { showAddDialog = true },
                        onDismiss = onDismiss,
                    )
                    HorizontalDivider(color = colors.borderColor)
                    ClientRangeChips(
                        selected = state.range,
                        onSelect = { range ->
                            onRangeSelect(range)
                            viewModel.setRange(range)
                        },
                    )
                    HorizontalDivider(color = colors.borderColor)

                    when {
                        state.isLoading && state.devices.isEmpty() -> Box(
                            modifier = Modifier.fillMaxWidth().weight(1f),
                            contentAlignment = Alignment.Center,
                        ) { CircularProgressIndicator() }

                        else -> LazyColumn(
                            modifier = Modifier.fillMaxWidth().weight(1f),
                            contentPadding = androidx.compose.foundation.layout.PaddingValues(vertical = 4.dp),
                        ) {
                            item {
                                Column(modifier = Modifier.padding(horizontal = 12.dp, vertical = 4.dp)) {
                                    Text(
                                        text = "Proxied traffic stays counted for the whole account, " +
                                            "because the LAN shares the router's address.",
                                        style = MaterialTheme.typography.bodySmall,
                                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                                    )
                                    Text(
                                        text = "Inherit follows the account's Filtering profile; " +
                                            "any other choice overrides it for this device.",
                                        style = MaterialTheme.typography.bodySmall,
                                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                                        modifier = Modifier.padding(top = 2.dp),
                                    )
                                }
                            }
                            state.error?.let { message ->
                                item {
                                    Text(
                                        text = message,
                                        style = MaterialTheme.typography.bodySmall,
                                        color = colors.danger,
                                        modifier = Modifier.padding(horizontal = 12.dp, vertical = 4.dp),
                                    )
                                }
                            }
                            if (!state.eligible) {
                                item {
                                    EmptyDeviceNotice("This account has a single address, so it has no LAN device list.")
                                }
                            } else if (state.tracking == "off") {
                                item {
                                    EmptyDeviceNotice("LAN device tracking is off. Turn it on in Edit User.")
                                }
                            } else {
                                if (state.devices.isEmpty()) {
                                    item { EmptyDeviceNotice("No devices yet. Add one below.") }
                                } else {
                                    items(state.devices, key = { it.ip }) { device ->
                                        DeviceRow(
                                            device = device,
                                            profiles = state.profiles,
                                            approximate = state.approximate,
                                            unavailable = state.unavailable,
                                            saving = state.savingIp == device.ip,
                                            handlers = DeviceRowHandlers(
                                                onSetName = { name -> viewModel.setName(device.ip, name) },
                                                onRemove = { viewModel.setName(device.ip, "") },
                                                onSetProfile = { profile -> viewModel.setProfile(device.ip, profile) },
                                                onSetKind = { kind -> viewModel.setKind(device.ip, kind) },
                                            ),
                                        )
                                    }
                                }
                                if (state.tracking == "manual" && state.seen.isNotEmpty()) {
                                    item {
                                        Text(
                                            text = "SEEN ON THIS LAN",
                                            style = MaterialTheme.typography.labelSmall.copy(
                                                fontWeight = FontWeight.Bold,
                                                letterSpacing = 0.8.sp,
                                            ),
                                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                                            modifier = Modifier.padding(horizontal = 12.dp, vertical = 4.dp),
                                        )
                                    }
                                    items(state.seen, key = { "seen-${it.ip}" }) { device ->
                                        SeenDeviceRow(
                                            device = device,
                                            approximate = state.approximate,
                                            unavailable = state.unavailable,
                                            saving = state.savingIp == device.ip,
                                            onAdd = { viewModel.setName(device.ip, "Device ${device.ip}") },
                                        )
                                    }
                                }
                            }
                        }
                    }

                }

                Box(
                    modifier = Modifier
                        .align(Alignment.BottomCenter)
                        .padding(bottom = 8.dp),
                ) {
                    PanelSnackbarHost(hostState = snackbar)
                }
            }
        }
    }

    if (showAddDialog) {
        AddDeviceDialog(
            saving = state.savingIp != null,
            onAdd = { ip, name ->
                viewModel.setName(ip, name)
                showAddDialog = false
            },
            onDismiss = { showAddDialog = false },
        )
    }
}

@Composable
private fun DevicePopupHeader(
    name: String,
    found: Int,
    canAdd: Boolean,
    onAdd: () -> Unit,
    onDismiss: () -> Unit,
) {
    val colors = DigitDnsTheme.colors
    val accent = colors.info
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .padding(horizontal = 12.dp, vertical = 8.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Box(
            modifier = Modifier
                .size(38.dp)
                .clip(RoundedCornerShape(10.dp))
                .background(accent.copy(alpha = 0.16f))
                .border(1.dp, accent.copy(alpha = 0.4f), RoundedCornerShape(10.dp)),
            contentAlignment = Alignment.Center,
        ) {
            Icon(Icons.Filled.Monitor, contentDescription = null, tint = accent, modifier = Modifier.size(20.dp))
        }
        Spacer(Modifier.width(10.dp))
        Column(modifier = Modifier.weight(1f)) {
            Text(
                text = "LAN Devices",
                style = MaterialTheme.typography.titleMedium,
                color = MaterialTheme.colorScheme.onSurface,
                maxLines = 1,
            )
            Text(
                text = if (found > 0) "$name · $found found" else name,
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
            )
        }
        if (canAdd) {
            // Plain header action, the same treatment as the other DigitDNS add
            // actions (Policies, Groups, upstream entries): no custom container,
            // just the primary-tinted plus glyph.
            IconButton(onClick = onAdd, modifier = Modifier.size(36.dp)) {
                Icon(
                    Icons.Filled.Add,
                    contentDescription = "Add LAN device",
                    tint = MaterialTheme.colorScheme.primary,
                    modifier = Modifier.size(20.dp),
                )
            }
            Spacer(Modifier.width(2.dp))
        }
        IconButton(onClick = onDismiss, modifier = Modifier.size(40.dp)) {
            Icon(Icons.Filled.Close, contentDescription = "Close LAN devices")
        }
    }
}

@Composable
private fun EmptyDeviceNotice(text: String) {
    Text(
        text = text,
        style = MaterialTheme.typography.bodySmall,
        color = MaterialTheme.colorScheme.onSurfaceVariant,
        modifier = Modifier
            .fillMaxWidth()
            .padding(horizontal = 12.dp, vertical = 4.dp)
            .clip(RoundedCornerShape(10.dp))
            .background(DigitDnsTheme.colors.bgTile.copy(alpha = 0.5f))
            .border(1.dp, DigitDnsTheme.colors.borderColor, RoundedCornerShape(10.dp))
            .padding(12.dp),
    )
}

private data class DeviceRowHandlers(
    val onSetName: (String) -> Unit,
    val onRemove: () -> Unit,
    val onSetProfile: (String) -> Unit,
    val onSetKind: (String) -> Unit,
)

@Suppress("LongMethod")
@Composable
private fun DeviceRow(
    device: ClientDeviceDto,
    profiles: List<FilterProfileDto>,
    approximate: Boolean,
    unavailable: Boolean,
    saving: Boolean,
    handlers: DeviceRowHandlers,
) {
    val onSetName = handlers.onSetName
    val onRemove = handlers.onRemove
    val onSetProfile = handlers.onSetProfile
    val onSetKind = handlers.onSetKind
    val colors = DigitDnsTheme.colors
    val named = device.name.isNotBlank()
    // Keyed on the address alone: a pictogram or profile save replaces the
    // device object without changing the name, and keying the draft on
    // device.name/editing reinitialised it mid-edit. The effect syncs from the
    // server only when the name actually changes outside an edit.
    var editing by remember(device.ip) { mutableStateOf(false) }
    var draft by remember(device.ip) { mutableStateOf(device.name) }
    LaunchedEffect(device.name, editing) {
        if (!editing) draft = device.name
    }
    var kindMenu by remember(device.ip) { mutableStateOf(false) }
    val kindOptions = deviceIconOptions()
    val kindVisual = deviceIconOption(kindOptions, device.kind, fallback = "pc")

    SwipeToDeleteRow(
        onDelete = onRemove,
        confirmTitle = "Remove ${device.name.ifBlank { device.ip }}?",
        confirmText = "The device is removed from this LAN roster. If it is still visible in DNS queries it can be added again.",
        confirmLabel = "Remove",
        threshold = 0.6f,
    ) {
        PanelCard(
            modifier = Modifier
                .fillMaxWidth()
                .padding(horizontal = 12.dp, vertical = 3.dp)
                .heightIn(min = PanelRowDefaults.height),
            verticalPadding = 5.dp,
            contentPadding = 8.dp,
            contentAlignment = Alignment.CenterStart,
        ) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                // The device glyph doubles as the type picker, mirroring the web
                // card: the shape in the row is the thing the operator changes.
                Box {
                    IconButton(
                        onClick = { kindMenu = true },
                        enabled = !saving,
                        modifier = Modifier.size(28.dp),
                    ) {
                        Icon(
                            kindVisual.icon,
                            contentDescription = "Device type: ${kindVisual.label}",
                            tint = if (saving) MaterialTheme.colorScheme.onSurfaceVariant else kindVisual.tone,
                            modifier = Modifier.size(18.dp),
                        )
                    }
                    DigitDnsDropdownMenu(
                        expanded = kindMenu,
                        onDismissRequest = { kindMenu = false },
                        modifier = Modifier.widthIn(max = 300.dp),
                    ) {
                        kindOptions.filterNot { it.key == "user" }.forEach { option ->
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
                                    if (option.key == kindVisual.key) {
                                        Icon(
                                            Icons.Filled.CheckCircle,
                                            contentDescription = null,
                                            tint = colors.success,
                                            modifier = Modifier.size(18.dp),
                                        )
                                    }
                                },
                                onClick = {
                                    kindMenu = false
                                    if (option.key != kindVisual.key) onSetKind(option.key)
                                },
                            )
                        }
                    }
                }
                Spacer(Modifier.width(6.dp))
                Column(
                    modifier = Modifier.weight(1f),
                    verticalArrangement = Arrangement.spacedBy(1.dp),
                ) {
                    if (named && !editing) {
                        Text(
                            text = device.name,
                            style = MaterialTheme.typography.bodyMedium,
                            fontWeight = FontWeight.SemiBold,
                            color = MaterialTheme.colorScheme.onSurface,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                        )
                    } else {
                        OutlinedTextField(
                            value = draft,
                            onValueChange = { draft = it },
                            singleLine = true,
                            placeholder = { Text("Add friendly name", style = MaterialTheme.typography.bodySmall) },
                            textStyle = MaterialTheme.typography.bodySmall,
                            modifier = Modifier.fillMaxWidth(),
                        )
                    }
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(
                            text = device.ip,
                            style = MaterialTheme.typography.bodySmall.copy(fontFamily = PanelMono),
                            color = colors.info,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                        )
                        Text(
                            text = " · ${deviceQueryLabel(device, approximate, unavailable)}",
                            style = MaterialTheme.typography.bodySmall.copy(fontFamily = PanelMono),
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                        )
                    }
                    // The filtering picker belongs to the device itself, not to a
                    // floating side column: keeping it inline under the address
                    // (label on the left, control filling the rest of the row)
                    // makes the row read as one block on a narrow card.
                    if (profiles.isNotEmpty()) {
                        Row(
                            modifier = Modifier.fillMaxWidth(),
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(8.dp),
                        ) {
                            Text(
                                text = "Filtering Profile",
                                style = MaterialTheme.typography.labelSmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                                maxLines = 1,
                            )
                            DeviceProfilePicker(
                                profileId = device.profile,
                                profiles = profiles,
                                enabled = !saving,
                                onSelect = onSetProfile,
                            )
                        }
                    }
                }
                if (named && !editing) {
                    IconButton(onClick = { draft = device.name; editing = true }, modifier = Modifier.size(32.dp)) {
                        Icon(
                            Icons.Filled.Edit,
                            contentDescription = "Rename device",
                            tint = MaterialTheme.colorScheme.onSurfaceVariant,
                            modifier = Modifier.size(16.dp),
                        )
                    }
                } else {
                    IconButton(
                        onClick = {
                            onSetName(draft.trim())
                            editing = false
                        },
                        enabled = !saving,
                        modifier = Modifier.size(32.dp),
                    ) {
                        Icon(
                            Icons.Filled.Check,
                            contentDescription = "Save device name",
                            tint = colors.success,
                            modifier = Modifier.size(16.dp),
                        )
                    }
                    if (editing) {
                        IconButton(
                            onClick = {
                                draft = device.name
                                editing = false
                            },
                            modifier = Modifier.size(32.dp),
                        ) {
                            Icon(
                                Icons.Filled.Close,
                                contentDescription = "Cancel rename",
                                tint = MaterialTheme.colorScheme.onSurfaceVariant,
                                modifier = Modifier.size(16.dp),
                            )
                        }
                    }
                }
            }
        }
    }
}

private data class DeviceProfileVisual(
    val label: String,
    val icon: ImageVector,
    val tone: Color,
    val inherited: Boolean,
)

@Composable
private fun deviceProfileVisual(profileId: String, profiles: List<FilterProfileDto>): DeviceProfileVisual {
    val colors = DigitDnsTheme.colors
    val inherited = profileId.isBlank()
    // Same palette the web card uses: inherit blue, default cyan, no-filtering
    // amber, custom profile purple. The trigger and the menu both read these.
    val tone = when {
        inherited -> colors.deviceBlue
        profileId == "none" -> colors.warning
        profileId == "default" -> colors.deviceCyan
        else -> colors.purple
    }
    val icon = when {
        inherited -> Icons.Filled.Person
        profileId == "none" -> Icons.Filled.Block
        profileId == "default" -> Icons.Filled.Shield
        else -> Icons.Filled.FilterAlt
    }
    val label = when {
        inherited -> "Inherit"
        profileId == "default" -> "Default"
        profileId == "none" -> "No filtering"
        else -> profiles.firstOrNull { it.id == profileId }?.name ?: "Unavailable"
    }
    return DeviceProfileVisual(label = label, icon = icon, tone = tone, inherited = inherited)
}

@Composable
private fun DeviceProfilePicker(
    profileId: String,
    profiles: List<FilterProfileDto>,
    enabled: Boolean,
    onSelect: (String) -> Unit,
) {
    var expanded by remember { mutableStateOf(false) }
    val colors = DigitDnsTheme.colors
    val visual = deviceProfileVisual(profileId, profiles)
    Box {
        // The compact trigger borrows the Domains selectors' geometry: a hairline
        // border, the same radius, a real chevron and the panel's own dropdown
        // menu. Keeping it compact is deliberate — the LAN row sits on one line
        // and a Material button's default height would stretch the card.
        Row(
            modifier = Modifier
                // Wrap to the widest label the trigger can show, capped so a long
                // custom profile name cannot stretch the row. The menu is a
                // separate, content-sized box, so the trigger does not need to be
                // as wide as every option.
                .widthIn(max = 190.dp)
                .clip(RoundedCornerShape(7.dp))
                .background(if (visual.inherited) colors.bgTile else visual.tone.copy(alpha = 0.12f))
                .border(
                    1.dp,
                    if (visual.inherited) colors.borderColor else visual.tone.copy(alpha = 0.4f),
                    RoundedCornerShape(7.dp),
                )
                .clickable(enabled = enabled) { expanded = true }
                .padding(horizontal = 7.dp, vertical = 3.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Icon(visual.icon, contentDescription = null, tint = visual.tone, modifier = Modifier.size(13.dp))
            Spacer(Modifier.width(4.dp))
            Text(
                text = visual.label,
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurface,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
                modifier = Modifier.weight(1f),
            )
            Spacer(Modifier.width(2.dp))
            Icon(
                Icons.Filled.ArrowDropDown,
                contentDescription = null,
                tint = visual.tone,
                modifier = Modifier.size(16.dp),
            )
        }
        DigitDnsDropdownMenu(
            expanded = expanded,
            onDismissRequest = { expanded = false },
            // No minimum: Material's menu column sizes itself to its widest
            // row, so the popup is as narrow as it can be while still fitting
            // every entry on one line. The cap only stops an unusually long
            // custom profile name from running off a phone screen.
            modifier = Modifier.widthIn(max = 340.dp),
        ) {
            DeviceProfileMenu(
                profileId = profileId,
                visual = visual,
                profiles = profiles,
                onSelect = onSelect,
                onDismiss = { expanded = false },
            )
        }
    }
}

@Composable
private fun DeviceProfileMenu(
    profileId: String,
    visual: DeviceProfileVisual,
    profiles: List<FilterProfileDto>,
    onSelect: (String) -> Unit,
    onDismiss: () -> Unit,
) {
    val colors = DigitDnsTheme.colors
    DeviceProfileOption(
        label = "Inherit account policy",
        icon = Icons.Filled.Person,
        tone = colors.deviceBlue,
        selected = visual.inherited,
    ) {
        onDismiss()
        onSelect("")
    }
    DeviceProfileOption(
        label = "Default (all enabled blocklists)",
        icon = Icons.Filled.Shield,
        tone = colors.deviceCyan,
        selected = profileId == "default",
    ) {
        onDismiss()
        onSelect("default")
    }
    DeviceProfileOption(
        label = "No filtering",
        icon = Icons.Filled.Block,
        tone = colors.warning,
        selected = profileId == "none",
    ) {
        onDismiss()
        onSelect("none")
    }
    val customProfiles = profiles.filterNot { it.builtin }
    if (customProfiles.isNotEmpty()) {
        HorizontalDivider(Modifier.padding(vertical = 4.dp))
        customProfiles.forEach { profile ->
            DeviceProfileOption(
                label = profile.name,
                icon = Icons.Filled.FilterAlt,
                tone = colors.purple,
                selected = profileId == profile.id,
            ) {
                onDismiss()
                onSelect(profile.id)
            }
        }
    }
}

@Composable
private fun DeviceProfileOption(
    label: String,
    icon: ImageVector,
    tone: Color,
    selected: Boolean,
    onClick: () -> Unit,
) {
    DropdownMenuItem(
        text = {
            Text(
                label,
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurface,
            )
        },
        leadingIcon = {
            Icon(
                imageVector = icon,
                contentDescription = null,
                tint = tone,
                modifier = Modifier.size(18.dp),
            )
        },
        trailingIcon = {
            if (selected) {
                Icon(
                    Icons.Filled.CheckCircle,
                    contentDescription = null,
                    tint = DigitDnsTheme.colors.success,
                    modifier = Modifier.size(18.dp),
                )
            }
        },
        onClick = onClick,
    )
}

@Composable
private fun SeenDeviceRow(
    device: ClientDeviceDto,
    approximate: Boolean,
    unavailable: Boolean,
    saving: Boolean,
    onAdd: () -> Unit,
) {
    val colors = DigitDnsTheme.colors
    val seenVisual = deviceIconOption(deviceIconOptions(), device.kind, fallback = "pc")
    PanelCard(
        modifier = Modifier
            .fillMaxWidth()
            .padding(horizontal = 12.dp, vertical = 3.dp)
            .heightIn(min = PanelRowDefaults.height),
        verticalPadding = 5.dp,
        contentPadding = 8.dp,
        contentAlignment = Alignment.CenterStart,
    ) {
        Row(
            modifier = Modifier.fillMaxWidth(),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Icon(
                seenVisual.icon,
                contentDescription = null,
                tint = seenVisual.tone,
                modifier = Modifier.size(16.dp),
            )
            Spacer(Modifier.width(8.dp))
            Column(modifier = Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(1.dp)) {
                Text(
                    text = "Unnamed device",
                    style = MaterialTheme.typography.bodyMedium,
                    fontWeight = FontWeight.SemiBold,
                    maxLines = 1,
                )
                Text(
                    text = "${device.ip} · ${deviceQueryLabel(device, approximate, unavailable)}",
                    style = MaterialTheme.typography.bodySmall.copy(fontFamily = PanelMono),
                    color = colors.info,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
            }
            Text(
                text = "Add",
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.primary,
                modifier = Modifier
                    .clickable(enabled = !saving) { onAdd() }
                    .padding(horizontal = 8.dp, vertical = 6.dp),
            )
        }
    }
}

@Composable
private fun AddDeviceDialog(
    saving: Boolean,
    onAdd: (String, String) -> Unit,
    onDismiss: () -> Unit,
) {
    var ip by remember { mutableStateOf("") }
    var name by remember { mutableStateOf("") }
    var error by remember { mutableStateOf("") }

    PanelDialog(
        onDismissRequest = onDismiss,
        solid = true,
        title = { Text("Add device") },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                OutlinedTextField(
                    value = ip,
                    onValueChange = { ip = it; error = "" },
                    label = { Text("IP address or CIDR") },
                    placeholder = { Text("192.168.2.19 or 192.168.2.0/24") },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                )
                OutlinedTextField(
                    value = name,
                    onValueChange = { name = it; error = "" },
                    label = { Text("Friendly name") },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                )
                if (error.isNotBlank()) {
                    Text(
                        error,
                        style = MaterialTheme.typography.bodySmall,
                        color = DigitDnsTheme.colors.danger,
                    )
                }
            }
        },
        confirmButton = {
            TextButton(
                onClick = {
                    if (ip.isBlank() || name.isBlank()) {
                        error = "Enter both a device IP and a friendly name."
                    } else {
                        onAdd(ip.trim(), name.trim())
                    }
                },
                enabled = !saving,
            ) { Text("Add device") }
        },
        dismissButton = {
            TextButton(onClick = onDismiss) { Text("Cancel") }
        },
    )
}

private fun deviceQueryLabel(
    device: ClientDeviceDto,
    approximate: Boolean,
    unavailable: Boolean,
): String {
    if (unavailable) return "— queries"
    val count = formatCount(device.queries)
    return "${if (approximate) "~" else ""}$count queries"
}

/** The key the LAN-device popup's view model is stored under. */
const val DEVICES_VIEWMODEL_KEY = "client-devices"
