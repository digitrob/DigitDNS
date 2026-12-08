package com.digitrob.digitdns.ui.clients

import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import com.digitrob.digitdns.core.network.ApiException
import com.digitrob.digitdns.core.network.ClientUpdateRequest
import com.digitrob.digitdns.data.AccessRepository
import com.digitrob.digitdns.data.ClientsRepository
import com.digitrob.digitdns.data.ConfigRepository
import com.digitrob.digitdns.data.ConnectionStore
import com.digitrob.digitdns.domain.model.Client
import com.digitrob.digitdns.domain.model.ClientAction
import com.digitrob.digitdns.domain.model.ClientExpiry
import com.digitrob.digitdns.domain.model.HistoryRange
import dagger.hilt.android.lifecycle.HiltViewModel
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.Job
import kotlinx.coroutines.async
import kotlinx.coroutines.delay
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.launch
import java.io.IOException
import javax.inject.Inject
import java.util.Locale

/** Minimum time the pull-to-refresh indicator stays visible for a pull. */
private const val MIN_REFRESH_INDICATOR_MS = 650L

data class ClientsUiState(
    val clients: List<Client> = emptyList(),
    val query: String = "",
    /** The first load, when there is nothing to show yet. */
    val isLoading: Boolean = false,
    /** A user pull, which alone may show the pull-to-refresh indicator. */
    val isRefreshing: Boolean = false,
    val error: String? = null,
    val allowAll: Boolean = false,
    /** Origin subscriber links are built on (config's subscription_origin, or the install). */
    val origin: String = "",
    /** The address the bot card prints as the subscriber's primary DNS. */
    val dnsAddress: String = "",
    /** The client a quick action is currently running for, so its row can show a spinner. */
    val busyId: String? = null,
    /** A transient result of a quick action, shown as a toast over the list. */
    val message: String? = null,
    /** Historical range whose per-account query counts the list shows. */
    val queryRange: HistoryRange = HistoryRange.LAST_24H,
    /** Query counts for [queryRange], keyed by client ID. */
    val queryCounts: Map<String, Long> = emptyMap(),
    /** LAN devices found for [queryRange], keyed by client ID. */
    val deviceCounts: Map<String, Int> = emptyMap(),
    /** True when the stored client leaderboard was clipped and some counts are approximate. */
    val queryCountsApproximate: Boolean = false,
    /** True when history is disabled, anonymised, or could not be read. */
    val queryCountsUnavailable: Boolean = false,
) {
    /** The clients after the search box is applied. */
    val filtered: List<Client>
        get() = if (query.isBlank()) {
            clients
        } else {
            val needle = query.trim().lowercase(Locale.ROOT)
            clients.filter { client ->
                client.name.lowercase(Locale.ROOT).contains(needle) ||
                    client.id.lowercase(Locale.ROOT).contains(needle) ||
                    client.allowedIps.any { it.lowercase(Locale.ROOT).contains(needle) }
            }
        }
}

/** Lists and searches clients. Mutations are delegated to the detail screen's VM. */
@HiltViewModel
class ClientsViewModel @Inject constructor(
    private val clientsRepository: ClientsRepository,
    private val configRepository: ConfigRepository,
    private val connectionStore: ConnectionStore,
    private val accessRepository: AccessRepository,
) : ViewModel() {

    private val _state = MutableStateFlow(ClientsUiState())
    val state: StateFlow<ClientsUiState> = _state.asStateFlow()

    /** The in-flight refresh, replaced when a newer one starts. */
    private var refreshJob: Job? = null

    /**
     * Identifies the current refresh. A cancelled job still runs its finally
     * block; without this token it would clear the pull-to-refresh indicator
     * belonging to the job that replaced it.
     */
    private var refreshGeneration = 0L

    init {
        refresh()
    }

    /**
     * Reload the list and the link origin.
     *
     * Only [userInitiated] refreshes raise [ClientsUiState.isRefreshing]. Background
     * reloads (returning to the tab, closing a popup, a mutation elsewhere) replace the
     * data silently: a spinner appearing while the operator is reading makes the
     * screen look like it reloaded for no reason.
     */
    fun refresh(userInitiated: Boolean = false) {
        // A silent tick must never cancel a pull the operator is holding. Let the
        // user-initiated refresh own the indicator until it finishes.
        if (!userInitiated && (_state.value.isRefreshing || _state.value.isLoading)) return
        val generation = ++refreshGeneration
        val startedAt = System.currentTimeMillis()
        refreshJob?.cancel()
        refreshJob = viewModelScope.launch {
            _state.update {
                it.copy(
                    isLoading = it.clients.isEmpty(),
                    isRefreshing = userInitiated,
                )
            }
            try {
                loadClients(generation, _state.value.queryRange)
                // A LAN-sized roster often answers in under a frame. Hold the
                // indicator briefly so a pull reads as a refresh rather than a
                // flicker; the spinner is genuinely animating during this window.
                if (userInitiated && generation == refreshGeneration) {
                    val elapsed = System.currentTimeMillis() - startedAt
                    if (elapsed < MIN_REFRESH_INDICATOR_MS) {
                        delay(MIN_REFRESH_INDICATOR_MS - elapsed)
                    }
                }
            } catch (e: ApiException) {
                _state.update { it.copy(error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(error = e.message ?: "Could not load users.") }
            } finally {
                // Cancellation and both failure paths land here, so neither indicator
                // can be left spinning after a refresh that did not finish. Only the
                // current generation may clear them: an older job's finally must not
                // stop the indicator of the pull that replaced it.
                if (generation == refreshGeneration) {
                    _state.update { it.copy(isLoading = false, isRefreshing = false) }
                }
            }
        }
    }


    private suspend fun loadClients(generation: Long, range: HistoryRange) {
        // The visible list and its query counts are the refresh. The link origin
        // and DNS address are secondary chrome; fetching them in the same scope
        // made the indicator wait on two endpoints nobody was looking at.
        val countsDeferred = viewModelScope.async {
            runCatching { clientsRepository.queryCounts(range.wire) }.getOrNull()
        }
        try {
            val snapshot = clientsRepository.listAll()
            if (generation != refreshGeneration) return
            _state.update {
                it.copy(
                    clients = snapshot.clients,
                    allowAll = snapshot.allowAll,
                    isLoading = false,
                    error = null,
                )
            }
            val counts = countsDeferred.await()
            if (generation != refreshGeneration) return
            if (_state.value.queryRange == range) {
                _state.update {
                    it.copy(
                        queryCounts = counts?.counts ?: emptyMap(),
                        deviceCounts = counts?.deviceCounts ?: emptyMap(),
                        queryCountsApproximate = counts?.approximate ?: false,
                        queryCountsUnavailable = counts == null || counts.unavailable,
                    )
                }
            }
        } finally {
            countsDeferred.cancel()
        }

        // Populate the subscription links once the indicator has been released.
        viewModelScope.launch {
            val config = runCatching { configRepository.config() }.getOrNull()
            val connection = runCatching { connectionStore.active() }.getOrNull()
            if (generation != refreshGeneration) return@launch
            val origin = config?.subscriptionOrigin?.takeIf { it.isNotBlank() }
                ?: connection?.publicOrigin.orEmpty()
            val dnsAddress = config?.server?.publicIp
                ?.takeIf { it.isNotBlank() && it != "127.0.0.1" && it != "0.0.0.0" }
                ?: connection?.host.orEmpty()
            _state.update {
                it.copy(origin = origin, dnsAddress = dnsAddress)
            }
        }
    }

    /**
     * Switch the historical range whose per-account counts the list shows.
     *
     * Only the counts are fetched; the client snapshot already on screen stays,
     * so the rows do not jump while the operator compares ranges.
     */
    fun setQueryRange(range: HistoryRange) {
        if (_state.value.queryRange == range) return
        _state.update {
            it.copy(
                queryRange = range,
                queryCounts = emptyMap(),
                deviceCounts = emptyMap(),
                queryCountsApproximate = false,
                queryCountsUnavailable = false,
            )
        }
        viewModelScope.launch {
            // A failed range request only means the counts cannot be shown. It
            // must not surface as a client-level error: an older server answers
            // /clients/query_counts through /clients/{id}, and its "no client
            // with that id" is not an error the operator can act on.
            val data = runCatching { clientsRepository.queryCounts(range.wire) }.getOrNull()
            if (_state.value.queryRange != range) return@launch
            _state.update {
                if (data == null) {
                    it.copy(
                        queryCounts = emptyMap(),
                        deviceCounts = emptyMap(),
                        queryCountsApproximate = false,
                        queryCountsUnavailable = true,
                    )
                } else {
                    it.copy(
                        queryCounts = data.counts,
                        deviceCounts = data.deviceCounts,
                        queryCountsApproximate = data.approximate,
                        queryCountsUnavailable = data.unavailable,
                    )
                }
            }
        }
    }

    /** Extend one client from the list, the panel's "+30 Days" quick action. */
    fun renew(client: Client, days: Int) {
        if (_state.value.busyId != null) return
        _state.update { it.copy(busyId = client.id, error = null) }
        viewModelScope.launch {
            try {
                clientsRepository.runAction(client.id, ClientAction.Renew(days))
                val snapshot = clientsRepository.listAll()
                _state.update {
                    it.copy(
                        clients = snapshot.clients,
                        allowAll = snapshot.allowAll,
                        busyId = null,
                        message = "Extended ${client.name.ifBlank { client.id }} by $days days.",
                    )
                }
            } catch (e: ApiException) {
                _state.update { it.copy(busyId = null, error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(busyId = null, error = e.message ?: "Could not renew the user.") }
            }
        }
    }

    /**
     * Enable or disable one client from the row's pause/play button.
     *
     * The mutation and the list refresh are the same shape as renew: one action,
     * then a fresh snapshot so the status badge and the button icon flip together.
     */
    fun toggle(client: Client) {
        if (_state.value.busyId != null) return
        _state.update { it.copy(busyId = client.id, error = null) }
        viewModelScope.launch {
            try {
                val enabled = !client.enabled
                clientsRepository.runAction(client.id, ClientAction.Toggle(enabled))
                val snapshot = clientsRepository.listAll()
                _state.update {
                    it.copy(
                        clients = snapshot.clients,
                        allowAll = snapshot.allowAll,
                        busyId = null,
                        message = "${client.name.ifBlank { client.id }} ${if (enabled) "enabled" else "disabled"}.",
                    )
                }
            } catch (e: ApiException) {
                _state.update { it.copy(busyId = null, error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(busyId = null, error = e.message ?: "Could not update the user.") }
            }
        }
    }

    /**
     * Choose the pictogram shown beside this account in the roster. The list
     * refresh is the same shape as [toggle]: one write, then a fresh snapshot so
     * the row's glyph changes without a second tap.
     */
    fun setIcon(client: Client, icon: String) {
        if (_state.value.busyId != null) return
        val previous = client.icon
        // Patch the one row instead of re-listing the roster: the icon is the
        // only field that changed, and a full refresh would discard any unsaved
        // inline edit elsewhere on the screen.
        _state.update { state ->
            state.copy(
                busyId = client.id,
                error = null,
                clients = state.clients.map { if (it.id == client.id) it.copy(icon = icon) else it },
            )
        }
        viewModelScope.launch {
            try {
                clientsRepository.setIcon(client.id, icon)
                _state.update { it.copy(busyId = null) }
            } catch (e: ApiException) {
                _state.update { state ->
                    state.copy(
                        busyId = null,
                        error = e.userMessage,
                        clients = state.clients.map { if (it.id == client.id) it.copy(icon = previous) else it },
                    )
                }
            } catch (e: IOException) {
                _state.update { state ->
                    state.copy(
                        busyId = null,
                        error = e.message ?: "Could not save the pictogram.",
                        clients = state.clients.map { if (it.id == client.id) it.copy(icon = previous) else it },
                    )
                }
            }
        }
    }

    /**
     * Clear the expiry on one client, the list's infinity quick action.
     *
     * The API has no "make lifetime" action: the zero timestamp on `expires_at` is the
     * contract, shared with the detail form's blank-expiry path.
     */
    fun makeLifetime(client: Client) {
        if (_state.value.busyId != null || client.expiresAt == null) return
        _state.update { it.copy(busyId = client.id, error = null) }
        viewModelScope.launch {
            try {
                clientsRepository.update(
                    client.id,
                    ClientUpdateRequest(expiresAt = ClientExpiry.NEVER),
                )
                val snapshot = clientsRepository.listAll()
                _state.update {
                    it.copy(
                        clients = snapshot.clients,
                        allowAll = snapshot.allowAll,
                        busyId = null,
                        message = "${client.name.ifBlank { client.id }} now expires never.",
                    )
                }
            } catch (e: ApiException) {
                _state.update { it.copy(busyId = null, error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(busyId = null, error = e.message ?: "Could not clear the expiry.") }
            }
        }
    }

    /** Delete one client from the list, reached via the row's swipe-to-delete. */
    fun delete(client: Client) {
        if (_state.value.busyId != null) return
        _state.update { it.copy(busyId = client.id, error = null) }
        viewModelScope.launch {
            try {
                clientsRepository.delete(client.id)
                val snapshot = clientsRepository.listAll()
                _state.update {
                    it.copy(
                        clients = snapshot.clients,
                        allowAll = snapshot.allowAll,
                        busyId = null,
                        message = "Deleted ${client.name.ifBlank { client.id }}.",
                    )
                }
            } catch (e: ApiException) {
                _state.update { it.copy(busyId = null, error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(busyId = null, error = e.message ?: "Could not delete the user.") }
            }
        }
    }

    fun onAccessModeChange(allowAll: Boolean) {
        val previous = _state.value.allowAll
        _state.update { it.copy(allowAll = allowAll) }
        viewModelScope.launch {
            try {
                accessRepository.setMode(allowAll)
            } catch (e: ApiException) {
                _state.update { it.copy(allowAll = previous, error = e.userMessage) }
            } catch (e: IOException) {
                _state.update { it.copy(allowAll = previous, error = e.message ?: "Could not change access mode.") }
            }
        }
    }

    fun dismissMessage() = _state.update { it.copy(message = null) }

    fun onQueryChange(value: String) = _state.update { it.copy(query = value) }
}
