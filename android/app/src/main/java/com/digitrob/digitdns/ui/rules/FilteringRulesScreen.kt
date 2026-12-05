@file:Suppress("TooManyFunctions", "LongMethod")

package com.digitrob.digitdns.ui.rules

import android.net.Uri
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.PaddingValues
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
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.Block
import androidx.compose.material.icons.filled.CheckCircle
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.Delete
import androidx.compose.material.icons.filled.Edit
import androidx.compose.material.icons.filled.FilterAlt
import androidx.compose.material.icons.filled.Layers
import androidx.compose.material.icons.filled.Monitor
import androidx.compose.material.icons.filled.People
import androidx.compose.material.icons.filled.Shield
import androidx.compose.material.icons.filled.Search
import androidx.compose.material.icons.filled.Upload
import androidx.compose.material3.Button
import androidx.compose.material3.Checkbox
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.HorizontalDivider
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
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.compositeOver
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import androidx.hilt.navigation.compose.hiltViewModel
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import com.digitrob.digitdns.core.network.AllowlistSourceDto
import com.digitrob.digitdns.core.network.FilterListDto
import com.digitrob.digitdns.core.network.FilterPresetDto
import com.digitrob.digitdns.core.network.FilterProfileDto
import com.digitrob.digitdns.ui.components.PanelCard
import com.digitrob.digitdns.ui.components.PanelDialog
import com.digitrob.digitdns.ui.components.PanelRefreshBox
import com.digitrob.digitdns.ui.components.PanelSnackbarHost
import com.digitrob.digitdns.ui.components.PanelSwitch
import com.digitrob.digitdns.ui.components.PanelToggle
import com.digitrob.digitdns.ui.components.SettingsLoadingSkeleton
import com.digitrob.digitdns.ui.components.showPanelToast
import com.digitrob.digitdns.ui.formatCount
import com.digitrob.digitdns.ui.theme.DigitDnsTheme
import com.digitrob.digitdns.ui.theme.PanelMono
import kotlinx.coroutines.launch

/** Settings → DNS policy → Filtering Rules. */
@Composable
fun FilteringRulesScreen(viewModel: FilteringRulesViewModel = hiltViewModel()) {
    val state by viewModel.state.collectAsStateWithLifecycle()
    val snackbar = remember { SnackbarHostState() }

    // Assignment counts live on other screens; refresh whenever this page is
    // entered so returning from a user/device edit shows the new totals.
    LaunchedEffect(Unit) { viewModel.load() }

    LaunchedEffect(state.message) {
        val message = state.message ?: return@LaunchedEffect
        snackbar.showPanelToast(message)
        viewModel.dismissMessage()
    }

    Box(modifier = Modifier.fillMaxSize()) {
        if (state.isLoading && state.profiles.isEmpty()) {
            SettingsLoadingSkeleton(cards = 3)
        } else {
            PanelRefreshBox(
                isRefreshing = state.isLoading && state.profiles.isNotEmpty(),
                onRefresh = viewModel::load,
                modifier = Modifier.fillMaxSize(),
            ) {
                LazyColumn(
                    modifier = Modifier.fillMaxSize(),
                    contentPadding = PaddingValues(10.dp),
                    verticalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    item { ProfilesIntroCard(state) }
                    state.error?.let { error ->
                        item {
                            Text(
                                error,
                                color = DigitDnsTheme.colors.danger,
                                style = MaterialTheme.typography.bodySmall,
                                modifier = Modifier.padding(horizontal = 4.dp),
                            )
                        }
                    }
                    items(state.profiles, key = { it.id }) { profile ->
                        ProfileRow(
                            profile = profile,
                            onEdit = { viewModel.openEdit(profile) },
                            onDelete = { viewModel.requestDelete(profile) },
                        )
                    }
                }
            }
        }
        PanelSnackbarHost(snackbar)
    }

    val draft = state.draft
    if (state.editorOpen && draft != null) {
        FilteringProfileEditor(
            state = state,
            draft = draft,
            viewModel = viewModel,
        )
    }

    state.deleteTarget?.let { target ->
        PanelDialog(
            onDismissRequest = viewModel::cancelDelete,
            title = { Text("Delete ${target.name}?") },
            text = {
                Text(
                    "Assigned users and devices will fall back to the Default profile. " +
                        "This cannot be undone.",
                )
            },
            confirmButton = {
                TextButton(onClick = viewModel::confirmDelete) {
                    Text("Delete", color = DigitDnsTheme.colors.danger)
                }
            },
            dismissButton = { TextButton(onClick = viewModel::cancelDelete) { Text("Cancel") } },
        )
    }

    state.listDeleteTarget?.let { target ->
        PanelDialog(
            onDismissRequest = viewModel::cancelDeleteList,
            title = { Text("Delete ${target.name}?") },
            text = { Text("Remove this blocklist and its downloaded rules from every profile?") },
            confirmButton = {
                TextButton(onClick = viewModel::confirmDeleteList) {
                    Text("Delete", color = DigitDnsTheme.colors.danger)
                }
            },
            dismissButton = { TextButton(onClick = viewModel::cancelDeleteList) { Text("Cancel") } },
        )
    }
}

@Composable
private fun ProfilesIntroCard(state: FilteringRulesUiState) {
    val builtins = state.profiles.count { it.builtin }
    val custom = state.profiles.size - builtins
    PanelCard(modifier = Modifier.fillMaxWidth(), contentPadding = 12.dp) {
        Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
            Text(
                "Filtering profiles",
                style = MaterialTheme.typography.titleMedium,
                fontWeight = FontWeight.SemiBold,
            )
            Text(
                "Named blocklist and allowlist policies assigned to users or LAN devices.",
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            Text(
                "$custom custom · $builtins built-in",
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
    }
}

private data class ProfileVisual(
    val icon: ImageVector,
    val tint: Color,
    val muted: Boolean,
)

@Composable
private fun profileVisual(profile: FilterProfileDto): ProfileVisual {
    val colors = DigitDnsTheme.colors
    val neutral = MaterialTheme.colorScheme.onSurfaceVariant
    val muted = !profile.enabled || profile.id == "none"
    val icon = when {
        muted -> Icons.Filled.Block
        profile.allowOnly -> Icons.Filled.CheckCircle
        profile.builtin -> Icons.Filled.Shield
        else -> Icons.Filled.FilterAlt
    }
    val tint = when {
        muted -> neutral
        profile.allowOnly -> colors.warning
        else -> colors.info
    }
    return ProfileVisual(icon, tint, muted)
}

private fun profileSummary(profile: FilterProfileDto): String = profile.description.ifBlank {
    when {
        profile.allowOnly -> "Allowlist only — all other domains blocked"
        profile.allLists -> "All enabled blocklists"
        profile.listNames.isNotEmpty() -> profile.listNames.joinToString(", ")
        else -> "No blocklists"
    }
}

private fun profileListLabel(profile: FilterProfileDto): String = when {
    profile.allowOnly -> "Blocklists off"
    profile.allLists -> "All lists"
    profile.listNames.isNotEmpty() ->
        "${profile.listNames.size} list${if (profile.listNames.size == 1) "" else "s"}"
    else -> "No lists"
}

@Composable
private fun ProfileRow(
    profile: FilterProfileDto,
    onEdit: () -> Unit,
    onDelete: () -> Unit,
) {
    val colors = DigitDnsTheme.colors
    val neutral = MaterialTheme.colorScheme.onSurfaceVariant
    val visual = profileVisual(profile)
    PanelCard(
        modifier = Modifier.fillMaxWidth(),
        contentPadding = 12.dp,
        accent = if (profile.allowOnly) colors.warning else null,
    ) {
        Row(
            horizontalArrangement = Arrangement.spacedBy(10.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            ProfileIconTile(icon = visual.icon, tint = visual.tint, muted = visual.muted)
            Column(
                modifier = Modifier.weight(1f),
                verticalArrangement = Arrangement.spacedBy(4.dp),
            ) {
                ProfileHeading(profile = profile, neutral = neutral)
                Text(
                    profileSummary(profile),
                    style = MaterialTheme.typography.bodySmall,
                    color = neutral,
                    maxLines = 2,
                    overflow = TextOverflow.Ellipsis,
                )
                ProfileMetaChips(profile = profile, neutral = neutral)
            }
            if (!profile.builtin) ProfileActions(profile = profile, onEdit = onEdit, onDelete = onDelete)
        }
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun ProfileHeading(profile: FilterProfileDto, neutral: Color) {
    val colors = DigitDnsTheme.colors
    FlowRow(
        horizontalArrangement = Arrangement.spacedBy(6.dp),
        verticalArrangement = Arrangement.spacedBy(2.dp),
    ) {
        Text(
            profile.name,
            style = MaterialTheme.typography.titleSmall,
            fontWeight = FontWeight.SemiBold,
            maxLines = 1,
            overflow = TextOverflow.Ellipsis,
        )
        if (profile.allowOnly) ProfileBadge("ALLOWLIST ONLY", colors.warning)
        if (profile.builtin) ProfileBadge("BUILT-IN", neutral)
        if (!profile.enabled) ProfileBadge("DISABLED", neutral)
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun ProfileMetaChips(profile: FilterProfileDto, neutral: Color) {
    val colors = DigitDnsTheme.colors
    FlowRow(
        horizontalArrangement = Arrangement.spacedBy(6.dp),
        verticalArrangement = Arrangement.spacedBy(3.dp),
    ) {
        ProfileMetaChip(
            icon = Icons.Filled.Layers,
            text = profileListLabel(profile),
            tone = if (profile.allowOnly) colors.warning else neutral,
        )
        if (profile.assignedUsers > 0) {
            ProfileMetaChip(
                icon = Icons.Filled.People,
                text = "${formatCount(profile.assignedUsers)} user" +
                    if (profile.assignedUsers == 1) "" else "s",
            )
        }
        if (profile.assignedDevices > 0) {
            ProfileMetaChip(
                icon = Icons.Filled.Monitor,
                text = "${formatCount(profile.assignedDevices)} device" +
                    if (profile.assignedDevices == 1) "" else "s",
            )
        }
        if (profile.assignedUsers == 0 && profile.assignedDevices == 0) {
            ProfileMetaChip(
                icon = Icons.Filled.People,
                text = "Unassigned",
                tone = neutral.copy(alpha = 0.75f),
            )
        }
    }
}

@Composable
private fun ProfileActions(profile: FilterProfileDto, onEdit: () -> Unit, onDelete: () -> Unit) {
    val colors = DigitDnsTheme.colors
    Row(horizontalArrangement = Arrangement.spacedBy(2.dp)) {
        IconButton(onClick = onEdit, modifier = Modifier.size(36.dp)) {
            Icon(Icons.Filled.Edit, contentDescription = "Edit ${profile.name}")
        }
        IconButton(onClick = onDelete, modifier = Modifier.size(36.dp)) {
            Icon(
                Icons.Filled.Delete,
                contentDescription = "Delete ${profile.name}",
                tint = colors.danger,
            )
        }
    }
}

@Composable
private fun ProfileIconTile(icon: ImageVector, tint: Color, muted: Boolean) {
    val colors = DigitDnsTheme.colors
    Box(
        modifier = Modifier
            .size(38.dp)
            .clip(RoundedCornerShape(10.dp))
            .background(if (muted) colors.bgTile.copy(alpha = 0.55f) else tint.copy(alpha = 0.14f))
            .border(
                1.dp,
                if (muted) colors.borderColor else tint.copy(alpha = 0.4f),
                RoundedCornerShape(10.dp),
            ),
        contentAlignment = Alignment.Center,
    ) {
        Icon(icon, contentDescription = null, tint = tint, modifier = Modifier.size(20.dp))
    }
}

@Composable
private fun ProfileMetaChip(
    icon: ImageVector,
    text: String,
    tone: Color? = null,
) {
    val colors = DigitDnsTheme.colors
    val resolvedTone = tone ?: MaterialTheme.colorScheme.onSurfaceVariant
    Row(
        modifier = Modifier
            .clip(RoundedCornerShape(999.dp))
            .background(colors.bgTile)
            .border(1.dp, colors.borderColor, RoundedCornerShape(999.dp))
            .padding(horizontal = 6.dp, vertical = 2.dp),
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(3.dp),
    ) {
        Icon(icon, contentDescription = null, tint = resolvedTone, modifier = Modifier.size(12.dp))
        Text(
            text,
            style = MaterialTheme.typography.labelSmall,
            color = resolvedTone,
            maxLines = 1,
        )
    }
}

@Composable
private fun ProfileBadge(text: String, color: Color) {
    Text(
        text,
        style = MaterialTheme.typography.labelSmall.copy(fontWeight = FontWeight.Bold),
        color = color,
        maxLines = 1,
        modifier = Modifier
            .background(color.copy(alpha = 0.14f), RoundedCornerShape(999.dp))
            .padding(horizontal = 6.dp, vertical = 2.dp),
    )
}

@Composable
private fun FilteringProfileEditor(
    state: FilteringRulesUiState,
    draft: FilteringProfileDraft,
    viewModel: FilteringRulesViewModel,
) {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val colors = DigitDnsTheme.colors
    var showAddBlocklist by remember { mutableStateOf(false) }
    val allowlistPicker = rememberLauncherForActivityResult(ActivityResultContracts.OpenDocument()) { uri: Uri? ->
        if (uri == null) return@rememberLauncherForActivityResult
        scope.launch {
            val picked = readListFile(context, uri)
            if (picked == null) {
                viewModel.setEditorError("Could not read that file. Choose a text file up to 16 MB.")
            } else {
                viewModel.importAllowlist(picked.first, picked.second)
            }
        }
    }
    val blocklistPicker = rememberLauncherForActivityResult(ActivityResultContracts.OpenDocument()) { uri: Uri? ->
        if (uri == null) return@rememberLauncherForActivityResult
        scope.launch {
            val picked = readListFile(context, uri)
            if (picked == null) {
                viewModel.setEditorError("Could not read that file. Choose a text file up to 16 MB.")
            } else {
                viewModel.addCustomList(picked.first.substringBeforeLast('.'), "", picked.second)
            }
        }
    }

    Dialog(
        onDismissRequest = viewModel::closeEditor,
        properties = DialogProperties(usePlatformDefaultWidth = false),
    ) {
        Surface(
            modifier = Modifier
                .fillMaxWidth(0.96f)
                .fillMaxHeight(0.92f)
                .navigationBarsPadding()
                .imePadding(),
            shape = RoundedCornerShape(12.dp),
            color = colors.bgCard.compositeOver(colors.bgMain),
            contentColor = MaterialTheme.colorScheme.onSurfaceVariant,
        ) {
            Column(modifier = Modifier.fillMaxSize().padding(4.dp)) {
                EditorHeader(
                    title = if (draft.id.isBlank()) "New filtering profile" else "Edit ${draft.name}",
                    onClose = viewModel::closeEditor,
                )
                HorizontalDivider(color = colors.borderColor)
                LazyColumn(
                    modifier = Modifier.weight(1f).fillMaxWidth(),
                    contentPadding = PaddingValues(12.dp),
                    verticalArrangement = Arrangement.spacedBy(10.dp),
                ) {
                    item { ProfileDetailsCard(draft, viewModel) }
                    state.editorError?.let { error ->
                        item {
                            Text(
                                error,
                                color = colors.danger,
                                style = MaterialTheme.typography.bodySmall,
                                modifier = Modifier.padding(horizontal = 2.dp),
                            )
                        }
                    }
                    item {
                        BlocklistsSection(
                            state = state,
                            draft = draft,
                            viewModel = viewModel,
                            onAddUrl = { showAddBlocklist = true },
                            onUpload = {
                                blocklistPicker.launch(arrayOf("text/*", "application/octet-stream"))
                            },
                        )
                    }
                    item {
                        PresetsSection(
                            state = state,
                            draft = draft,
                            enabled = !draft.allowOnly,
                            viewModel = viewModel,
                        )
                    }
                    item {
                        AllowlistSection(
                            draft = draft,
                            viewModel = viewModel,
                            chooseFile = {
                                allowlistPicker.launch(arrayOf("text/*", "application/octet-stream"))
                            },
                        )
                    }
                    item { ModeSection(draft = draft, viewModel = viewModel) }
                }
                HorizontalDivider(color = colors.borderColor)
                EditorFooter(state = state, draft = draft, viewModel = viewModel)
            }
        }
    }

    if (showAddBlocklist) {
        AddBlocklistDialog(
            adding = state.addingList,
            onDismiss = { showAddBlocklist = false },
            onAdd = { name, url ->
                viewModel.addCustomList(name, url, "")
                showAddBlocklist = false
            },
        )
    }
}

@Composable
private fun EditorHeader(title: String, onClose: () -> Unit) {
    Row(
        modifier = Modifier.fillMaxWidth().padding(start = 12.dp, end = 4.dp, top = 6.dp, bottom = 6.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        EditorIconTile(
            icon = Icons.Filled.FilterAlt,
            tint = DigitDnsTheme.colors.info,
            size = 32.dp,
        )
        Spacer(Modifier.width(8.dp))
        Column(modifier = Modifier.weight(1f)) {
            Text(
                title,
                style = MaterialTheme.typography.titleMedium,
                fontWeight = FontWeight.SemiBold,
                color = MaterialTheme.colorScheme.onSurface,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
            )
            Text(
                "Policy details, blocklists and allowlist",
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
        IconButton(onClick = onClose, modifier = Modifier.size(40.dp)) {
            Icon(Icons.Filled.Close, contentDescription = "Close filtering profile")
        }
    }
}

@Composable
private fun EditorFooter(
    state: FilteringRulesUiState,
    draft: FilteringProfileDraft,
    viewModel: FilteringRulesViewModel,
) {
    val colors = DigitDnsTheme.colors
    Row(
        modifier = Modifier.fillMaxWidth().padding(horizontal = 12.dp, vertical = 10.dp),
        horizontalArrangement = Arrangement.End,
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Text(
            if (draft.allowOnly) "Allowlist only" else
                "${customListCount(draft, state.lists) + presetListCount(draft, state.lists)} blocklists",
            style = MaterialTheme.typography.labelSmall.copy(fontFamily = PanelMono),
            color = if (draft.allowOnly) colors.warning else MaterialTheme.colorScheme.onSurfaceVariant,
            modifier = Modifier.weight(1f),
        )
        OutlinedButton(onClick = viewModel::closeEditor, enabled = !state.saving) {
            Text("Cancel")
        }
        Spacer(Modifier.width(8.dp))
        Button(onClick = viewModel::save, enabled = !state.saving) {
            if (state.saving) {
                CircularProgressIndicator(
                    modifier = Modifier.size(16.dp),
                    strokeWidth = 2.dp,
                    color = MaterialTheme.colorScheme.onPrimary,
                )
                Spacer(Modifier.width(6.dp))
            }
            Text("Save profile")
        }
    }
}

@Composable
private fun ProfileDetailsCard(draft: FilteringProfileDraft, viewModel: FilteringRulesViewModel) {
    val colors = DigitDnsTheme.colors
    PanelCard(modifier = Modifier.fillMaxWidth(), contentPadding = 12.dp) {
        Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
            EditorSectionHeader(
                icon = Icons.Filled.Edit,
                tone = colors.info,
                title = "Profile details",
                hint = "The name and note shown wherever this profile is used.",
            )
            OutlinedTextField(
                value = draft.name,
                onValueChange = viewModel::setName,
                label = { Text("Profile name") },
                singleLine = true,
                modifier = Modifier.fillMaxWidth(),
            )
            OutlinedTextField(
                value = draft.description,
                onValueChange = viewModel::setDescription,
                label = { Text("Description") },
                singleLine = true,
                modifier = Modifier.fillMaxWidth(),
            )
            PanelSwitch(
                label = "Enabled",
                checked = draft.enabled,
                onCheckedChange = viewModel::setEnabled,
                supporting = "Disabled profiles stay assigned but apply no policy.",
            )
        }
    }
}

@Composable
private fun BlocklistsSection(
    state: FilteringRulesUiState,
    draft: FilteringProfileDraft,
    viewModel: FilteringRulesViewModel,
    onAddUrl: () -> Unit,
    onUpload: () -> Unit,
) {
    val colors = DigitDnsTheme.colors
    val custom = state.lists.filter { it.presetId.isBlank() }
    val active = if (draft.allowOnly) 0 else customListCount(draft, state.lists)
    val canEdit = !draft.allowOnly
    PanelCard(modifier = Modifier.fillMaxWidth(), contentPadding = 12.dp) {
        Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
            EditorSectionHeader(
                icon = Icons.Filled.Layers,
                tone = colors.info,
                title = "Custom blocklists",
                hint = "Uploaded and URL lists for this profile.",
                active = active,
                ignored = draft.allowOnly,
            )
            if (custom.isEmpty()) {
                EditorEmptyState(
                    icon = Icons.Filled.Layers,
                    text = "No custom blocklists installed yet.",
                )
            }
            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .heightIn(max = 212.dp)
                    .verticalScroll(rememberScrollState()),
                verticalArrangement = Arrangement.spacedBy(6.dp),
            ) {
                custom.forEach { list ->
                    FilterListRow(
                        list = list,
                        checked = list.id in draft.selectedListIds,
                        enabled = !draft.allowOnly,
                        onCheckedChange = { viewModel.toggleList(list, it) },
                        onDelete = { viewModel.requestDeleteList(list) },
                    )
                }
                draft.pendingBlocklists.forEach { item ->
                    PendingBlocklistRow(
                        item = item,
                        onDelete = { viewModel.removePendingBlocklist(item.key) },
                    )
                }
            }
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                OutlinedButton(
                    onClick = onAddUrl,
                    enabled = canEdit,
                    modifier = Modifier.weight(1f),
                ) {
                    Icon(Icons.Filled.Add, contentDescription = null, modifier = Modifier.size(16.dp))
                    Spacer(Modifier.width(6.dp))
                    Text("Add URL")
                }
                OutlinedButton(
                    onClick = onUpload,
                    enabled = canEdit,
                    modifier = Modifier.weight(1f),
                ) {
                    Icon(Icons.Filled.Upload, contentDescription = null, modifier = Modifier.size(16.dp))
                    Spacer(Modifier.width(6.dp))
                    Text("Upload")
                }
            }
            Text(
                "New blocklists appear here until the profile is saved. Each row shows its downloaded domain count.",
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
    }
}

@Composable
private fun FilterListRow(
    list: FilterListDto,
    checked: Boolean,
    enabled: Boolean,
    onCheckedChange: (Boolean) -> Unit,
    onDelete: () -> Unit,
) {
    val colors = DigitDnsTheme.colors
    PanelCard(
        modifier = Modifier.fillMaxWidth(),
        contentPadding = 8.dp,
        accent = if (checked) colors.info else null,
    ) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            Checkbox(
                checked = checked,
                onCheckedChange = onCheckedChange,
                enabled = enabled,
                colors = androidx.compose.material3.CheckboxDefaults.colors(
                    checkedColor = colors.success,
                ),
            )
            Spacer(Modifier.width(4.dp))
            Column(modifier = Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(2.dp)) {
                Text(
                    list.name,
                    style = MaterialTheme.typography.titleSmall,
                    fontWeight = FontWeight.SemiBold,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
                Text(
                    "${formatCount(list.domainCount)} domains · ${list.url.ifBlank { "Uploaded file" }}",
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
            }
            IconButton(onClick = onDelete, modifier = Modifier.size(34.dp)) {
                Icon(
                    Icons.Filled.Delete,
                    contentDescription = "Delete ${list.name}",
                    tint = colors.danger,
                    modifier = Modifier.size(17.dp),
                )
            }
        }
    }
}

@Composable
private fun PresetsSection(
    state: FilteringRulesUiState,
    draft: FilteringProfileDraft,
    enabled: Boolean,
    viewModel: FilteringRulesViewModel,
) {
    val colors = DigitDnsTheme.colors
    var search by remember { mutableStateOf("") }
    val query = search.trim().lowercase()
    val presets = state.presets.filter { preset ->
        query.isEmpty() || preset.name.lowercase().contains(query) ||
            preset.description.lowercase().contains(query)
    }
    val active = if (draft.allowOnly) 0 else presetListCount(draft, state.lists)
    PanelCard(modifier = Modifier.fillMaxWidth(), contentPadding = 12.dp) {
        Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
            EditorSectionHeader(
                icon = Icons.Filled.Search,
                tone = colors.info,
                title = "Blocklist presets",
                hint = "Curated lists; uninstalled presets download on Save.",
                active = active,
                ignored = draft.allowOnly,
            )
            OutlinedTextField(
                value = search,
                onValueChange = { search = it },
                label = { Text("Search presets") },
                leadingIcon = { Icon(Icons.Filled.Search, contentDescription = null) },
                singleLine = true,
                modifier = Modifier.fillMaxWidth(),
            )
            if (presets.isEmpty()) {
                EditorEmptyState(
                    icon = Icons.Filled.Search,
                    text = if (state.presets.isEmpty()) {
                        "No presets available."
                    } else {
                        "No presets match that search."
                    },
                )
            } else {
                Column(
                    modifier = Modifier
                        .fillMaxWidth()
                        .heightIn(max = 265.dp)
                        .verticalScroll(rememberScrollState()),
                    verticalArrangement = Arrangement.spacedBy(6.dp),
                ) {
                    presets.forEach { preset ->
                        PresetSelectionRow(
                            preset = preset,
                            list = state.lists.firstOrNull {
                                it.presetId == preset.id || (preset.url.isNotBlank() && it.url == preset.url)
                            },
                            selected = isPresetSelected(preset, state.lists, draft),
                            enabled = enabled,
                            onCheckedChange = { viewModel.togglePreset(preset, it) },
                        )
                    }
                }
            }
            Text(
                "Selecting an uninstalled preset downloads it on Save and enables it only for this profile.",
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
    }
}

private fun isPresetSelected(
    preset: FilterPresetDto,
    lists: List<FilterListDto>,
    draft: FilteringProfileDraft,
): Boolean {
    val installed = lists.firstOrNull {
        it.presetId == preset.id || (preset.url.isNotBlank() && it.url == preset.url)
    }
    return if (installed != null) installed.id in draft.selectedListIds else preset.id in draft.presetIds
}

@Composable
private fun PresetSelectionRow(
    preset: FilterPresetDto,
    list: FilterListDto?,
    selected: Boolean,
    enabled: Boolean,
    onCheckedChange: (Boolean) -> Unit,
) {
    val colors = DigitDnsTheme.colors
    PanelCard(
        modifier = Modifier.fillMaxWidth(),
        contentPadding = 8.dp,
        accent = if (selected) colors.info else null,
    ) {
        Row(verticalAlignment = Alignment.Top) {
            Checkbox(
                checked = selected,
                onCheckedChange = onCheckedChange,
                enabled = enabled,
                colors = androidx.compose.material3.CheckboxDefaults.colors(
                    checkedColor = colors.success,
                ),
            )
            Spacer(Modifier.width(4.dp))
            Column(modifier = Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(2.dp)) {
                Text(
                    preset.name,
                    style = MaterialTheme.typography.titleSmall,
                    fontWeight = FontWeight.SemiBold,
                )
                Row(horizontalArrangement = Arrangement.spacedBy(4.dp)) {
                    if (preset.recommended) ListBadge("RECOMMENDED", colors.info)
                    if (list != null) ListBadge("INSTALLED", colors.success)
                    if (selected) ListBadge("SELECTED", colors.info)
                }
                preset.description.takeIf { it.isNotBlank() }?.let {
                    Text(
                        it,
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                        maxLines = 2,
                        overflow = TextOverflow.Ellipsis,
                    )
                }
                val meta = listMetaText(preset, list)
                if (meta.isNotBlank()) {
                    Text(
                        meta,
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
        }
    }
}

private fun listMetaText(preset: FilterPresetDto, list: FilterListDto?): String {
    val parts = mutableListOf<String>()
    if (list != null && list.domainCount > 0) parts += "${formatCount(list.domainCount)} domains"
    else if (preset.license.isNotBlank()) parts += "License: ${preset.license}"
    if (list != null && list.license.isNotBlank()) parts += "License: ${list.license}"
    return parts.joinToString(" · ")
}

@Composable
private fun ListBadge(text: String, color: androidx.compose.ui.graphics.Color) {
    Text(
        text,
        style = MaterialTheme.typography.labelSmall.copy(fontWeight = FontWeight.Medium),
        color = color,
        modifier = Modifier
            .border(1.dp, color.copy(alpha = 0.4f), RoundedCornerShape(999.dp))
            .padding(horizontal = 6.dp, vertical = 1.dp),
    )
}

@Composable
private fun AllowlistSection(
    draft: FilteringProfileDraft,
    viewModel: FilteringRulesViewModel,
    chooseFile: () -> Unit,
) {
    val colors = DigitDnsTheme.colors
    PanelCard(modifier = Modifier.fillMaxWidth(), contentPadding = 12.dp) {
        Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
            EditorSectionHeader(
                icon = Icons.Filled.CheckCircle,
                tone = colors.success,
                title = "Allowlists",
                hint = "Domains that stay reachable in this profile.",
                active = allowlistCount(draft),
            )
            OutlinedTextField(
                value = draft.allowlist,
                onValueChange = viewModel::setAllowlist,
                label = { Text("Manual domains (one per line)") },
                placeholder = { Text("school.example\n*.allowed.example") },
                minLines = 3,
                maxLines = 6,
                modifier = Modifier.fillMaxWidth().heightIn(min = 84.dp),
            )
            OutlinedButton(
                onClick = chooseFile,
                modifier = Modifier.fillMaxWidth(),
            ) {
                Icon(Icons.Filled.Upload, contentDescription = null, modifier = Modifier.size(16.dp))
                Spacer(Modifier.width(6.dp))
                Text("Upload allowlist")
            }
            if (draft.sources.isEmpty() && draft.pendingAllowlists.isEmpty()) {
                EditorEmptyState(
                    icon = Icons.Filled.CheckCircle,
                    text = "No imported allowlists yet. Upload one above or paste domains.",
                )
            } else {
                Column(
                    modifier = Modifier
                        .fillMaxWidth()
                        .heightIn(max = 200.dp)
                        .verticalScroll(rememberScrollState()),
                    verticalArrangement = Arrangement.spacedBy(6.dp),
                ) {
                    draft.sources.forEach { source ->
                        AllowlistSourceRow(
                            source = source,
                            onCheckedChange = { viewModel.setSourceEnabled(source, it) },
                            onDelete = { viewModel.deleteAllowlist(source) },
                        )
                    }
                    draft.pendingAllowlists.forEach { item ->
                        PendingAllowlistRow(
                            item = item,
                            onDelete = { viewModel.removePendingAllowlist(item.key) },
                        )
                    }
                }
            }
        }
    }
}

@Composable
private fun ModeSection(draft: FilteringProfileDraft, viewModel: FilteringRulesViewModel) {
    val colors = DigitDnsTheme.colors
    val tone = if (draft.allowOnly) colors.warning else MaterialTheme.colorScheme.onSurfaceVariant
    PanelCard(
        modifier = Modifier.fillMaxWidth(),
        contentPadding = 12.dp,
        accent = if (draft.allowOnly) colors.warning else null,
    ) {
        Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                EditorIconTile(
                    icon = if (draft.allowOnly) Icons.Filled.CheckCircle else Icons.Filled.Block,
                    tint = tone,
                )
                Spacer(Modifier.width(8.dp))
                Column(modifier = Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(2.dp)) {
                    Text(
                        "Allowlist-only mode",
                        style = MaterialTheme.typography.titleSmall,
                        fontWeight = FontWeight.SemiBold,
                    )
                    Text(
                        "Block every domain not on an enabled allowlist.",
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
                Spacer(Modifier.width(8.dp))
                PanelToggle(
                    checked = draft.allowOnly,
                    onCheckedChange = viewModel::setAllowOnly,
                    modifier = Modifier.semantics { contentDescription = "Allowlist-only mode" },
                )
            }
            if (draft.allowOnly) {
                Text(
                    "Blocklists are ignored; only enabled allowlists apply.",
                    style = MaterialTheme.typography.labelSmall,
                    color = colors.warning,
                )
            }
        }
    }
}

@Composable
private fun AllowlistSourceRow(
    source: AllowlistSourceDto,
    onCheckedChange: (Boolean) -> Unit,
    onDelete: () -> Unit,
) {
    val colors = DigitDnsTheme.colors
    val enabled = !source.disabled
    val tone = if (enabled) colors.success else MaterialTheme.colorScheme.onSurfaceVariant
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .clip(RoundedCornerShape(10.dp))
            .background(colors.bgTile)
            .border(1.dp, colors.borderColor, RoundedCornerShape(10.dp))
            .padding(horizontal = 6.dp, vertical = 4.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Checkbox(
            checked = enabled,
            onCheckedChange = onCheckedChange,
            modifier = Modifier.semantics { contentDescription = "${source.name} allowlist" },
            colors = androidx.compose.material3.CheckboxDefaults.colors(
                checkedColor = colors.success,
            ),
        )
        Spacer(Modifier.width(2.dp))
        EditorIconTile(
            icon = if (enabled) Icons.Filled.CheckCircle else Icons.Filled.Block,
            tint = tone,
            size = 28.dp,
        )
        Spacer(Modifier.width(8.dp))
        Column(modifier = Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(2.dp)) {
            Text(
                source.name,
                style = MaterialTheme.typography.bodyMedium,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
            )
            Text(
                "${formatCount(source.domains.size)} domains",
                style = MaterialTheme.typography.labelSmall.copy(fontFamily = PanelMono),
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
        Spacer(Modifier.width(4.dp))
        ListBadge(if (enabled) "ON" else "OFF", tone)
        IconButton(onClick = onDelete, modifier = Modifier.size(32.dp)) {
            Icon(
                Icons.Filled.Delete,
                contentDescription = "Delete ${source.name}",
                tint = colors.danger,
                modifier = Modifier.size(16.dp),
            )
        }
    }
}

@Composable
private fun PendingBlocklistRow(item: PendingBlocklist, onDelete: () -> Unit) {
    val colors = DigitDnsTheme.colors
    PanelCard(
        modifier = Modifier.fillMaxWidth(),
        contentPadding = 8.dp,
        accent = colors.warning,
    ) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            Icon(Icons.Filled.Upload, contentDescription = null, modifier = Modifier.size(18.dp))
            Spacer(Modifier.width(8.dp))
            Column(modifier = Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(2.dp)) {
                Text(
                    item.name,
                    style = MaterialTheme.typography.titleSmall,
                    fontWeight = FontWeight.SemiBold,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
                Text(
                    if (item.url.isNotBlank()) item.url else "Uploaded file · ${lineCount(item.content)} lines",
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
                ListBadge("PENDING UPLOAD", colors.warning)
            }
            IconButton(onClick = onDelete, modifier = Modifier.size(34.dp)) {
                Icon(
                    Icons.Filled.Delete,
                    contentDescription = "Remove pending ${item.name}",
                    tint = colors.danger,
                    modifier = Modifier.size(17.dp),
                )
            }
        }
    }
}

@Composable
private fun PendingAllowlistRow(item: PendingAllowlist, onDelete: () -> Unit) {
    val colors = DigitDnsTheme.colors
    PanelCard(
        modifier = Modifier.fillMaxWidth(),
        contentPadding = 8.dp,
        accent = colors.warning,
    ) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            Icon(Icons.Filled.Upload, contentDescription = null, modifier = Modifier.size(18.dp))
            Spacer(Modifier.width(8.dp))
            Column(modifier = Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(2.dp)) {
                Text(
                    item.name,
                    style = MaterialTheme.typography.titleSmall,
                    fontWeight = FontWeight.SemiBold,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
                Text(
                    "${lineCount(item.content)} lines · parsed on save",
                    style = MaterialTheme.typography.bodySmall.copy(fontFamily = PanelMono),
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                ListBadge("PENDING UPLOAD", colors.warning)
            }
            IconButton(onClick = onDelete, modifier = Modifier.size(34.dp)) {
                Icon(
                    Icons.Filled.Delete,
                    contentDescription = "Remove pending ${item.name}",
                    tint = colors.danger,
                    modifier = Modifier.size(17.dp),
                )
            }
        }
    }
}

private fun lineCount(content: String): Int = content.lineSequence().count { it.isNotBlank() }

@Composable
private fun EditorIconTile(icon: ImageVector, tint: Color, size: Dp = 30.dp) {
    Box(
        modifier = Modifier
            .size(size)
            .clip(RoundedCornerShape(8.dp))
            .background(tint.copy(alpha = 0.14f))
            .border(1.dp, tint.copy(alpha = 0.35f), RoundedCornerShape(8.dp)),
        contentAlignment = Alignment.Center,
    ) {
        Icon(
            icon,
            contentDescription = null,
            tint = tint,
            modifier = Modifier.size(size * 0.55f),
        )
    }
}

@Composable
private fun EditorSectionHeader(
    icon: ImageVector,
    tone: Color,
    title: String,
    hint: String,
    active: Int? = null,
    ignored: Boolean = false,
) {
    Row(verticalAlignment = Alignment.CenterVertically) {
        EditorIconTile(icon = icon, tint = tone)
        Spacer(Modifier.width(8.dp))
        Column(modifier = Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(1.dp)) {
            Text(
                title,
                style = MaterialTheme.typography.titleSmall,
                fontWeight = FontWeight.SemiBold,
            )
            Text(
                hint,
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                maxLines = 2,
                overflow = TextOverflow.Ellipsis,
            )
        }
        if (active != null) {
            Spacer(Modifier.width(8.dp))
            EditorCountBadge(active = active, ignored = ignored)
        }
    }
}

@Composable
private fun EditorCountBadge(active: Int, ignored: Boolean) {
    val colors = DigitDnsTheme.colors
    val tone = when {
        ignored -> colors.warning
        active > 0 -> colors.info
        else -> MaterialTheme.colorScheme.onSurfaceVariant
    }
    Text(
        "$active active",
        style = MaterialTheme.typography.labelSmall.copy(fontFamily = PanelMono),
        color = tone,
        maxLines = 1,
        modifier = Modifier
            .clip(RoundedCornerShape(999.dp))
            .background(tone.copy(alpha = 0.10f))
            .border(1.dp, tone.copy(alpha = 0.30f), RoundedCornerShape(999.dp))
            .padding(horizontal = 6.dp, vertical = 2.dp),
    )
}

@Composable
private fun EditorEmptyState(icon: ImageVector, text: String) {
    Row(
        modifier = Modifier.fillMaxWidth().padding(vertical = 10.dp),
        horizontalArrangement = Arrangement.Center,
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Icon(
            icon,
            contentDescription = null,
            tint = MaterialTheme.colorScheme.onSurfaceVariant,
            modifier = Modifier.size(16.dp),
        )
        Spacer(Modifier.width(6.dp))
        Text(
            text,
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
            maxLines = 2,
            overflow = TextOverflow.Ellipsis,
        )
    }
}

@Composable
private fun AddBlocklistDialog(
    adding: Boolean,
    onDismiss: () -> Unit,
    onAdd: (String, String) -> Unit,
) {
    var name by remember { mutableStateOf("") }
    var url by remember { mutableStateOf("") }
    val valid = name.isNotBlank() && url.isNotBlank()
    PanelDialog(
        onDismissRequest = onDismiss,
        solid = true,
        title = { Text("Add custom blocklist") },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Text(
                    "Enter a name and an HTTPS URL. Use the Upload button in the profile editor for a local file.",
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                OutlinedTextField(
                    value = name,
                    onValueChange = { name = it },
                    label = { Text("List name") },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                )
                OutlinedTextField(
                    value = url,
                    onValueChange = { url = it },
                    label = { Text("URL") },
                    placeholder = { Text("https://example.com/list.txt") },
                    singleLine = true,
                    keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Uri),
                    modifier = Modifier.fillMaxWidth(),
                )
            }
        },
        confirmButton = {
            TextButton(
                onClick = { if (valid) onAdd(name.trim(), url.trim()) },
                enabled = valid && !adding,
            ) { Text(if (adding) "Adding…" else "Add blocklist") }
        },
        dismissButton = { TextButton(onClick = onDismiss) { Text("Cancel") } },
    )
}
