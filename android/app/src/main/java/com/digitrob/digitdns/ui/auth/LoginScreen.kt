package com.digitrob.digitdns.ui.auth

import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.annotation.StringRes
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.selectable
import androidx.compose.foundation.selection.selectableGroup
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Contrast
import androidx.compose.material.icons.filled.DarkMode
import androidx.compose.material.icons.filled.LightMode
import androidx.compose.material.icons.filled.QrCodeScanner
import androidx.compose.material.icons.filled.Shield
import androidx.compose.material3.Button
import androidx.compose.material3.Checkbox
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.FilterChip
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.SwitchDefaults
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
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.unit.dp
import androidx.hilt.navigation.compose.hiltViewModel
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import com.digitrob.digitdns.R
import com.digitrob.digitdns.data.ThemeMode
import com.digitrob.digitdns.domain.model.CredentialMode
import com.digitrob.digitdns.ui.components.PanelToggle
import com.digitrob.digitdns.ui.theme.DigitDnsTheme
import com.digitrob.digitdns.ui.components.PanelDialog
import com.digitrob.digitdns.ui.components.PanelSwitch
import com.journeyapps.barcodescanner.ScanContract
import com.journeyapps.barcodescanner.ScanOptions

/**
 * The first screen: where the install is, and how the app authenticates to it.
 *
 * The two halves are on one screen deliberately. A connection to a DigitDNS install
 * is meaningless without a credential (every data route is gated), so splitting them
 * into a "connect" step and a "login" step would only add a dead intermediate state
 * where the app holds an address it cannot use.
 */
@Composable
@Suppress("LongMethod", "CyclomaticComplexMethod")
fun LoginScreen(
    onAuthenticated: () -> Unit,
    onSubscriberAuthenticated: () -> Unit = {},
    addNewServer: Boolean = false,
    sessionExpired: Boolean = false,
    onCancel: (() -> Unit)? = null,
    viewModel: LoginViewModel = hiltViewModel(),
) {
    val state by viewModel.state.collectAsStateWithLifecycle()
    val extended = DigitDnsTheme.colors
    val systemDark = isSystemInDarkTheme()

    // Prepare the form once: prefill from the active install, unless this is the
    // "Add server" entry point, which wants a blank profile.
    LaunchedEffect(Unit) { viewModel.start(addNewServer = addNewServer) }

    // Navigating out of a composable is a side effect, so it runs in an effect keyed
    // on the flag rather than inline in the composition body.
    LaunchedEffect(state.authenticated) {
        if (state.authenticated) onAuthenticated()
    }
    LaunchedEffect(state.subscriberAuthenticated) {
        if (state.subscriberAuthenticated) onSubscriberAuthenticated()
    }

    val scanOptions = remember {
        ScanOptions().apply {
            setCaptureActivity(QrCaptureActivity::class.java)
            setDesiredBarcodeFormats(ScanOptions.QR_CODE)
            setPrompt("Scan a DigitDNS QR")
            setBeepEnabled(false)
            setOrientationLocked(false)
        }
    }
    val scanLauncher = rememberLauncherForActivityResult(ScanContract()) { result ->
        result.contents?.let(viewModel::onQrScanned)
    }

    Box(
        modifier = Modifier
            .fillMaxSize()
            .background(MaterialTheme.colorScheme.background)
            // Edge-to-edge is enabled activity-wide; the login screen has no Scaffold,
            // so it has to inset itself or the wordmark lands under the status bar.
            .safeDrawingPadding()
            .imePadding(),
        // Top-aligned, not centred: switching Admin/User changes the form height, and
        // a centred column would move the header and the role switch with it.
        contentAlignment = Alignment.TopCenter,
    ) {
        val scrollState = rememberScrollState()
        LaunchedEffect(state.role) { scrollState.scrollTo(0) }
        Column(
            modifier = Modifier
                .fillMaxWidth()
                .widthIn(max = 480.dp)
                .verticalScroll(scrollState)
                .padding(horizontal = 24.dp, vertical = 24.dp),
            verticalArrangement = Arrangement.spacedBy(16.dp),
        ) {
            onCancel?.let { cancel -> CancelAddServerRow(onLeave = viewModel::cancelAddServer, onCancel = cancel) }

            Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                LoginHeader(
                    themeMode = state.themeMode,
                    systemDark = systemDark,
                    onCycleTheme = { viewModel.setThemeMode(state.themeMode.next(systemDark)) },
                )
            }

            // Also on the add-server screen: a subscriber may be signing in from that
            // entry point even though an admin session is what opened it.
            Row(
                modifier = Modifier.fillMaxWidth(),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                Box(modifier = Modifier.weight(1f)) {
                    RoleSwitch(state, viewModel)
                }
                IconButton(
                    onClick = { scanLauncher.launch(scanOptions) },
                    modifier = Modifier
                        .size(48.dp)
                        .clip(RoundedCornerShape(12.dp))
                        .background(DigitDnsTheme.colors.bgCard)
                        .border(1.dp, DigitDnsTheme.colors.borderColor, RoundedCornerShape(12.dp)),
                ) {
                    Icon(
                        Icons.Filled.QrCodeScanner,
                        contentDescription = stringResource(R.string.login_scan_qr),
                        tint = MaterialTheme.colorScheme.primary,
                    )
                }
            }

            if (state.role == LoginRole.ADMIN) {
                ConnectionFields(state, viewModel)

                // Show exactly what the app will contact, so a typo in the admin path or a
                // missing scheme is visible before a failed attempt rather than after.
                val resolvedUrl = remember(state.host, state.port, state.adminPath, state.isHttps) {
                    resolvedBaseUrl(state)
                }
                if (resolvedUrl != null) {
                    Text(
                        text = resolvedUrl,
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }

                Box(
                    modifier = Modifier
                        .fillMaxWidth()
                        // A minimum, not a fixed height: the 220 dp keeps the submit
                        // button steady while switching Account/API key, but a fixed
                        // height also meant the two-factor field, once the server
                        // asked for it, overflowed the box and drew over the error
                        // line and the button below.
                        .heightIn(min = 220.dp)
                ) {
                    Column(verticalArrangement = Arrangement.spacedBy(16.dp)) {
                        when (state.credentialMode) {
                            CredentialMode.SESSION -> SessionFields(state, viewModel)
                            CredentialMode.API_KEY -> ApiKeyFields(state, viewModel)
                        }

                        // API-key mode carries its own "Save key" tick beside Show key,
                        // so this fuller explanation is only needed for passwords.
                        if (state.credentialMode == CredentialMode.SESSION) {
                            SaveCredentialsToggle(state, viewModel)
                        }
                    }
                }

                state.error?.let { message ->
                    Text(
                        text = message,
                        color = extended.danger,
                        style = MaterialTheme.typography.bodySmall,
                    )
                }

                if (sessionExpired && state.error == null) {
                    Text(
                        text = stringResource(R.string.login_session_expired),
                        color = extended.warning,
                        style = MaterialTheme.typography.bodySmall,
                    )
                }

                LoginSubmit(state = state, onSubmit = viewModel::submit)
            } else {
                SubscriberFields(state, viewModel, extended)
            }
        }
    }

    state.trustPrompt?.let { prompt ->
        TrustCertificateDialog(
            prompt = prompt,
            onTrust = viewModel::onTrustCertificate,
            onDismiss = viewModel::onDismissTrust,
        )
    }
}

/** The branded header: shield mark, wordmark and the one-line purpose line. */
/** The way out of the Add-server detour: drop anything staged, then leave. */
@Composable
private fun CancelAddServerRow(onLeave: () -> Unit, onCancel: () -> Unit) {
    Row(modifier = Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.Start) {
        TextButton(onClick = { onLeave(); onCancel() }) { Text("Cancel") }
    }
}

@Composable
private fun LoginHeader(
    themeMode: ThemeMode,
    systemDark: Boolean,
    onCycleTheme: () -> Unit,
) {
    val effective = themeMode.effective(systemDark)
    val next = themeMode.next(systemDark)
    val description = stringResource(
        R.string.theme_switch,
        stringResource(effective.labelRes()),
        stringResource(next.labelRes()),
    )
    Row(
        modifier = Modifier.fillMaxWidth(),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Icon(
            imageVector = Icons.Filled.Shield,
            contentDescription = null,
            tint = MaterialTheme.colorScheme.primary,
        )
        Spacer(Modifier.width(10.dp))
        Text(
            text = stringResource(R.string.app_name),
            style = MaterialTheme.typography.displaySmall,
            color = MaterialTheme.colorScheme.primary,
        )
        Spacer(Modifier.weight(1f))
        IconButton(onClick = onCycleTheme) {
            Icon(
                imageVector = when (effective) {
                    ThemeMode.DARK -> Icons.Filled.DarkMode
                    ThemeMode.GREY -> Icons.Filled.Contrast
                    ThemeMode.LIGHT -> Icons.Filled.LightMode
                    ThemeMode.SYSTEM -> Icons.Filled.DarkMode
                },
                contentDescription = description,
                tint = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
    }
    Text(
        text = stringResource(R.string.login_subtitle),
        style = MaterialTheme.typography.bodyMedium,
        color = MaterialTheme.colorScheme.onSurfaceVariant,
    )
}

@StringRes
private fun ThemeMode.labelRes(): Int = when (this) {
    ThemeMode.SYSTEM -> R.string.theme_system
    ThemeMode.DARK -> R.string.theme_dark
    ThemeMode.GREY -> R.string.theme_grey
    ThemeMode.LIGHT -> R.string.theme_light
}

/**
 * Admin or User as one segmented control: a single rounded container split in two,
 * with the selected half filled. Two loose chips read as two independent toggles;
 * this reads as the one choice it is.
 */
@Composable
private fun RoleSwitch(state: LoginUiState, viewModel: LoginViewModel) {
    val colors = DigitDnsTheme.colors
    val roles = listOf(LoginRole.ADMIN to "Admin", LoginRole.SUBSCRIBER to "User")
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .height(48.dp)
            .clip(RoundedCornerShape(12.dp))
            .border(1.dp, colors.borderColor, RoundedCornerShape(12.dp))
            .background(colors.bgCard)
            .selectableGroup(),
    ) {
        roles.forEachIndexed { index, (role, label) ->
            val selected = state.role == role
            Box(
                modifier = Modifier
                    .weight(1f)
                    .fillMaxHeight()
                    .background(if (selected) MaterialTheme.colorScheme.primary else Color.Transparent)
                    .selectable(
                        selected = selected,
                        role = Role.Tab,
                        onClick = { viewModel.onRoleChange(role) },
                    ),
                contentAlignment = Alignment.Center,
            ) {
                Text(
                    text = label,
                    style = MaterialTheme.typography.labelLarge.copy(fontWeight = FontWeight.SemiBold),
                    color = if (selected) {
                        MaterialTheme.colorScheme.onPrimary
                    } else {
                        MaterialTheme.colorScheme.onSurfaceVariant
                    },
                )
            }
            if (index == 0) {
                Box(
                    modifier = Modifier
                        .width(1.dp)
                        .fillMaxHeight()
                        .background(colors.borderColor),
                )
            }
        }
    }
}

/**
 * The subscriber half of the form. A portal link is the credential and replaces every
 * admin field; the registration secret is out-of-band and only needed for IP changes,
 * so it is optional here and can be added later on the Connect tab.
 */
@Composable
private fun SubscriberFields(
    state: LoginUiState,
    viewModel: LoginViewModel,
    extended: com.digitrob.digitdns.ui.theme.ExtendedColors,
) {
    OutlinedTextField(
        value = state.subscriberLink,
        onValueChange = viewModel::onSubscriberLinkChange,
        label = { Text("Subscription link") },
        placeholder = { Text("https://host/sub/<token>") },
        singleLine = true,
        keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Uri, imeAction = ImeAction.Done),
        keyboardActions = KeyboardActions(onDone = { viewModel.submitSubscriber() }),
        modifier = Modifier.fillMaxWidth(),
    )
    state.subscriberError?.let { message ->
        Text(text = message, color = extended.danger, style = MaterialTheme.typography.bodySmall)
    }
    OutlinedTextField(
        value = state.subscriberSecret,
        onValueChange = viewModel::onSubscriberSecretChange,
        label = { Text("Registration secret (optional)") },
        singleLine = true,
        visualTransformation = PasswordVisualTransformation(),
        keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Password, imeAction = ImeAction.Done),
        keyboardActions = KeyboardActions(onDone = { viewModel.submitSubscriber() }),
        modifier = Modifier.fillMaxWidth(),
    )
    Text(
        text = stringResource(R.string.login_subscriber_ip_hint),
        style = MaterialTheme.typography.bodySmall,
        color = MaterialTheme.colorScheme.onSurfaceVariant,
    )
    PanelSwitch(
        label = stringResource(R.string.login_save_subscription),
        checked = state.saveSubscriber,
        onCheckedChange = viewModel::onSaveSubscriberChange,
    )

    Button(
        onClick = viewModel::submitSubscriber,
        enabled = state.canSubmitSubscriber,
        modifier = Modifier.fillMaxWidth(),
    ) {
        if (state.subscriberLoading) {
            CircularProgressIndicator(
                modifier = Modifier.height(18.dp).width(18.dp),
                strokeWidth = 2.dp,
                color = MaterialTheme.colorScheme.onPrimary,
            )
            Spacer(Modifier.width(12.dp))
        }
        Text("Open my subscription")
    }
}

/** The primary action, with its in-flight spinner and the two-factor verb. */
@Composable
private fun LoginSubmit(state: LoginUiState, onSubmit: () -> Unit) {
    Button(
        onClick = onSubmit,
        enabled = state.canSubmit,
        modifier = Modifier.fillMaxWidth(),
    ) {
        if (state.isLoading) {
            CircularProgressIndicator(
                modifier = Modifier.height(18.dp).width(18.dp),
                strokeWidth = 2.dp,
                color = MaterialTheme.colorScheme.onPrimary,
            )
            Spacer(Modifier.width(12.dp))
        }
        Text(if (state.needsTwoFactor) "Verify code" else "Sign in")
    }
}

/**
 * The resolved base URL, or null when the host is blank. Mirrors
 * [com.digitrob.digitdns.domain.model.Connection.baseUrl] so the hint matches what the
 * app will actually contact — the admin path is trimmed the same way.
 */
private fun resolvedBaseUrl(state: LoginUiState): String? {
    if (state.host.isBlank()) return null
    val scheme = if (state.isHttps) "https" else "http"
    val path = state.adminPath.trim('/')
    val origin = "$scheme://${state.host}:${state.port}"
    return if (path.isEmpty()) "$origin/" else "$origin/$path/"
}

/**
 * The trust-on-first-use prompt. It shows the exact SHA-256 fingerprint the server
 * presented and asks the operator to confirm it — the same posture SSH takes, because
 * a fresh install's certificate is self-signed and there is no CA to consult. A
 * *changed* fingerprint is called out loudly: the pin rotated, which is either a
 * legitimate re-issue or an interception, and the operator must decide.
 */
@Composable
private fun TrustCertificateDialog(
    prompt: TrustPrompt,
    onTrust: () -> Unit,
    onDismiss: () -> Unit,
) {
    PanelDialog(
        onDismissRequest = onDismiss,
        solid = true,
        title = { Text(if (prompt.changedFrom != null) "Certificate changed" else "Trust this install?") },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Text(
                    if (prompt.changedFrom != null) {
                        "The certificate this install presents has changed since you last trusted it. " +
                            "Confirm the fingerprint before continuing — a change you did not make could be an interception."
                    } else {
                        "This install uses a certificate your device does not yet trust. " +
                            "Confirm the fingerprint matches your server before continuing."
                    },
                    style = MaterialTheme.typography.bodyMedium,
                )
                Text(
                    text = prompt.fingerprint,
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                Text(
                    text = stringResource(R.string.login_trust_tip),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
        },
        confirmButton = { TextButton(onClick = onTrust) { Text("Trust and continue") } },
        dismissButton = { TextButton(onClick = onDismiss) { Text("Cancel") } },
    )
}

@Composable
private fun ConnectionFields(state: LoginUiState, viewModel: LoginViewModel) {
    OutlinedTextField(
        value = state.host,
        onValueChange = viewModel::onHostChange,
        label = { Text("Host or IP") },
        singleLine = true,
        keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Uri, imeAction = ImeAction.Next),
        modifier = Modifier.fillMaxWidth(),
    )
    Row(horizontalArrangement = Arrangement.spacedBy(12.dp)) {
        OutlinedTextField(
            value = state.port,
            onValueChange = viewModel::onPortChange,
            label = { Text("Port") },
            singleLine = true,
            keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number, imeAction = ImeAction.Next),
            modifier = Modifier.width(120.dp),
        )
        OutlinedTextField(
            value = state.adminPath,
            onValueChange = viewModel::onAdminPathChange,
            label = { Text("Admin path") },
            singleLine = true,
            keyboardOptions = KeyboardOptions(imeAction = ImeAction.Next),
            modifier = Modifier.weight(1f),
        )
    }
    Row(modifier = Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
        PanelToggle(
            checked = state.isHttps,
            onCheckedChange = viewModel::onHttpsChange,
            // Same knob token the web panel's `--knob-bg` resolves to, so the thumb
            // does not go pure-white on the two dark themes while every other switch
            // in the app carries the panel's quieter slate knob. The track keeps
            // Material's own primary/secondary fills — this is a plain on/off row,
            // not the green/red engine switch.
            colors = SwitchDefaults.colors(
                checkedThumbColor = DigitDnsTheme.colors.knob,
                checkedTrackColor = DigitDnsTheme.colors.success,
                checkedBorderColor = DigitDnsTheme.colors.success,
                uncheckedThumbColor = DigitDnsTheme.colors.knob,
            ),
        )
        Spacer(Modifier.width(10.dp))
        Text("Use HTTPS", style = MaterialTheme.typography.bodyMedium)
        Spacer(Modifier.weight(1f))
        // Account / API key used to be a row of its own; beside the HTTPS switch it
        // costs no vertical space, which is what keeps the admin form scroll-free.
        CredentialModeSwitch(state, viewModel)
    }
}

/** A compact two-part switch for the credential mode, sized for the HTTPS row. */
@Composable
private fun CredentialModeSwitch(state: LoginUiState, viewModel: LoginViewModel) {
    val colors = DigitDnsTheme.colors
    val modes = listOf(
        CredentialMode.SESSION to "Account",
        CredentialMode.API_KEY to "API key",
    )
    Row(
        modifier = Modifier
            .width(176.dp)
            .height(36.dp)
            .clip(RoundedCornerShape(10.dp))
            .border(1.dp, colors.borderColor, RoundedCornerShape(10.dp))
            .background(colors.bgCard)
            .selectableGroup(),
    ) {
        modes.forEachIndexed { index, (mode, label) ->
            val selected = state.credentialMode == mode
            Box(
                modifier = Modifier
                    .weight(1f)
                    .fillMaxHeight()
                    .background(if (selected) MaterialTheme.colorScheme.primary else Color.Transparent)
                    .selectable(
                        selected = selected,
                        role = Role.Tab,
                        onClick = { viewModel.onModeChange(mode) },
                    ),
                contentAlignment = Alignment.Center,
            ) {
                Text(
                    text = label,
                    style = MaterialTheme.typography.labelMedium.copy(fontWeight = FontWeight.SemiBold),
                    color = if (selected) MaterialTheme.colorScheme.onPrimary
                    else MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            if (index == 0) {
                Box(Modifier.width(1.dp).fillMaxHeight().background(colors.borderColor))
            }
        }
    }
}

@Composable
private fun SessionFields(state: LoginUiState, viewModel: LoginViewModel) {
    OutlinedTextField(
        value = state.username,
        onValueChange = viewModel::onUsernameChange,
        label = { Text("Username") },
        singleLine = true,
        keyboardOptions = KeyboardOptions(imeAction = ImeAction.Next),
        modifier = Modifier.fillMaxWidth(),
    )
    OutlinedTextField(
        value = state.password,
        onValueChange = viewModel::onPasswordChange,
        label = { Text("Password") },
        singleLine = true,
        visualTransformation = PasswordVisualTransformation(),
        keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Password, imeAction = ImeAction.Next),
        modifier = Modifier.fillMaxWidth(),
    )
    if (state.needsTwoFactor) {
        OutlinedTextField(
            value = state.code,
            onValueChange = viewModel::onCodeChange,
            label = { Text("Two-factor code") },
            singleLine = true,
            keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number, imeAction = ImeAction.Done),
            modifier = Modifier.fillMaxWidth(),
        )
        Text(
            text = stringResource(R.string.login_2fa_hint),
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
    }
}

/**
 * The opt-in that lets the app keep the password. Separate from [SessionFields] because
 * it is a policy choice, not a field: it changes what the app stores, not what it sends.
 */
@Composable
private fun SaveCredentialsToggle(state: LoginUiState, viewModel: LoginViewModel) {
    PanelSwitch(
        label = "Save credentials",
        checked = state.saveCredentials,
        onCheckedChange = viewModel::onSaveCredentialsChange,
        supporting = stringResource(R.string.login_save_credentials_hint),
    )
}

@Composable
private fun ApiKeyFields(state: LoginUiState, viewModel: LoginViewModel) {
    var revealed by remember { mutableStateOf(false) }
    OutlinedTextField(
        value = state.apiKey,
        onValueChange = viewModel::onApiKeyChange,
        label = { Text("Master API key") },
        singleLine = true,
        visualTransformation = if (revealed) androidx.compose.ui.text.input.VisualTransformation.None
        else PasswordVisualTransformation(),
        keyboardOptions = KeyboardOptions(imeAction = ImeAction.Done),
        modifier = Modifier.fillMaxWidth(),
    )
    Row(modifier = Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
        TextButton(onClick = { revealed = !revealed }) {
            Text(if (revealed) "Hide key" else "Show key")
        }
        Spacer(Modifier.weight(1f))
        Checkbox(
            checked = state.saveCredentials,
            onCheckedChange = viewModel::onSaveCredentialsChange,
        )
        Spacer(Modifier.width(6.dp))
        Text("Save key", style = MaterialTheme.typography.bodySmall)
    }
    Text(
        text = stringResource(R.string.login_master_key_hint),
        style = MaterialTheme.typography.bodySmall,
        color = MaterialTheme.colorScheme.onSurfaceVariant,
    )
}
