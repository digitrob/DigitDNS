package com.digitrob.digitdns.ui.stream

import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import com.digitrob.digitdns.core.network.ApiException
import com.digitrob.digitdns.core.notifications.QueryEvent
import com.digitrob.digitdns.data.AppPreferences
import com.digitrob.digitdns.data.RulesRepository
import com.digitrob.digitdns.data.stream.LiveQueryStream
import com.digitrob.digitdns.data.stream.StreamStatus
import com.digitrob.digitdns.domain.model.RuleList
import com.digitrob.digitdns.ui.components.RouteAction
import dagger.hilt.android.lifecycle.HiltViewModel
import kotlinx.coroutines.Job
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import kotlinx.coroutines.isActive
import kotlinx.coroutines.delay
import timber.log.Timber
import javax.inject.Inject
import java.util.Locale

/** The action filter the log chip/dropdown selects. */
enum class ActionFilter { All, Proxy, Direct, Block }

/** How the log orders its rows. */
enum class LogSort { Newest, Oldest }

data class LiveQueryLogUiState(
    /** Every buffered query, newest first, unfiltered — the source the view derives from. */
    val buffer: List<QueryEvent> = emptyList(),
    /** The buffer frozen at the moment pause was pressed; shown while paused. */
    val pausedBuffer: List<QueryEvent>? = null,
    val actionFilter: ActionFilter = ActionFilter.All,
    val search: String = "",
    val hideLanReverse: Boolean = true,
    val sort: LogSort = LogSort.Newest,
    val paused: Boolean = false,
    val status: StreamStatus = StreamStatus.IDLE,
    /** Drives the pull-to-refresh indicator while a manual refresh re-anchors the feed. */
    val isRefreshing: Boolean = false,
    /** Increments on reload/refresh so the screen can scroll back to the top. */
    val refreshTick: Int = 0,
    /** A one-shot message for the last quick action, shown as a snackbar. */
    val message: String? = null,
    /** Every configured routing pattern; the quick-action menu preselects from this. */
    val patterns: Set<String> = emptySet(),
    /**
     * Rules saved from this log during the current session, keyed by query id.
     * A marker is separate from [QueryEvent.action]: the historical answer is
     * never rewritten.
     */
    val changedQueries: Map<String, QueryActionChange> = emptyMap(),
) {
    /** The source list respecting pause: frozen while paused, live otherwise. */
    val source: List<QueryEvent> get() = pausedBuffer ?: buffer

    /** The marker shown beside this row's historical action badge, if any. */
    fun changeFor(event: QueryEvent): QueryActionChange? = event.actionChange(changedQueries)

    /** The rows after search + action filter + sort, ready to render. */
    val visible: List<QueryEvent>
        get() {
            val needle = search.trim().lowercase(Locale.ROOT)
            val filtered = source.asSequence()
                .filter { !hideLanReverse || !isPrivateReverseDomain(it.domain) }
                .filter { matchesAction(it) }
                .filter { needle.isEmpty() || it.domain.lowercase(Locale.ROOT).contains(needle) }
                .toList()
            return if (sort == LogSort.Newest) filtered else filtered.asReversed()
        }

    private fun matchesAction(event: QueryEvent): Boolean =
        actionMatchesFilter(event.action, actionFilter)
}

/**
 * The Live Query Log.
 *
 * It does not open its own socket: it holds a reference on the shared
 * [LiveQueryStream] while it is on screen — the same stream the notification service
 * uses — and derives its rows from the stream's capped buffer. Pause is a *view*
 * concern: the stream keeps buffering underneath, and pause freezes the snapshot the
 * operator is reading so rows do not shift under their finger; resuming drops the
 * freeze and the current buffer shows.
 *
 * Quick actions (Proxy/Block/Direct/Remove) edit the server's rule lists, so they go
 * through [RulesRepository]; the log itself is read-only.
 */
@HiltViewModel
@Suppress("TooGenericExceptionCaught")
class LiveQueryLogViewModel @Inject constructor(
    private val liveStream: LiveQueryStream,
    private val rulesRepository: RulesRepository,
    private val preferences: AppPreferences,
) : ViewModel() {

    private val _state = MutableStateFlow(LiveQueryLogUiState())
    val state: StateFlow<LiveQueryLogUiState> = _state.asStateFlow()

    private var queriesJob: Job? = null
    private var statusJob: Job? = null

    init {
        // The quick-action menu preselects the scope a name is already routed with.
        // Best-effort: a failure leaves the menu on Exact, and the action still works.
        viewModelScope.launch {
            runCatching { rulesRepository.load() }
                .onSuccess { lists -> _state.update { it.copy(patterns = lists.managedPatterns) } }
        }
        viewModelScope.launch {
            preferences.liveLogHideLanReverse.collect { enabled ->
                _state.update { it.copy(hideLanReverse = enabled) }
            }
        }
    }

    /**
     * The tab stays in the navigation back stack, so `onCleared` never fires while the
     * operator moves between tabs. Holding the shared stream reference and collecting
     * its buffer there would keep the socket and the log state alive off screen.
     */
    fun onResume() {
        liveStream.start()
        if (queriesJob?.isActive != true) {
            queriesJob = viewModelScope.launch {
                while (isActive) {
                    try {
                        liveStream.queries.collect { queries ->
                            _state.update { it.copy(buffer = queries) }
                        }
                    } catch (e: Exception) {
                        Timber.w(e, "live query collect failed; retrying")
                        delay(COLLECT_RETRY_DELAY_MS)
                    }
                }
            }
        }
        if (statusJob?.isActive != true) {
            statusJob = viewModelScope.launch {
                while (isActive) {
                    try {
                        liveStream.status.collect { status ->
                            _state.update { it.copy(status = status) }
                        }
                    } catch (e: Exception) {
                        Timber.w(e, "live status collect failed; retrying")
                        delay(COLLECT_RETRY_DELAY_MS)
                    }
                }
            }
        }
    }

    fun onPause() {
        queriesJob?.cancel()
        queriesJob = null
        statusJob?.cancel()
        statusJob = null
        liveStream.stop()
    }

    fun onSearchChange(value: String) = _state.update { it.copy(search = value) }
    fun onActionFilterChange(filter: ActionFilter) = _state.update { it.copy(actionFilter = filter) }

    fun setHideLanReverse(enabled: Boolean) {
        _state.update { it.copy(hideLanReverse = enabled) }
        viewModelScope.launch { preferences.setLiveLogHideLanReverse(enabled) }
    }

    fun toggleSort() = _state.update {
        it.copy(sort = if (it.sort == LogSort.Newest) LogSort.Oldest else LogSort.Newest)
    }

    /** Freeze or unfreeze the view. Resuming adopts the current live buffer. */
    fun setPaused(paused: Boolean) = _state.update {
        if (paused) it.copy(paused = true, pausedBuffer = it.buffer) else it.copy(paused = false, pausedBuffer = null)
    }

    /** Empty the shared buffer (and the frozen snapshot and markers, if paused). */
    fun clear() {
        liveStream.clearBuffer()
        _state.update {
            it.copy(
                buffer = emptyList(),
                pausedBuffer = if (it.paused) emptyList() else null,
                changedQueries = emptyMap(),
            )
        }
    }

    fun consumeMessage() = _state.update { it.copy(message = null) }

    /** Update the account label on rows already on screen after an assign/move. */
    fun relabelClient(ip: String, name: String) {
        if (ip.isBlank() || name.isBlank()) return
        fun patch(list: List<QueryEvent>): List<QueryEvent> = list.map {
            if (it.clientIp == ip) it.copy(accountName = name) else it
        }
        _state.update {
            it.copy(
                buffer = patch(it.buffer),
                pausedBuffer = it.pausedBuffer?.let(::patch),
            )
        }
    }

    /**
     * Re-anchor the feed to the live stream: adopt the current buffer and drop any
     * pause/frozen snapshot. The stream keeps running underneath, so a refresh is a
     * view reset, not a reconnect.
     */
    fun reload() {
        liveStream.start()
        _state.update {
            it.copy(
                buffer = liveStream.queries.value,
                paused = false,
                pausedBuffer = null,
                refreshTick = it.refreshTick + 1,
            )
        }
        liveStream.reconnect()
    }

    /**
     * The same re-anchor as [reload], but reached by pulling: the indicator shows
     * briefly so the gesture reads. Delegating to [reload] guarantees pull-to-refresh
     * does exactly what the Reload button does (re-anchor + buffer + scroll tick).
     */
    fun refresh() {
        _state.update { it.copy(isRefreshing = true) }
        reload()
        viewModelScope.launch {
            delay(REFRESH_INDICATOR_MILLIS)
            _state.update { it.copy(isRefreshing = false) }
        }
    }

    /** Apply a quick action to the already-resolved [targets] (e.g. host + `*.host`). */
    fun applyQuickAction(domain: String, action: RouteAction, targets: List<String>) {
        val unique = targets.distinct()
        if (unique.isEmpty()) return
        val joined = unique.joinToString(" + ")
        viewModelScope.launch {
            val result = runCatching { performQuickAction(domain, action, unique) }
            val message = result.fold(
                onSuccess = { (ok, text) -> if (ok) text else "Could not update $joined" },
                onFailure = { e ->
                    Timber.w(e, "quick action failed")
                    (e as? ApiException)?.userMessage ?: "Could not update $joined"
                },
            )
            _state.update { current ->
                val patterns = if (action == RouteAction.Remove) {
                    current.patterns - unique.toSet()
                } else {
                    current.patterns + unique
                }
                val changed = if (result.getOrNull()?.first == true) {
                    markAfterSuccessfulSave(current, domain, action)
                } else {
                    current.changedQueries
                }
                current.copy(message = message, patterns = patterns, changedQueries = changed)
            }
        }
    }

    /**
     * Mark the historical rows after the save is known to have succeeded. Both the
     * live and paused snapshots are considered: an operator who paused to inspect a
     * row must still see the marker after resuming.
     */
    private fun markAfterSuccessfulSave(
        state: LiveQueryLogUiState,
        domain: String,
        action: RouteAction,
    ): Map<String, QueryActionChange> {
        val badge = when (action) {
            RouteAction.Proxy -> "PROXY"
            RouteAction.Block -> "BLOCK"
            RouteAction.Direct -> "DIRECT"
            RouteAction.Remove -> return state.changedQueries
        }
        val events = (state.pausedBuffer.orEmpty() + state.buffer).distinctBy(::queryActionChangeKey)
        return markQueryActionChanges(
            changes = state.changedQueries,
            events = events,
            domain = domain,
            toAction = badge,
            at = System.currentTimeMillis(),
            limit = STREAM_CHANGE_MARKER_LIMIT,
        )
    }

    /** One read-modify-write for the target list, plus the message for the snackbar. */
    private suspend fun performQuickAction(
        domain: String,
        action: RouteAction,
        domains: List<String>,
    ): Pair<Boolean, String> {
        val key = when (action) {
            RouteAction.Proxy -> RuleList.Proxied
            RouteAction.Block -> RuleList.Blocked
            RouteAction.Direct -> RuleList.Direct
            RouteAction.Remove -> null
        }
        val ok = rulesRepository.route(key, rowPatterns(domain), domains)
        val joined = domains.joinToString(" + ")
        val message = when (action) {
            RouteAction.Proxy -> "Proxying $joined"
            RouteAction.Block -> "Blocking $joined"
            RouteAction.Direct -> "Routing $joined direct"
            RouteAction.Remove -> "Removed $joined from proxied"
        }
        return ok to message
    }

    /** What "this row's rule" means: a wildcard row owns itself, a plain host its pair. */
    private fun rowPatterns(domain: String): Set<String> {
        val wildcard = domain.startsWith("*.")
        val base = if (wildcard) domain.removePrefix("*.") else domain
        return if (wildcard) setOf(domain) else setOf(base, "*.$base")
    }

    override fun onCleared() {
        onPause()
        super.onCleared()
    }

    private companion object {
        /** How long the pull-to-refresh spinner lingers, so the gesture reads visibly. */
        const val REFRESH_INDICATOR_MILLIS = 450L

        /** How long to wait before re-subscribing after a failed collect. */
        const val COLLECT_RETRY_DELAY_MS = 1_000L
    }
}
