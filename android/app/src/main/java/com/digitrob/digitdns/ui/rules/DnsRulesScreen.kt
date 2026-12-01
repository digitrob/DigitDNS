@file:Suppress("TooManyFunctions")

package com.digitrob.digitdns.ui.rules

import android.content.Context
import android.net.Uri
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.RowScope
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.WindowInsets
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.UploadFile
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.FilterChip
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Scaffold
import androidx.compose.material3.SnackbarHostState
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
import androidx.compose.ui.draw.clip
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalClipboardManager
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.AnnotatedString
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.hilt.navigation.compose.hiltViewModel
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import com.digitrob.digitdns.R
import com.digitrob.digitdns.ui.components.PanelCard
import com.digitrob.digitdns.ui.components.PanelCopyIconButton
import com.digitrob.digitdns.ui.components.PanelRowDefaults
import com.digitrob.digitdns.ui.components.RouteAction
import com.digitrob.digitdns.ui.components.PanelDialog
import com.digitrob.digitdns.ui.components.PanelRefreshBox
import com.digitrob.digitdns.ui.components.PanelSnackbarHost
import com.digitrob.digitdns.ui.components.SettingsLoadingSkeleton
import com.digitrob.digitdns.ui.components.StatusBadge
import com.digitrob.digitdns.ui.components.SwipeToDeleteRow
import com.digitrob.digitdns.ui.components.showPanelToast
import com.digitrob.digitdns.ui.theme.DigitDnsTheme
import com.digitrob.digitdns.ui.theme.PanelMono
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

/**
 * Settings → DNS policy → DNS Rules.
 *
 * The web panel keeps the Custom Blocklist and DNS Rewrites cards under
 * Settings, not on the Domains page. Android had them at the very bottom of the
 * Domains list, which made them easy to miss and left the Settings hub without
 * an entry. This screen is the same pair of editors in the place the operator
 * looks for them; the Domains header keeps a one-tap shortcut here.
 */
@Composable
fun DnsRulesScreen(viewModel: RulesViewModel = hiltViewModel()) {
    val state by viewModel.state.collectAsStateWithLifecycle()
    val snackbar = remember { SnackbarHostState() }

    LaunchedEffect(state.savedMessage) {
        val message = state.savedMessage ?: return@LaunchedEffect
        snackbar.showPanelToast(message)
        viewModel.dismissMessage()
    }

    Scaffold(
        snackbarHost = { PanelSnackbarHost(snackbar) },
        contentWindowInsets = WindowInsets(0),
    ) { padding ->
        if (state.isLoading && state.lists.blocked.isEmpty() && state.lists.records.isEmpty()) {
            SettingsLoadingSkeleton(
                cards = 2,
                modifier = Modifier.fillMaxSize().padding(padding).padding(16.dp),
            )
            return@Scaffold
        }
        PanelRefreshBox(
            isRefreshing = state.isRefreshing,
            onRefresh = viewModel::refresh,
            modifier = Modifier.fillMaxSize().padding(padding),
        ) {
            LazyColumn(
                modifier = Modifier.fillMaxSize(),
                contentPadding = PaddingValues(16.dp),
                verticalArrangement = Arrangement.spacedBy(12.dp),
            ) {
                state.error?.let { message ->
                    item {
                        Text(
                            text = message,
                            style = MaterialTheme.typography.bodySmall,
                            color = DigitDnsTheme.colors.danger,
                        )
                    }
                }
                item {
                    CustomBlocklistCard(
                        blocked = state.lists.blocked,
                        onBlock = { raw ->
                            viewModel.routeAction(
                                RouteAction.Block,
                                RulesViewModel.parseDomains(raw),
                            )
                        },
                        onRemove = viewModel::removeDomain,
                    )
                }
                item {
                    DnsRewritesCard(
                        records = state.lists.records,
                        onAdd = viewModel::addRecord,
                        onRemove = viewModel::removeRecord,
                        onSaveAll = { records, message -> viewModel.saveRecords(records, message) },
                    )
                }
                item { Spacer(Modifier.height(16.dp)) }
            }
        }
    }
}

/** The editable Custom Blocklist: add, bulk import and remove sinkholed names. */
@Composable
@Suppress("LongMethod")
private fun CustomBlocklistCard(
    blocked: List<String>,
    onBlock: (String) -> Unit,
    onRemove: (String) -> Unit,
) {
    var input by remember { mutableStateOf("") }
    var bulkOpen by remember { mutableStateOf(false) }
    val names = remember(blocked) { blocked.sorted() }

    PanelCard(modifier = Modifier.fillMaxWidth()) {
        Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Text(
                text = stringResource(R.string.domains_sinkhole_group),
                style = MaterialTheme.typography.titleMedium,
            )
            Text(
                text = stringResource(R.string.domains_blocklist_body),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            Row(
                horizontalArrangement = Arrangement.spacedBy(8.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                OutlinedTextField(
                    value = input,
                    onValueChange = { input = it },
                    label = { Text(stringResource(R.string.domains_blocklist_add_hint)) },
                    singleLine = true,
                    modifier = Modifier.weight(1f),
                )
                Button(
                    onClick = {
                        onBlock(input)
                        input = ""
                    },
                    enabled = input.isNotBlank(),
                    colors = ButtonDefaults.buttonColors(
                        containerColor = DigitDnsTheme.colors.danger,
                    ),
                ) { Text(stringResource(R.string.action_block)) }
            }
            Row(modifier = Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.End) {
                OutlinedButton(
                    onClick = { bulkOpen = true },
                    contentPadding = PaddingValues(horizontal = 10.dp, vertical = 4.dp),
                ) {
                    Icon(Icons.Filled.UploadFile, contentDescription = null, modifier = Modifier.size(16.dp))
                    Spacer(Modifier.width(6.dp))
                    Text(stringResource(R.string.domains_bulk_import), maxLines = 1)
                }
            }
            if (names.isEmpty()) {
                Text(
                    text = stringResource(R.string.domains_blocklist_empty),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    modifier = Modifier.padding(vertical = 4.dp),
                )
            } else {
                Text(
                    text = pluralStringResource(R.plurals.domains_blocklist_count, names.size, names.size),
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                Column(
                    modifier = Modifier
                        .fillMaxWidth()
                        .heightIn(max = RULE_CARD_LIST_MAX_HEIGHT)
                        .verticalScroll(rememberScrollState()),
                    verticalArrangement = Arrangement.spacedBy(6.dp),
                ) {
                    names.forEach { name ->
                        BlocklistRow(name = name, onRemove = { onRemove(name) })
                    }
                }
            }
        }
    }
    if (bulkOpen) {
        BulkImportDialog(
            onDismiss = { bulkOpen = false },
            onImport = {
                onBlock(it)
                bulkOpen = false
            },
        )
    }
}

/** DNS Rewrites: map a hostname to a fixed address or a CNAME target. */
@Composable
@Suppress("LongMethod")
private fun DnsRewritesCard(
    records: Map<String, String>,
    onAdd: (String, String) -> Unit,
    onRemove: (String) -> Unit,
    onSaveAll: (Map<String, String>, String) -> Unit,
) {
    var domain by remember { mutableStateOf("") }
    var target by remember { mutableStateOf("") }
    var type by remember { mutableStateOf(RewriteType.AUTO) }
    var problem by remember { mutableStateOf<RewriteProblem?>(null) }
    var bulkOpen by remember { mutableStateOf(false) }
    PanelCard(modifier = Modifier.fillMaxWidth()) {
        Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Text(stringResource(R.string.domains_pinned_records), style = MaterialTheme.typography.titleMedium)
            Text(
                text = stringResource(R.string.domains_pinned_body),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            Row(
                horizontalArrangement = Arrangement.spacedBy(6.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                RewriteType.entries.forEach { option ->
                    FilterChip(
                        selected = option == type,
                        onClick = { type = option; problem = null },
                        label = { Text(stringResource(option.labelRes)) },
                    )
                }
            }
            Row(horizontalArrangement = Arrangement.spacedBy(8.dp), verticalAlignment = Alignment.CenterVertically) {
                OutlinedTextField(
                    value = domain,
                    onValueChange = { domain = it; problem = null },
                    label = { Text(stringResource(R.string.domains_hostname)) },
                    singleLine = true,
                    modifier = Modifier.weight(1f),
                )
                OutlinedTextField(
                    value = target,
                    onValueChange = { target = it; problem = null },
                    label = { Text(stringResource(R.string.domains_ip)) },
                    singleLine = true,
                    modifier = Modifier.weight(1f),
                )
            }
            problem?.let { reason ->
                Text(
                    text = stringResource(reason.messageRes),
                    style = MaterialTheme.typography.bodySmall,
                    color = DigitDnsTheme.colors.warning,
                )
            }
            Row(
                modifier = Modifier.fillMaxWidth(),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                TextButton(
                    onClick = {
                        val found = validateRewrite(domain, target, type)
                        if (found != null) {
                            problem = found
                            return@TextButton
                        }
                        onAdd(normalizeRewriteHost(domain), normalizeRewriteTarget(target))
                        domain = ""
                        target = ""
                        problem = null
                    },
                    enabled = domain.isNotBlank() && target.isNotBlank(),
                ) { Text(stringResource(R.string.domains_pin)) }
                Spacer(Modifier.weight(1f))
                OutlinedButton(
                    onClick = { bulkOpen = true },
                    contentPadding = PaddingValues(horizontal = 10.dp, vertical = 4.dp),
                ) {
                    Icon(Icons.Filled.UploadFile, contentDescription = null, modifier = Modifier.size(16.dp))
                    Spacer(Modifier.width(6.dp))
                    Text(stringResource(R.string.domains_bulk_import), maxLines = 1)
                }
            }
            if (records.isEmpty()) {
                Text(
                    text = stringResource(R.string.domains_rewrites_empty),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    modifier = Modifier.padding(vertical = 4.dp),
                )
            } else {
                val entries = remember(records) { records.entries.sortedBy { it.key } }
                Text(
                    text = pluralStringResource(R.plurals.domains_rewrites_count, entries.size, entries.size),
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                Column(
                    modifier = Modifier
                        .fillMaxWidth()
                        .heightIn(max = RULE_CARD_LIST_MAX_HEIGHT)
                        .verticalScroll(rememberScrollState()),
                    verticalArrangement = Arrangement.spacedBy(6.dp),
                ) {
                    entries.forEach { (name, address) ->
                        RewriteRow(
                            name = name,
                            address = address,
                            onRemove = { onRemove(name) },
                        )
                    }
                }
            }
        }
    }
    if (bulkOpen) {
        BulkRecordsDialog(
            existing = records,
            onApply = onSaveAll,
            onDismiss = { bulkOpen = false },
        )
    }
}

/** The inset surface every row in these two cards shares with the resolver rows. */
@Composable
private fun RuleRowSurface(content: @Composable RowScope.() -> Unit) {
    val colors = DigitDnsTheme.colors
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .heightIn(min = PanelRowDefaults.height)
            .clip(RoundedCornerShape(8.dp))
            .background(colors.bgTile)
            .border(1.dp, colors.borderColor, RoundedCornerShape(8.dp))
            .padding(start = 12.dp, end = 2.dp),
        verticalAlignment = Alignment.CenterVertically,
        content = content,
    )
}

@Composable
private fun BlocklistRow(name: String, onRemove: () -> Unit) {
    val clipboard = LocalClipboardManager.current
    SwipeToDeleteRow(
        onDelete = onRemove,
        confirmTitle = stringResource(R.string.domains_remove_named, name),
        confirmText = stringResource(R.string.domains_remove_body),
        confirmLabel = stringResource(R.string.action_remove),
        // The rows sit inside a vertical scroller now, so a diagonal gesture must
        // not settle as a delete.
        strict = true,
    ) {
        RuleRowSurface {
            Text(
                text = name,
                style = MaterialTheme.typography.bodyLarge.copy(fontFamily = PanelMono),
                color = MaterialTheme.colorScheme.onSurface,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
                modifier = Modifier.weight(1f),
            )
            PanelCopyIconButton(
                contentDescription = stringResource(R.string.domains_copy_domain, name),
                onCopy = { clipboard.setText(AnnotatedString(name)) },
                modifier = Modifier.size(40.dp),
                iconSize = 18.dp,
            )
        }
    }
}

@Composable
private fun RewriteRow(name: String, address: String, onRemove: () -> Unit) {
    val clipboard = LocalClipboardManager.current
    val kind = rewriteTypeOf(address).ifEmpty { "AUTO" }
    val badgeColor = when (kind) {
        "A", "AAAA" -> DigitDnsTheme.colors.success
        "CNAME" -> DigitDnsTheme.colors.info
        "TXT" -> DigitDnsTheme.colors.purple
        else -> DigitDnsTheme.colors.warning
    }
    val mapping = "$name → $address"
    SwipeToDeleteRow(
        onDelete = onRemove,
        confirmTitle = stringResource(R.string.domains_remove_named, name),
        confirmText = stringResource(R.string.domains_pinned_removed),
        confirmLabel = stringResource(R.string.action_remove),
        strict = true,
    ) {
        RuleRowSurface {
            StatusBadge(text = kind, color = badgeColor)
            Spacer(Modifier.width(8.dp))
            Text(
                text = mapping,
                style = MaterialTheme.typography.bodyLarge.copy(fontFamily = PanelMono),
                color = MaterialTheme.colorScheme.onSurface,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
                modifier = Modifier.weight(1f),
            )
            PanelCopyIconButton(
                contentDescription = stringResource(R.string.domains_copy_rewrite, name),
                onCopy = { clipboard.setText(AnnotatedString(mapping)) },
                modifier = Modifier.size(40.dp),
                iconSize = 18.dp,
            )
        }
    }
}

private val RULE_CARD_LIST_MAX_HEIGHT = 300.dp

private val RewriteType.labelRes: Int
    get() = when (this) {
        RewriteType.AUTO -> R.string.domains_rewrite_type_auto
        RewriteType.A -> R.string.domains_rewrite_type_a
        RewriteType.AAAA -> R.string.domains_rewrite_type_aaaa
        RewriteType.CNAME -> R.string.domains_rewrite_type_cname
    }

private val RewriteProblem.messageRes: Int
    get() = when (this) {
        RewriteProblem.HOST -> R.string.domains_rewrite_bad_host
        RewriteProblem.TARGET -> R.string.domains_rewrite_bad_target
        RewriteProblem.A -> R.string.domains_rewrite_bad_a
        RewriteProblem.AAAA -> R.string.domains_rewrite_bad_aaaa
        RewriteProblem.CNAME -> R.string.domains_rewrite_bad_cname
        RewriteProblem.SELF -> R.string.domains_rewrite_bad_self
        RewriteProblem.BROKEN_IPV4 -> R.string.domains_rewrite_bad_ipv4
    }

/** Paste or upload a hostname-address table, matching the web DNS Rewrites importer. */
@Composable
@Suppress("LongMethod")
private fun BulkRecordsDialog(
    existing: Map<String, String>,
    onApply: (Map<String, String>, String) -> Unit,
    onDismiss: () -> Unit,
) {
    var body by remember { mutableStateOf("") }
    var status by remember { mutableStateOf("") }
    var statusError by remember { mutableStateOf(false) }
    var busy by remember { mutableStateOf(false) }
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val picker = rememberLauncherForActivityResult(ActivityResultContracts.OpenDocument()) { uri: Uri? ->
        if (uri == null) return@rememberLauncherForActivityResult
        scope.launch {
            busy = true
            status = context.getString(R.string.domains_rewrites_reading)
            statusError = false
            val text = withContext(Dispatchers.IO) { readTextCapped(context, uri, MAX_IMPORT_BYTES) }
            if (text == null) {
                status = context.getString(R.string.domains_rewrites_file_error)
                statusError = true
            } else {
                body = text
                status = ""
            }
            busy = false
        }
    }
    PanelDialog(
        onDismissRequest = onDismiss,
        solid = true,
        title = { Text(stringResource(R.string.domains_rewrites_bulk_title)) },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Text(
                    text = stringResource(R.string.domains_rewrites_bulk_help),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                OutlinedTextField(
                    value = body,
                    onValueChange = { body = it; status = ""; statusError = false },
                    placeholder = { Text(stringResource(R.string.domains_rewrites_bulk_placeholder)) },
                    modifier = Modifier.fillMaxWidth().height(150.dp),
                )
                Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    OutlinedButton(
                        onClick = { picker.launch(arrayOf("text/*", "text/plain", "*/*")) },
                        enabled = !busy,
                    ) {
                        Icon(Icons.Filled.UploadFile, contentDescription = null, modifier = Modifier.size(16.dp))
                        Spacer(Modifier.width(6.dp))
                        Text(stringResource(R.string.domains_choose_file))
                    }
                }
                if (status.isNotBlank()) {
                    Text(
                        text = status,
                        style = MaterialTheme.typography.bodySmall,
                        color = if (statusError) {
                            DigitDnsTheme.colors.warning
                        } else {
                            MaterialTheme.colorScheme.onSurfaceVariant
                        },
                    )
                }
            }
        },
        confirmButton = {
            TextButton(
                onClick = {
                    if (busy) return@TextButton
                    scope.launch {
                        busy = true
                        status = context.getString(R.string.domains_rewrites_importing)
                        statusError = false
                        val result = withContext(Dispatchers.Default) { parseRecordImport(body, existing) }
                        val summary = context.getString(
                            R.string.domains_rewrites_summary,
                            result.added,
                            result.updated,
                            result.unchanged,
                            result.invalid.size,
                        )
                        if (result.changed == 0) {
                            status = if (result.invalid.isEmpty()) {
                                context.getString(R.string.domains_rewrites_nothing)
                            } else {
                                summary
                            }
                            statusError = result.invalid.isNotEmpty()
                            busy = false
                            return@launch
                        }
                        onApply(result.merged, summary)
                        if (result.invalid.isEmpty()) {
                            onDismiss()
                        } else {
                            status = summary
                            statusError = true
                        }
                        busy = false
                    }
                },
                enabled = body.isNotBlank() && !busy,
            ) { Text(stringResource(R.string.domains_import)) }
        },
        dismissButton = {
            TextButton(onClick = onDismiss, enabled = !busy) {
                Text(stringResource(R.string.action_cancel))
            }
        },
    )
}

private fun readTextCapped(context: Context, uri: Uri, limit: Int): String? {
    return runCatching {
        context.contentResolver.openInputStream(uri)?.use { input ->
            val out = java.io.ByteArrayOutputStream()
            val buffer = ByteArray(READ_BUFFER_BYTES)
            var total = 0
            while (true) {
                val read = input.read(buffer)
                if (read < 0) break
                total += read
                if (total > limit) return null
                out.write(buffer, 0, read)
            }
            out.toString(Charsets.UTF_8.name())
        }
    }.getOrNull()
}

private const val MAX_IMPORT_BYTES = 1 shl 20
private const val READ_BUFFER_BYTES = 8 * 1024
