package com.digitrob.digitdns.ui.system

import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import com.digitrob.digitdns.core.network.ApiException
import com.digitrob.digitdns.core.network.EgressSaveRequest
import com.digitrob.digitdns.core.network.RelayModeDto
import com.digitrob.digitdns.core.network.RelayModeTestResponse
import com.digitrob.digitdns.core.network.ServerUrlProvider
import com.digitrob.digitdns.data.AgentsRepository
import com.digitrob.digitdns.data.EgressesRepository
import com.digitrob.digitdns.data.RelayModeRepository
import com.digitrob.digitdns.data.RulesRepository
import com.digitrob.digitdns.domain.model.EgressInfo
import com.digitrob.digitdns.domain.model.RelayAgentInfo
import com.digitrob.digitdns.domain.model.RuleLists
import com.digitrob.digitdns.domain.model.normalizedDomain
import dagger.hilt.android.lifecycle.HiltViewModel
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import java.io.IOException
import java.net.URI
import java.net.UnknownHostException
import java.util.Locale
import javax.inject.Inject
import timber.log.Timber

private const val MaxAgentKeyIdLength = 64
private const val MaxAgentKeySecretLength = 256
private const val HubRouteUnavailableMessage =
    "The hub test route is not available on this server; update the server to 5.15.1 or newer."
private const val HubTimeoutMessage = "The hub did not answer in time."
private const val MethodNotAllowedStatus = 405
private val agentKeyIdRegex = Regex("[A-Za-z0-9_-]+")
private val unableToResolveHostRegex = Regex("Unable to resolve host\\s+\"([^\"]+)\"")

/** A DNS failure names the hub and the install that has to resolve it. */
private fun hubResolutionMessage(raw: String, hubHost: String, server: String?): String {
    val host = hubHost.ifBlank { hostFromMessage(raw) }.ifBlank { "the relay hub" }
    val install = server?.takeIf { it.isNotBlank() } ?: "this server"
    val lead = install.replaceFirstChar { c: Char -> if (c.isLowerCase()) c.uppercaseChar() else c }
    return "$lead could not resolve the hub hostname $host. " +
        "Check the relay hub URL and DNS on $install."
}

private fun hostFromHubUrl(hubUrl: String): String =
    runCatching { URI(hubUrl.trim()).host }.getOrNull().orEmpty()

@Suppress("ReturnCount")
private fun hostFromMessage(raw: String): String {
    unableToResolveHostRegex.find(raw)?.let { return it.groupValues[1] }
    val trimmed = raw.trim()
    if (trimmed.contains("Unable to resolve host", ignoreCase = true)) {
        val rest = trimmed.substringAfter("host", "").trim().trim('"')
        val host = rest.substringBefore(':').substringBefore(' ').trim().trim('"')
        if (host.isNotBlank()) return host
    }
    if (trimmed.isNotBlank() && !trimmed.contains(' ') && !trimmed.contains(':')) {
        return trimmed.trim('"')
    }
    return ""
}

private fun String.looksLikeTimeout(): Boolean =
    contains("timeout", ignoreCase = true) || contains("timed out", ignoreCase = true)

/** Go's plumbing and an old route are both ordinary failures to an operator. */
private fun friendlyRelayTestError(
    raw: String,
    hubHost: String = "",
    server: String? = null,
): String = when {
    raw.contains("context canceled", ignoreCase = true) ||
        raw.contains("context deadline exceeded", ignoreCase = true) ||
        raw.looksLikeTimeout() -> HubTimeoutMessage
    raw.contains("method not allowed", ignoreCase = true) ||
        raw.trim() == "405" ||
        raw.trim().startsWith("405 ", ignoreCase = true) -> HubRouteUnavailableMessage
    raw.contains("Unable to resolve host", ignoreCase = true) ->
        hubResolutionMessage(raw, hubHost, server)
    else -> raw
}

private fun relayTestFailureMessage(
    error: IOException,
    hub: RelayModeDto?,
    server: String?,
): String {
    val raw = when (error) {
        is ApiException -> error.userMessage
        else -> error.message.orEmpty().ifBlank { "Relay test failed." }
    }
    val hubHost = hostFromHubUrl(hub?.hubUrl.orEmpty())
    return when {
        error is ApiException && error.httpStatus == MethodNotAllowedStatus -> HubRouteUnavailableMessage
        error is UnknownHostException || raw.contains("Unable to resolve host", ignoreCase = true) ->
            hubResolutionMessage(raw, hubHost, server)
        else -> friendlyRelayTestError(raw, hubHost, server)
    }
}

/** A refresh must not erase a successful test just because the server has not
 * copied its own `last_test_ms` into the catalogue response yet. */
private fun mergeRelayHubs(
    fresh: List<RelayModeDto>,
    previous: List<RelayModeDto>,
): List<RelayModeDto> = fresh.map { hub ->
    val old = previous.firstOrNull { it.id == hub.id } ?: return@map hub
    hub.copy(
        lastTestMs = if (hub.lastTestMs <= 0.0 && old.lastTestMs > 0.0) old.lastTestMs else hub.lastTestMs,
        lastTestAt = hub.lastTestAt.ifBlank { old.lastTestAt },
        lastTestError = hub.lastTestError.ifBlank { old.lastTestError },
    )
}

/** A key the screen must show once, either from creation or a rotation. */
data class RevealedAgentKey(
    val agentName: String,
    val key: String,
    val rotated: Boolean = false,
)

data class RelayAgentsUiState(
    val agents: List<RelayAgentInfo> = emptyList(),
    /** Hub-side SOCKS5 and WireGuard egresses. */
    val egresses: List<EgressInfo> = emptyList(),
    /** The egress whose Test button is running. */
    val testingEgressId: String? = null,
    /** Full-instance relay hubs this server serves. */
    val relayHubs: List<RelayModeDto> = emptyList(),
    val relayGlobalEnabled: Boolean = true,
    val relaySavingId: String? = null,
    val relayTestingId: String? = null,
    /** Hub id -> last test result. */
    val relayTests: Map<String, RelayModeTestResponse> = emptyMap(),
    /** Agent id -> number of domains that would currently exit through it. */
    val assignedCounts: Map<String, Int> = emptyMap(),
    /** Agent id -> service names whose default relay is that agent. */
    val serviceLabels: Map<String, List<String>> = emptyMap(),
    val isLoading: Boolean = false,
    val isRefreshing: Boolean = false,
    val isSaving: Boolean = false,
    val testingId: String? = null,
    val error: String? = null,
    val message: String? = null,
    /** Set when a create, key replacement, or rotation returns the clear key. */
    val revealedKey: RevealedAgentKey? = null,
    /** Text the screen should put on the clipboard, then call [RelayAgentsViewModel.consumeClipboard]. */
    val clipboardText: String? = null,
)

/**
 * The Relay Agents section: the agent catalogue and the operator actions the panel
 * offers. A successful test replaces one card from the server's answer instead of
 * re-listing, so the page does not jump while the badge changes.
 */
@Suppress("TooManyFunctions")
@HiltViewModel
class RelayAgentsViewModel @Inject constructor(
    private val repository: AgentsRepository,
    private val rulesRepository: RulesRepository,
    private val egressesRepository: EgressesRepository,
    private val relayModeRepository: RelayModeRepository,
    /** Names the install that must resolve a relay hub's hostname. */
    private val serverUrlProvider: ServerUrlProvider,
) : ViewModel() {

    private val _state = MutableStateFlow(RelayAgentsUiState())
    val state: StateFlow<RelayAgentsUiState> = _state.asStateFlow()

    init {
        load()
    }

    fun load() = performLoad(pull = false)

    fun refresh() = performLoad(pull = true)

    /** Silent periodic refresh: latency and health age like the web cards, and
     * no spinner appears unless the list is still empty. */
    fun autoRefresh() {
        if (_state.value.isLoading || _state.value.isRefreshing || _state.value.isSaving) return
        performLoad(pull = false)
    }

    private fun performLoad(pull: Boolean) {
        viewModelScope.launch {
            _state.update { it.copy(isLoading = !pull && it.agents.isEmpty(), isRefreshing = pull, error = null) }
            try {
                val list = repository.list()
                val egresses = runCatching { egressesRepository.list() }.getOrNull()
                val relayEnvelope = runCatching { relayModeRepository.envelope() }.getOrNull()
                val rules = runCatching { rulesRepository.load() }.getOrNull()
                _state.update {
                    it.copy(
                        agents = list,
                        egresses = egresses ?: it.egresses,
                        relayHubs = relayEnvelope?.relayHubs
                            ?.let { fresh -> mergeRelayHubs(fresh, it.relayHubs) }
                            ?: it.relayHubs,
                        relayGlobalEnabled = relayEnvelope?.globalEnabled ?: it.relayGlobalEnabled,
                        assignedCounts = rules?.let(::assignmentCounts).orEmpty(),
                        serviceLabels = rules?.let(::serviceDefaults).orEmpty(),
                        isLoading = false,
                        isRefreshing = false,
                    )
                }
            } catch (e: ApiException) {
                _state.update { it.copy(isLoading = false, isRefreshing = false, error = e.userMessage) }
            } catch (e: IOException) {
                _state.update {
                    it.copy(isLoading = false, isRefreshing = false, error = e.message ?: "Could not load relay agents.")
                }
            }
        }
    }

    fun dismissMessage() = _state.update { it.copy(message = null) }

    fun dismissKey() = _state.update { it.copy(revealedKey = null) }

    fun consumeClipboard() = _state.update { it.copy(clipboardText = null) }

    fun clearError() = _state.update { it.copy(error = null) }

    /** One add path: a blank key generates a new credential, a pasted id:secret
     * registers the same agent here. Only one of the two calls is ever made. */
    @Suppress("CyclomaticComplexMethod")
    fun create(name: String, country: String, agentKey: String) {
        val code = country.trim().uppercase(Locale.US)
        if (code.length != 2) {
            _state.update { it.copy(error = "Choose a two-letter country.") }
            return
        }
        val parsed = parseAgentKey(agentKey)
        if (agentKey.isNotBlank() && parsed == null) {
            _state.update { it.copy(error = "Agent key must be the id:secret value from another server.") }
            return
        }
        viewModelScope.launch {
            _state.update { it.copy(isSaving = true, error = null) }
            try {
                if (parsed == null) {
                    val created = repository.create(name.trim(), code)
                    _state.update { state ->
                        state.copy(
                            agents = (state.agents + created.agent)
                                .distinctBy { agent -> agent.id }
                                .sortedBy { agent -> agent.displayName.lowercase(Locale.US) },
                            isSaving = false,
                            revealedKey = RevealedAgentKey(created.agent.displayName, created.key),
                            message = "Added ${created.agent.displayName}. Give the agent its key.",
                        )
                    }
                } else {
                    // A pasted key adopts its id on the server; dedupe so the same
                    // agent never appears twice if it was already in the list.
                    val imported = repository.importAgent(name.trim(), code, parsed.first + ":" + parsed.second)
                    _state.update { state ->
                        state.copy(
                            agents = (state.agents + imported.agent)
                                .distinctBy { agent -> agent.id }
                                .sortedBy { agent -> agent.displayName.lowercase(Locale.US) },
                            isSaving = false,
                            message = "Added ${imported.agent.displayName} using the pasted key.",
                        )
                    }
                }
            } catch (e: ApiException) {
                _state.update { it.copy(isSaving = false, error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(isSaving = false, error = e.message ?: "Could not add the agent.") }
            }
        }
    }

    fun update(
        id: String,
        name: String,
        country: String,
        publicIp: String,
        publicIpv6: String,
        ipv6Enabled: Boolean,
        agentKey: String,
    ) {
        val code = country.trim().uppercase(Locale.US)
        if (code.length != 2) {
            _state.update { it.copy(error = "Choose a two-letter country.") }
            return
        }
        val parsed = parseAgentKey(agentKey)
        if (agentKey.isNotBlank() && parsed == null) {
            _state.update { it.copy(error = "Agent key must be the id:secret value from another server.") }
            return
        }
        val replacedKey = parsed?.let { it.first + ":" + it.second }.orEmpty()
        viewModelScope.launch {
            _state.update { it.copy(isSaving = true, error = null) }
            try {
                val updated = repository.update(
                    id,
                    name.trim(),
                    code,
                    publicIp.trim(),
                    publicIpv6.trim(),
                    ipv6Enabled,
                    replacedKey,
                )
                // A pasted key adopts its id, so the saved card may have a new id.
                _state.update { state ->
                    state.copy(
                        agents = (state.agents.filterNot { it.id == id || it.id == updated.agent.id } + updated.agent)
                            .sortedBy { agent -> agent.displayName.lowercase(Locale.US) },
                        isSaving = false,
                        revealedKey = updated.key?.takeIf { it.isNotBlank() }
                            ?.let { RevealedAgentKey(updated.agent.displayName, it, rotated = true) }
                            ?: state.revealedKey,
                        message = if (replacedKey.isBlank()) {
                            "Saved ${updated.agent.displayName}."
                        } else {
                            "Saved ${updated.agent.displayName} with the pasted key."
                        },
                    )
                }
            } catch (e: ApiException) {
                _state.update { it.copy(isSaving = false, error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(isSaving = false, error = e.message ?: "Could not save the agent.") }
            }
        }
    }

    fun delete(id: String) {
        viewModelScope.launch {
            val name = _state.value.agents.firstOrNull { it.id == id }?.displayName ?: "agent"
            try {
                repository.delete(id)
                _state.update { state ->
                    state.copy(
                        agents = state.agents.filterNot { it.id == id },
                        message = "Deleted $name. Its assignments fell back to This Server.",
                    )
                }
            } catch (e: ApiException) {
                _state.update { it.copy(error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(error = e.message ?: "Could not delete the agent.") }
            }
        }
    }

    fun setEnabled(id: String, enabled: Boolean) {
        viewModelScope.launch {
            val name = _state.value.agents.firstOrNull { it.id == id }?.displayName ?: "agent"
            try {
                repository.setEnabled(id, enabled)
                _state.update { state ->
                    state.copy(
                        agents = state.agents.map { if (it.id == id) it.copy(enabled = enabled) else it },
                        message = if (enabled) "Enabled $name." else "Disabled $name.",
                    )
                }
            } catch (e: ApiException) {
                _state.update { it.copy(error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(error = e.message ?: "Could not change the agent.") }
            }
        }
    }

    fun rotateKey(id: String) {
        viewModelScope.launch {
            val name = _state.value.agents.firstOrNull { it.id == id }?.displayName ?: "agent"
            try {
                val key = repository.rotateKey(id)
                _state.update { it.copy(revealedKey = RevealedAgentKey(name, key, rotated = true)) }
            } catch (e: ApiException) {
                _state.update { it.copy(error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(error = e.message ?: "Could not rotate the key.") }
            }
        }
    }

    /** Fetch the authenticated clear key and hand it to the screen for the clipboard. */
    fun copyKey(id: String) {
        viewModelScope.launch {
            try {
                val key = repository.copyKey(id)
                _state.update { it.copy(clipboardText = key, message = "Agent key copied.") }
            } catch (e: ApiException) {
                val message = if (e.isConflict) {
                    "This agent key predates encrypted storage. Rotate the key to store a copy."
                } else {
                    e.userMessage
                }
                _state.update { it.copy(error = message) }
            } catch (e: IOException) {
                _state.update { it.copy(error = e.message ?: "Could not read the agent key.") }
            }
        }
    }

    /** Saved hub keys stay write-only in list responses; copy fetches on demand. */
    fun copyRelayHubKey(id: String) {
        if (id.isBlank()) return
        viewModelScope.launch {
            try {
                val key = relayModeRepository.copyKey(id)
                _state.update { it.copy(clipboardText = key, message = "Relay hub key copied.") }
            } catch (e: ApiException) {
                _state.update { it.copy(error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(error = e.message ?: "Could not read the relay hub key.") }
            }
        }
    }

    fun copyIp(ip: String) {
        if (ip.isBlank()) return
        _state.update { it.copy(clipboardText = ip, message = "Public IP copied.") }
    }

    fun test(id: String) {
        viewModelScope.launch {
            _state.update { it.copy(testingId = id, error = null) }
            try {
                val result = repository.test(id)
                if (result.ok) {
                    val tested = result.agent
                    _state.update { state ->
                        val agents = if (tested != null) {
                            state.agents.map { if (it.id == id) tested else it }
                        } else {
                            state.agents
                        }
                        state.copy(
                            agents = agents,
                            testingId = null,
                            message = String.format(Locale.US, "Connection OK · %.1f ms", result.pingMs),
                        )
                    }
                } else {
                    _state.update {
                        it.copy(
                            testingId = null,
                            error = "Connection failed: ${result.error.ifBlank { "no route to the relay port" }}",
                        )
                    }
                }
            } catch (e: ApiException) {
                Timber.w("agent test failed: %s", e.userMessage)
                _state.update { it.copy(testingId = null, error = e.userMessage) }
            } catch (e: IOException) {
                _state.update {
                    it.copy(testingId = null, error = e.message ?: "Could not test the agent.")
                }
            }
        }
    }

    fun createEgress(body: EgressSaveRequest) {
        viewModelScope.launch {
            _state.update { it.copy(isSaving = true, error = null) }
            try {
                val created = egressesRepository.create(body)
                _state.update {
                    it.copy(
                        egresses = (it.egresses + created).sortedBy { e -> e.displayName.lowercase(Locale.US) },
                        isSaving = false,
                        message = "Added ${created.displayName}.",
                    )
                }
            } catch (e: ApiException) {
                _state.update { it.copy(isSaving = false, error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(isSaving = false, error = e.message ?: "Could not add the egress.") }
            }
        }
    }

    fun updateEgress(id: String, body: EgressSaveRequest) {
        viewModelScope.launch {
            _state.update { it.copy(isSaving = true, error = null) }
            try {
                val updated = egressesRepository.update(id, body)
                _state.update {
                    it.copy(
                        egresses = it.egresses.map { e -> if (e.id == id) updated else e },
                        isSaving = false,
                        message = "Saved ${updated.displayName}.",
                    )
                }
            } catch (e: ApiException) {
                _state.update { it.copy(isSaving = false, error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(isSaving = false, error = e.message ?: "Could not save the egress.") }
            }
        }
    }

    fun deleteEgress(id: String) {
        viewModelScope.launch {
            try {
                egressesRepository.delete(id)
                _state.update {
                    it.copy(
                        egresses = it.egresses.filterNot { e -> e.id == id },
                        message = "Egress deleted.",
                    )
                }
            } catch (e: ApiException) {
                _state.update { it.copy(error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(error = e.message ?: "Could not delete the egress.") }
            }
        }
    }

    fun setEgressEnabled(id: String, enabled: Boolean) {
        viewModelScope.launch {
            try {
                egressesRepository.setEnabled(id, enabled)
                _state.update {
                    it.copy(
                        egresses = it.egresses.map { e -> if (e.id == id) e.copy(enabled = enabled) else e },
                        message = if (enabled) "Egress enabled." else "Egress disabled.",
                    )
                }
            } catch (e: ApiException) {
                _state.update { it.copy(error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(error = e.message ?: "Could not update the egress.") }
            }
        }
    }

    fun testEgress(id: String) {
        viewModelScope.launch {
            _state.update { it.copy(testingEgressId = id, error = null) }
            try {
                val result = egressesRepository.test(id)
                val list = runCatching { egressesRepository.list() }.getOrNull()
                _state.update {
                    it.copy(
                        egresses = list ?: it.egresses,
                        testingEgressId = null,
                        message = if (result.ok) {
                            "Egress online — ${String.format(Locale.US, "%.0f", result.latencyMs)} ms"
                        } else {
                            "Egress test failed — ${result.error.ifBlank { "unreachable" }}"
                        },
                    )
                }
            } catch (e: ApiException) {
                _state.update { it.copy(testingEgressId = null, error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(testingEgressId = null, error = e.message ?: "Egress test failed.") }
            }
        }
    }

    fun setRelayGlobal(enabled: Boolean) {
        viewModelScope.launch {
            try {
                val hubs = relayModeRepository.setGlobal(enabled)
                _state.update { it.copy(relayGlobalEnabled = enabled, relayHubs = hubs) }
            } catch (e: ApiException) {
                _state.update { it.copy(error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(error = e.message ?: "Could not change relay mode.") }
            }
        }
    }

    fun refreshRelayMode() {
        viewModelScope.launch {
            try {
                val hubs = relayModeRepository.list()
                _state.update { state -> state.copy(relayHubs = mergeRelayHubs(hubs, state.relayHubs)) }
            } catch (e: ApiException) {
                _state.update { it.copy(error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(error = e.message ?: "Could not load relay hubs.") }
            }
        }
    }

    /**
     * A hub test is scoped to one card: its outcome lives in `relayTests[id]` so a
     * background catalogue refresh cannot make the message disappear after 10 s.
     */
    fun testRelayHub(id: String) {
        if (id.isBlank()) return
        val hub = _state.value.relayHubs.firstOrNull { it.id == id }
        val server = serverUrlProvider?.current()?.displayName?.takeIf { it.isNotBlank() }
        viewModelScope.launch {
            _state.update { it.copy(relayTestingId = id) }
            try {
                val result = relayModeRepository.testHub(id)
                val host = hostFromHubUrl(hub?.hubUrl.orEmpty())
                val shown = if (result.ok) {
                    result.copy(error = "")
                } else {
                    result.copy(
                        error = friendlyRelayTestError(result.error, host, server)
                            .ifBlank { "The hub test failed." },
                    )
                }
                _state.update { state ->
                    state.copy(
                        relayTestingId = null,
                        relayTests = state.relayTests + (id to shown),
                        relayHubs = state.relayHubs.map { item ->
                            if (item.id != id) {
                                item
                            } else {
                                item.copy(
                                    lastTestMs = if (shown.ok && shown.latencyMs > 0.0) {
                                        shown.latencyMs
                                    } else {
                                        item.lastTestMs
                                    },
                                    lastTestError = if (shown.ok) "" else shown.error.ifBlank { item.lastTestError },
                                )
                            }
                        },
                    )
                }
            } catch (e: ApiException) {
                storeRelayTestFailure(id, relayTestFailureMessage(e, hub, server))
            } catch (e: IOException) {
                storeRelayTestFailure(id, relayTestFailureMessage(e, hub, server))
            }
        }
    }

    private fun storeRelayTestFailure(id: String, message: String) {
        _state.update { state ->
            state.copy(
                relayTestingId = null,
                relayTests = state.relayTests + (
                    id to RelayModeTestResponse(ok = false, error = message)
                    ),
                relayHubs = state.relayHubs.map { hub ->
                    if (hub.id == id) hub.copy(lastTestError = message) else hub
                },
            )
        }
    }

    fun deleteRelayHub(id: String) {
        if (id.isBlank()) return
        viewModelScope.launch {
            try {
                val hubs = relayModeRepository.delete(id)
                _state.update { it.copy(relayHubs = hubs, message = "Relay hub removed.") }
            } catch (e: ApiException) {
                _state.update { it.copy(error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(error = e.message ?: "Could not remove the relay hub.") }
            }
        }
    }

    /** The agent key is the only credential: blank keeps a saved key, but any
     * entered key must be id:secret, and an enabled hub needs URL plus a key. */
    private fun relayHubSaveError(
        enabled: Boolean,
        hubUrl: String,
        key: String,
        savedKey: Boolean,
    ): String? = when {
        hubUrl.isBlank() -> "Hub URL is required."
        key.isNotBlank() && key.split(":", limit = 2).let {
            it.size != 2 || it[0].isBlank() || it[1].isBlank()
        } -> "Agent key must be the id:secret value from the hub."
        enabled && key.isBlank() && !savedKey ->
            "An agent key (id:secret) is required when relay mode is enabled."
        else -> null
    }

    fun saveRelayHub(
        id: String,
        name: String,
        enabled: Boolean,
        hubUrl: String,
        agentKey: String,
    ) {
        val key = agentKey.trim()
        val savedKey = _state.value.relayHubs.firstOrNull { it.id == id }?.agentKeySet == true
        val validationError = relayHubSaveError(enabled, hubUrl, key, savedKey)
        if (validationError != null) {
            _state.update { it.copy(error = validationError) }
            return
        }
        viewModelScope.launch {
            _state.update { it.copy(relaySavingId = id.ifBlank { "new" }, error = null) }
            try {
                val hubs = relayModeRepository.save(
                    id = id,
                    name = name,
                    enabled = enabled,
                    hubUrl = hubUrl.trim(),
                    agentKey = agentKey.trim(),
                )
                _state.update {
                    it.copy(
                        relayHubs = hubs,
                        relaySavingId = null,
                        message = if (enabled) "Relay hub saved." else "Relay hub disabled.",
                    )
                }
            } catch (e: ApiException) {
                _state.update { it.copy(relaySavingId = null, error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(relaySavingId = null, error = e.message ?: "Could not save the relay hub.") }
            }
        }
    }}

@Suppress("ReturnCount")
private fun parseAgentKey(raw: String): Pair<String, String>? {
    val parts = raw.trim().split(":", limit = 2)
    if (parts.size != 2) return null
    val id = parts[0].trim()
    val secret = parts[1].trim()
    if (id.isBlank() || secret.isBlank()) return null
    if (id.length > MaxAgentKeyIdLength || secret.length > MaxAgentKeySecretLength) return null
    if (!agentKeyIdRegex.matches(id)) return null
    if (secret.any { it.isWhitespace() || it == ':' }) return null
    return id to secret
}

/**
 * Count the domains that resolve to each agent: direct assignments first, then a
 * service default for every domain that has no direct assignment. `__local__` and
 * `__inherit__` are choices, not agent ids.
 */
private fun assignmentCounts(rules: RuleLists): Map<String, Int> {
    val domains = mutableMapOf<String, MutableSet<String>>()
    fun add(agentId: String, domain: String) {
        if (agentId.isBlank() || agentId == "__local__" || agentId == "__inherit__") return
        domains.getOrPut(agentId) { mutableSetOf() }.add(domain.normalizedDomain())
    }
    rules.domainAgents.forEach { (pattern, agentId) -> add(agentId, pattern) }
    rules.serviceAgents.forEach { (serviceId, agentId) ->
        rules.domainServices.forEach { (domain, sid) ->
            if (sid != serviceId) return@forEach
            val key = domain.normalizedDomain()
            if (rules.domainAgents.containsKey(key)) return@forEach
            add(agentId, key)
        }
    }
    return domains.mapValues { (_, set) -> set.size }
}

/** Service names whose default relay points at each agent. */
private fun serviceDefaults(rules: RuleLists): Map<String, List<String>> {
    val out = mutableMapOf<String, MutableList<String>>()
    rules.serviceAgents.forEach { (serviceId, agentId) ->
        if (agentId.isBlank() || agentId == "__local__" || agentId == "__inherit__") return@forEach
        out.getOrPut(agentId) { mutableListOf() }.add(rules.services[serviceId] ?: serviceId)
    }
    return out.mapValues { (_, names) -> names.distinct().sorted() }
}
