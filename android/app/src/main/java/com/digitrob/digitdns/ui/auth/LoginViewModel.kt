package com.digitrob.digitdns.ui.auth

import android.content.Context
import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import com.digitrob.digitdns.R
import com.digitrob.digitdns.data.AppMode
import com.digitrob.digitdns.data.AppPreferences
import com.digitrob.digitdns.data.AuthRepository
import com.digitrob.digitdns.data.CredentialCheck
import com.digitrob.digitdns.data.LoginResult
import com.digitrob.digitdns.data.SubscriberRepository
import com.digitrob.digitdns.data.SubscriberResult
import com.digitrob.digitdns.data.SubscriberSession
import com.digitrob.digitdns.data.ThemeMode
import com.digitrob.digitdns.domain.model.LoginQr
import com.digitrob.digitdns.domain.model.LoginQrParser
import com.digitrob.digitdns.domain.model.SubscriberLink
import com.digitrob.digitdns.domain.model.Connection
import com.digitrob.digitdns.domain.model.CredentialMode
import dagger.hilt.android.lifecycle.HiltViewModel
import dagger.hilt.android.qualifiers.ApplicationContext
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.firstOrNull
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import java.net.URI
import java.util.Locale
import javax.inject.Inject

/** RFC 6238 codes are six digits. */
private const val TOTP_CODE_LENGTH = 6
private const val DEFAULT_HTTPS_PORT = 443
private const val DEFAULT_HTTP_PORT = 80

/** Which product surface the login form is for. */
enum class LoginRole { ADMIN, SUBSCRIBER }

/** Everything the login screen renders. */
data class LoginUiState(
    val role: LoginRole = LoginRole.ADMIN,
    val themeMode: ThemeMode = ThemeMode.SYSTEM,
    val host: String = "",
    val port: String = "443",
    val adminPath: String = "",
    val isHttps: Boolean = true,
    /**
     * The install this form edits. Blank means a brand-new server, so a successful
     * login adds a profile; a saved id means an existing one, so the fields are
     * updated in place rather than duplicated.
     */
    val connectionId: String = "",
    val username: String = "",
    val password: String = "",
    val code: String = "",
    val apiKey: String = "",
    val credentialMode: CredentialMode = CredentialMode.SESSION,
    /**
     * The "save credentials" tick. On by default (opt-out): persisting the pair lets
     * the app silently re-mint a session when the server's idle window lapses, which is
     * the behaviour that keeps an operator signed in across restarts. Only meaningful in
     * [CredentialMode.SESSION] — an API key is already stored as the credential itself.
     */
    val saveCredentials: Boolean = true,
    /** True once the server has demanded a TOTP code for these credentials. */
    val needsTwoFactor: Boolean = false,
    val isLoading: Boolean = false,
    val error: String? = null,
    val authenticated: Boolean = false,
    /**
     * Set when the install's certificate is untrusted: the handshake never completed,
     * so no credential was checked. The screen shows the fingerprint and a "trust"
     * action; on confirm the fingerprint is pinned and the attempt is retried.
     */
    val trustPrompt: TrustPrompt? = null,

    /** The pasted /sub/ link and the optional out-of-band registration secret. */
    val subscriberLink: String = "",
    val subscriberSecret: String = "",
    val saveSubscriber: Boolean = true,
    val subscriberLoading: Boolean = false,
    val subscriberError: String? = null,
    val subscriberAuthenticated: Boolean = false,
) {
    val canSubmitSubscriber: Boolean
        get() = !subscriberLoading && subscriberLink.isNotBlank()

    val canSubmit: Boolean
        get() = !isLoading && host.isNotBlank() && port.toIntOrNull() in 1..65535 && when (credentialMode) {
            CredentialMode.SESSION -> username.isNotBlank() && password.isNotBlank()
            CredentialMode.API_KEY -> apiKey.isNotBlank()
        }
}

/**
 * A pending trust decision: the certificate [fingerprint] the app saw, and whether it
 * replaced a previously remembered one ([changedFrom]) — a change is a much louder
 * signal than a first contact and the screen says so.
 */
data class TrustPrompt(val fingerprint: String, val changedFrom: String?)

/**
 * Drives the connection + login flow.
 *
 * The screen collects host/port/admin-path/credentials in one form because every one
 * of them is required before a single API call can succeed — there is no "connect
 * first, credentials later" state to expose, since nothing is reachable until the
 * whole connection is known.
 */
@HiltViewModel
@Suppress("TooManyFunctions")
class LoginViewModel @Inject constructor(
    private val authRepository: AuthRepository,
    private val subscriberRepository: SubscriberRepository,
    private val subscriberSession: SubscriberSession,
    private val appPreferences: AppPreferences,
    @ApplicationContext private val context: Context,
) : ViewModel() {

    private val _state = MutableStateFlow(LoginUiState())
    val state: StateFlow<LoginUiState> = _state.asStateFlow()

    init {
        viewModelScope.launch {
            appPreferences.themeMode.collect { mode ->
                _state.update { it.copy(themeMode = mode) }
            }
        }
    }

    /** Set while a subscriber link is waiting for its certificate to be trusted. */
    private var trustSubscriberHost: String? = null
    /** A pairing ticket waiting for the operator to trust a new certificate. */
    private var pendingPairTicket: String? = null

    /**
     * Prepare the form. Called once by the screen.
     *
     * [addNewServer] is the "Add server" entry point: it keeps the form empty (no id,
     * no host) so a successful login adds a *second* install rather than editing the
     * active one. The default path prefills from the active install so logging back in
     * after a sign-out comes back the way the operator left it — and reuses its id, so
     * it updates that profile instead of duplicating it.
     */
    fun start(addNewServer: Boolean) {
        if (addNewServer) return
        viewModelScope.launch {
            val mode = appPreferences.appMode.firstOrNull()
            if (mode == AppMode.SUBSCRIBER) {
                _state.update {
                    it.copy(
                        role = LoginRole.SUBSCRIBER,
                        subscriberLink = subscriberSession.currentLink()?.portalUrl.orEmpty(),
                        saveSubscriber = subscriberSession.hasSavedLink(),
                    )
                }
            }
            authRepository.currentConnection()?.let { conn ->
                _state.update {
                    it.copy(
                        connectionId = conn.id,
                        host = conn.host,
                        port = conn.port.toString(),
                        adminPath = conn.adminPath,
                        isHttps = conn.isHttps,
                        credentialMode = conn.credentialMode,
                    )
                }
            }
            // If a pair is already stored, reflect that in the tick and prefill the
            // username so the form comes back the way the operator left it.
            authRepository.savedCredentials()?.let { saved ->
                _state.update {
                    it.copy(
                        saveCredentials = true,
                        username = it.username.ifBlank { saved.username },
                    )
                }
            }
        }
    }

    /** Persist the quick-cycle choice; MainActivity observes the same flow. */
    fun setThemeMode(mode: ThemeMode) {
        viewModelScope.launch { appPreferences.setThemeMode(mode) }
    }

    fun onHostChange(value: String) = _state.update { it.copy(host = value.trim(), error = null) }
    fun onPortChange(value: String) = _state.update { it.copy(port = value.filter { c -> c.isDigit() }, error = null) }

    /**
     * Keep the typed value as-is while editing — including leading/trailing slashes a
     * paste carries in. Stripping them on every keystroke deleted a `/` the instant it
     * was typed, which read as the field fighting the operator. Normalisation happens
     * in [normaliseAdminPath] on submit, and [Connection] trims again at use, so the
     * stored path is clean regardless.
     */
    fun onAdminPathChange(value: String) = _state.update { it.copy(adminPath = value, error = null) }

    /** Trim the admin path to its bare segment — no surrounding slashes. */
    private fun normaliseAdminPath(value: String): String = value.trim().trim('/')
    fun onHttpsChange(value: Boolean) = _state.update { it.copy(isHttps = value) }
    fun onUsernameChange(value: String) = _state.update { it.copy(username = value, error = null) }
    fun onPasswordChange(value: String) = _state.update { it.copy(password = value, error = null) }
    fun onCodeChange(value: String) = _state.update {
        it.copy(code = value.filter { c -> c.isDigit() }.take(TOTP_CODE_LENGTH))
    }
    fun onApiKeyChange(value: String) = _state.update { it.copy(apiKey = value.trim(), error = null) }
    fun onSaveCredentialsChange(value: Boolean) = _state.update { it.copy(saveCredentials = value) }

    fun onModeChange(mode: CredentialMode) = _state.update {
        it.copy(credentialMode = mode, error = null, needsTwoFactor = false)
    }

    fun onRoleChange(role: LoginRole) = _state.update {
        it.copy(role = role, error = null, subscriberError = null, trustPrompt = null)
    }

    fun onSubscriberLinkChange(value: String) = _state.update {
        it.copy(subscriberLink = value, subscriberError = null)
    }

    fun onSubscriberSecretChange(value: String) = _state.update {
        it.copy(subscriberSecret = value, subscriberError = null)
    }

    fun onSaveSubscriberChange(value: Boolean) = _state.update { it.copy(saveSubscriber = value) }

    /**
     * Handle one scanned QR. A subscription link is filled and submitted exactly
     * like a pasted one; a pairing ticket stages the server from the QR and
     * exchanges it for a session. Nothing is adopted until the server confirms.
     */
    fun onQrScanned(content: String) {
        val qr = LoginQrParser.parse(content)
        if (qr == null) {
            _state.update {
                it.copy(
                    error = context.getString(R.string.login_qr_invalid),
                    subscriberError = context.getString(R.string.login_qr_invalid),
                )
            }
            return
        }
        when (qr) {
            is LoginQr.Subscription -> {
                _state.update {
                    it.copy(
                        role = LoginRole.SUBSCRIBER,
                        subscriberLink = qr.link.portalUrl,
                        subscriberSecret = qr.secret,
                        subscriberError = null,
                        saveSubscriber = true,
                    )
                }
                submitSubscriber()
            }
            is LoginQr.Pair -> beginPair(qr)
        }
    }

    private fun beginPair(qr: LoginQr.Pair) {
        val uri = runCatching { URI(qr.origin) }.getOrNull()
        val host = uri?.host?.removeSurrounding("[", "]")
        if (host.isNullOrBlank()) {
            _state.update { it.copy(error = context.getString(R.string.login_qr_invalid)) }
            return
        }
        val isHttps = uri.scheme?.lowercase(Locale.ROOT) != "http"
        val port = if (uri.port > 0) uri.port else if (isHttps) DEFAULT_HTTPS_PORT else DEFAULT_HTTP_PORT
        pendingPairTicket = qr.ticket
        _state.update {
            it.copy(
                role = LoginRole.ADMIN,
                connectionId = "",
                host = host,
                port = port.toString(),
                adminPath = qr.adminPath,
                isHttps = isHttps,
                credentialMode = CredentialMode.SESSION,
                isLoading = true,
                error = null,
                subscriberError = null,
                trustPrompt = null,
            )
        }
        viewModelScope.launch { submitPair(qr.ticket, stage = true) }
    }

    private suspend fun submitPair(ticket: String, stage: Boolean) {
        val current = _state.value
        val connection = Connection(
            id = "",
            host = current.host,
            port = current.port.toIntOrNull() ?: 443,
            adminPath = current.adminPath,
            isHttps = current.isHttps,
            credentialMode = CredentialMode.SESSION,
        )
        if (stage) authRepository.stageConnection(connection)
        when (val result = authRepository.loginWithPairTicket(ticket)) {
            is LoginResult.Success -> {
                pendingPairTicket = null
                authRepository.commitStagedConnection()
                appPreferences.setAppMode(AppMode.ADMIN)
                appPreferences.setSubscriberActive(false)
                _state.update { it.copy(isLoading = false, authenticated = true) }
            }
            is LoginResult.TrustRequired -> {
                pendingPairTicket = ticket
                promptTrust(result.fingerprint, result.changedFrom)
            }
            LoginResult.TwoFactorRequired -> {
                pendingPairTicket = null
                authRepository.rollbackStagedConnection()
                _state.update {
                    it.copy(isLoading = false, error = context.getString(R.string.login_qr_needs_password))
                }
            }
            is LoginResult.Failure -> {
                pendingPairTicket = null
                authRepository.rollbackStagedConnection()
                _state.update { it.copy(isLoading = false, error = result.message) }
            }
        }
    }

    /**
     * Validate the link against the portal, then adopt it. The registration secret is
     * not probed here: the only thing it unlocks is a write, and trying it at login
     * would bind an address as a side effect.
     */
    fun submitSubscriber() {
        val current = _state.value
        if (!current.canSubmitSubscriber) return
        val link = SubscriberLink.parse(current.subscriberLink)
        if (link == null) {
            val compact = current.subscriberLink.filterNot { it.isWhitespace() }
            val message = when {
                compact.contains("/ip/") -> context.getString(R.string.login_subscriber_ip_link)
                !compact.contains("/sub/") -> context.getString(R.string.login_subscriber_token_only)
                else -> context.getString(R.string.login_subscriber_paste_link)
            }
            _state.update { it.copy(subscriberError = message) }
            return
        }
        _state.update {
            it.copy(subscriberLoading = true, subscriberError = null, trustPrompt = null)
        }
        trustSubscriberHost = null
        loadSubscriber(link)
    }

    private fun loadSubscriber(link: SubscriberLink) {
        viewModelScope.launch {
            when (val result = subscriberRepository.loadStatus(link)) {
                is SubscriberResult.Ok -> {
                    val current = _state.value
                    // Only reuse a secret already attached to this same portal. A
                    // new subscription from another server must not inherit the
                    // previous account's registration secret.
                    val existing = subscriberSession.profiles.value
                        .firstOrNull { it.link.portalUrl == link.portalUrl }
                    val secret = current.subscriberSecret.ifBlank { existing?.secret.orEmpty() }
                    subscriberSession.adopt(link, secret, current.saveSubscriber)
                    appPreferences.setAppMode(AppMode.SUBSCRIBER)
                    appPreferences.setSubscriberActive(true)
                    _state.update {
                        it.copy(subscriberLoading = false, subscriberAuthenticated = true)
                    }
                }

                is SubscriberResult.TrustRequired -> {
                    trustSubscriberHost = link.host
                    _state.update {
                        it.copy(
                            subscriberLoading = false,
                            trustPrompt = TrustPrompt(result.fingerprint, result.changedFrom),
                            subscriberError = null,
                        )
                    }
                }

                is SubscriberResult.Failed -> _state.update {
                    it.copy(subscriberLoading = false, subscriberError = result.message)
                }
            }
        }
    }

    /** Leave the add-server detour: drop anything staged, keep the app's session. */
    fun cancelAddServer() {
        viewModelScope.launch { authRepository.rollbackStagedConnection() }
    }

    fun submit() {
        val current = _state.value
        if (!current.canSubmit) return
        _state.update { it.copy(isLoading = true, error = null, trustPrompt = null) }

        viewModelScope.launch {
            val connection = Connection(
                id = current.connectionId,
                host = current.host,
                port = current.port.toIntOrNull() ?: 443,
                // Normalise only now, at use — not on every keystroke.
                adminPath = normaliseAdminPath(current.adminPath),
                isHttps = current.isHttps,
                credentialMode = current.credentialMode,
            )
            // Stage, not save: the login call needs this connection to rebase onto it,
            // but a wrong host must not survive a failed attempt. It is kept only on
            // success (commit) and undone on a real failure (rollback).
            val staged = authRepository.stageConnection(connection)

            when (current.credentialMode) {
                CredentialMode.SESSION -> submitSession(current, staged.id)
                CredentialMode.API_KEY -> submitApiKey(current.apiKey, staged.id, current.saveCredentials)
            }
        }
    }

    private suspend fun submitSession(current: LoginUiState, connectionId: String) {
        when (val result = authRepository.loginWithPassword(
            username = current.username,
            password = current.password,
            code = current.code.ifBlank { null },
        )) {
            is LoginResult.Success -> {
                // Persist (or clear) the saved pair only now that login has actually
                // succeeded — a tick alone must not write a password that has never
                // been proven to work.
                if (current.saveCredentials) {
                    authRepository.saveCredentialsFor(connectionId, current.username, current.password)
                } else {
                    authRepository.clearSavedCredentialsFor(connectionId)
                }
                authRepository.commitStagedConnection()
                appPreferences.setAppMode(AppMode.ADMIN)
                appPreferences.setSubscriberActive(false)
                _state.update { it.copy(isLoading = false, authenticated = true) }
            }

            LoginResult.TwoFactorRequired -> _state.update {
                it.copy(isLoading = false, needsTwoFactor = true, code = "", error = null)
            }

            is LoginResult.TrustRequired -> promptTrust(result.fingerprint, result.changedFrom)

            is LoginResult.Failure -> {
                // The connection never authenticated; do not leave it saved.
                authRepository.rollbackStagedConnection()
                _state.update { it.copy(isLoading = false, error = result.message) }
            }
        }
    }

    private suspend fun submitApiKey(apiKey: String, connectionId: String, save: Boolean) {
        authRepository.useApiKey(apiKey, persist = save)
        when (val check = authRepository.verifyCredential()) {
            CredentialCheck.Valid -> {
                // "Save key" off means exactly that: the key stays in memory for
                // this run and any key previously stored under this install goes.
                if (!save) authRepository.clearStoredApiKeyFor(connectionId)
                authRepository.commitStagedConnection()
                appPreferences.setAppMode(AppMode.ADMIN)
                appPreferences.setSubscriberActive(false)
                _state.update {
                    it.copy(isLoading = false, authenticated = true)
                }
            }

            is CredentialCheck.TrustRequired -> {
                // The cert is untrusted, so the key was never checked — do not drop it.
                promptTrust(check.fingerprint, check.changedFrom)
            }

            is CredentialCheck.Rejected -> {
                // Drop the rejected key so a retry starts clean, and unsave the host.
                authRepository.logout()
                authRepository.rollbackStagedConnection()
                _state.update { it.copy(isLoading = false, error = check.message) }
            }

            is CredentialCheck.Unreachable -> {
                // Not a verdict on the key: the request never reached the server, so
                // the host is not proven either — unsave it.
                authRepository.rollbackStagedConnection()
                _state.update { it.copy(isLoading = false, error = check.message) }
            }
        }
    }

    /** Show the fingerprint and wait for the operator's decision. */
    private fun promptTrust(fingerprint: String, changedFrom: String?) {
        _state.update {
            it.copy(
                isLoading = false,
                trustPrompt = TrustPrompt(fingerprint, changedFrom),
                error = null,
            )
        }
    }

    /**
     * The operator confirmed the fingerprint: remember it, then retry the whole attempt
     * so the handshake succeeds and the credential is actually checked this time.
     */
    @Suppress("ReturnCount") // subscriber, pairing and password retries are separate exits.
    fun onTrustCertificate() {
        val prompt = _state.value.trustPrompt ?: return
        val subscriberHost = trustSubscriberHost
        if (subscriberHost != null) {
            viewModelScope.launch {
                subscriberRepository.trust(subscriberHost, prompt.fingerprint)
                _state.update { it.copy(trustPrompt = null) }
                SubscriberLink.parse(_state.value.subscriberLink)?.let { loadSubscriber(it) }
            }
            return
        }
        val pairTicket = pendingPairTicket
        if (pairTicket != null) {
            viewModelScope.launch {
                authRepository.trustHost(_state.value.host, prompt.fingerprint)
                _state.update { it.copy(trustPrompt = null) }
                submitPair(pairTicket, stage = false)
            }
            return
        }
        val host = _state.value.host
        viewModelScope.launch {
            authRepository.trustHost(host, prompt.fingerprint)
            _state.update { it.copy(trustPrompt = null) }
            submit()
        }
    }

    /** The operator declined: forget the prompt and stop. */
    fun onDismissTrust() {
        trustSubscriberHost = null
        if (pendingPairTicket != null) {
            pendingPairTicket = null
            viewModelScope.launch {
                authRepository.rollbackStagedConnection()
                _state.update { it.copy(isLoading = false) }
            }
        }
        _state.update { it.copy(trustPrompt = null) }
    }
}
