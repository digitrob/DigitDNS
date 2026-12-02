package com.digitrob.digitdns.ui.dashboard

import androidx.compose.runtime.Immutable
import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import com.digitrob.digitdns.core.network.ApiException
import com.digitrob.digitdns.core.network.LatencySnapshot
import com.digitrob.digitdns.core.network.LiveStats
import com.digitrob.digitdns.core.network.ResolutionSaveRequest
import com.digitrob.digitdns.core.network.ResolutionSettings
import com.digitrob.digitdns.core.network.StatsSeries
import com.digitrob.digitdns.core.network.StatsSummary
import com.digitrob.digitdns.core.network.StatsTop
import com.digitrob.digitdns.core.network.UpstreamMetrics
import com.digitrob.digitdns.core.network.UpstreamPresetProvider
import com.digitrob.digitdns.core.network.UpstreamStat
import com.digitrob.digitdns.core.network.normalizedResolutionStrategy
import com.digitrob.digitdns.data.AppPreferences
import com.digitrob.digitdns.data.ConnectionStore
import com.digitrob.digitdns.data.DashboardCard
import com.digitrob.digitdns.data.HistoryClock
import com.digitrob.digitdns.data.HistoryRepository
import com.digitrob.digitdns.data.SettingsRepository
import com.digitrob.digitdns.data.StatsRepository
import com.digitrob.digitdns.data.UpstreamsRepository
import com.digitrob.digitdns.data.stream.LiveQueryStream
import com.digitrob.digitdns.data.stream.StreamStatus
import com.digitrob.digitdns.domain.model.HistoryRange
import com.digitrob.digitdns.domain.model.TopDimension
import dagger.hilt.android.lifecycle.HiltViewModel
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.combine
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.drop
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import timber.log.Timber
import java.util.concurrent.atomic.AtomicLong
import javax.inject.Inject

/** The resolver-latency windows the server offers. */
private val LATENCY_RANGES = listOf("5m", "15m", "1h", "6h", "24h")

/** The live window the dashboard shows, derived from the shared stream. */
@Immutable
data class LiveWindow(
    /** Queries in the shared buffer — the recent window, not the all-time counter. */
    val recentQueries: Int = 0,
    /** How many of those were blocked. */
    val blocked: Int = 0,
    val status: StreamStatus = StreamStatus.IDLE,
)

/** The operator's chosen dashboard layout, read from [AppPreferences]. */
@Immutable
data class DashboardLayout(
    val order: List<DashboardCard> = DashboardCard.defaultOrder,
    val disabled: Set<DashboardCard> = DashboardCard.defaultDisabled,
) {
    /** Cards to render, in the saved order, minus the ones switched off. */
    val visible: List<DashboardCard> get() = order.filterNot { it in disabled }
}

/** The aggregate-history cards, loaded at most once per range and refreshed slowly. */
@Immutable
data class HistoryUiState(
    val range: HistoryRange = HistoryRange.LAST_24H,
    val summary: StatsSummary? = null,
    val series: StatsSeries? = null,
    val tops: Map<TopDimension, StatsTop> = emptyMap(),
    val isLoading: Boolean = false,
    /** The server answered 503: history is not available on this install. */
    val unavailable: Boolean = false,
    val error: String? = null,
    val updatedAtEpochMs: Long? = null,
)

private val DashboardCard.isHistory: Boolean
    get() = name.startsWith("HISTORY_")

@Immutable
data class DashboardUiState(
    val stats: LiveStats? = null,
    val upstreams: List<UpstreamStat> = emptyList(),
    /** A rolling window of `qps` readings, oldest first, for the sparkline. */
    val qpsHistory: List<Double> = emptyList(),
    val live: LiveWindow = LiveWindow(),
    val layout: DashboardLayout = DashboardLayout(),
    val history: HistoryUiState = HistoryUiState(),
    /** The install's public address, shown in the dashboard's top box. */
    val serverIp: String = "",
    /** ISO country code for [serverIp], resolved by the server's GeoIP database. */
    val serverCountry: String = "",
    /** The domain this install answers on, when one is configured; empty otherwise. */
    val serverDomain: String = "",
    /** Global resolution defaults and per-domain overrides, when loaded. */
    val resolution: ResolutionSettings? = null,
    /** Selected resolver-latency window: 5m, 15m, 1h, 6h or 24h. */
    val latencyRange: String = "5m",
    /** Last resolver chosen in Single Server mode, remembered across Pool toggles. */
    val lastSingleUpstream: String = "",
    val isLoading: Boolean = false,
    val isRefreshing: Boolean = false,
    val isBenchmarking: Boolean = false,
    val isAdaptiveRunning: Boolean = false,
    /** null until a Force run finishes; true on success, false on failure. */
    val adaptiveRunOk: Boolean? = null,
    /** The server's error message for the last failed Force run, when there was one. */
    val adaptiveRunError: String? = null,
    val error: String? = null,
) {
    /** The cache-miss latency distribution, the one that moves when an upstream slows. */
    val latency: LatencySnapshot get() = stats?.latencyUncached ?: LatencySnapshot()

    /** Failover counters for the resolver latency card footer. */
    val upstreamMetrics: UpstreamMetrics get() = stats?.upstreamMetrics ?: UpstreamMetrics()
}

/**
 * Feeds the dashboard from three sources: the shared live stream for the connection
 * badge, a `/stats` poll for the server's own counters, and a lighter
 * `/upstreams/stats` poll for the resolver racer.
 *
 * The live stream ([LiveQueryStream]) is held while the dashboard is on screen so the
 * status badge reflects the same socket the log and notifications use. The server's
 * aggregate metrics (CPU, RAM, uptime, totals) are not on the stream, so those still
 * poll `/stats`, at the panel's own three-second cadence. Both stop with the ViewModel.
 */
@Suppress("TooManyFunctions", "LongParameterList")
@HiltViewModel
class DashboardViewModel @Inject constructor(
    private val statsRepository: StatsRepository,
    private val upstreamsRepository: UpstreamsRepository,
    private val historyRepository: HistoryRepository,
    private val settingsRepository: SettingsRepository,
    private val liveStream: LiveQueryStream,
    private val appPreferences: AppPreferences,
    connectionStore: ConnectionStore,
) : ViewModel() {

    private val _state = MutableStateFlow(DashboardUiState())
    val state: StateFlow<DashboardUiState> = _state.asStateFlow()

    private var pollJob: Job? = null
    private var historyJob: Job? = null
    private var liveJob: Job? = null

    /** Manual pull-to-refresh, tracked separately from the 3 s polling loop. */
    private var manualRefreshJob: Job? = null
    private var manualRefreshGeneration = 0L
    // A pull-to-refresh can land while the 3 s tick is in flight. Serialising the
    // network section keeps the older response from committing after the newer one.
    private val refreshMutex = Mutex()

    /**
     * Guards [loadServerIp] against a stale landing. Declared before [init] because
     * init calls loadServerIp immediately, and Kotlin initialises fields in textual
     * order — below the init block this would be null on the very first read.
     */
    private val ipLoadGeneration = AtomicLong(0)

    init {
        observeLayout()
        loadServerIp()
        loadResolution()
        observeServerSwitch(connectionStore)
        viewModelScope.launch {
            appPreferences.lastSingleUpstream.collect { address ->
                _state.update { it.copy(lastSingleUpstream = address) }
            }
        }
    }

    /**
     * Start the live work only while the dashboard is actually on screen. The tab
     * destinations are kept in the navigation back stack, so `onCleared` is not a
     * reliable stop: without this the 3 s poll and the SSE reference kept running
     * (and drawing) while the operator was on another tab.
     */
    fun onResume() {
        startPolling()
        observeLiveStream()
        loadHistory()
        // Transport switches in Settings write the same DNSSettings record as
        // the resolver chips. Re-read on return so the chips show the listener
        // state the operator just saved.
        loadResolution()
    }

    fun onPause() {
        pollJob?.cancel()
        pollJob = null
        historyJob?.cancel()
        historyJob = null
        liveJob?.cancel()
        liveJob = null
        manualRefreshJob?.cancel()
        manualRefreshJob = null
        _state.update { it.copy(isRefreshing = false) }
        liveStream.stop()
    }

    /**
     * Refetch the top box when the active install changes. The IP box reads the
     * server's own config, which the 3 s stats tick does not carry — without this a
     * fresh switch shows the previous install's address until the operator pulls.
     * Distinct-until-changed means a mere rename of the active profile does not
     * trigger a refetch; only an actual change of active id does.
     */
    private fun observeServerSwitch(connectionStore: ConnectionStore) {
        viewModelScope.launch {
            connectionStore.activeId
                .distinctUntilChanged()
                .drop(1) // the initial emit is covered by the init-time loadServerIp
                .collect { if (it != null) { loadServerIp(); loadHistory() } }
        }
    }

    /** Mirror the operator's card order and toggles from preferences. */
    private fun observeLayout() {
        viewModelScope.launch {
            combine(appPreferences.dashboardOrder, appPreferences.dashboardDisabled) { order, disabled ->
                DashboardLayout(order = order, disabled = disabled)
            }.collect { layout ->
                val hadNoHistory = !_state.value.layout.visible.any { it.isHistory }
                _state.update { it.copy(layout = layout) }
                // If the operator re-enables a history card after hiding them all,
                // fetch a frame without waiting for the next slow poll.
                if (hadNoHistory && layout.visible.any { it.isHistory } && _state.value.history.summary == null) {
                    loadHistory(background = true)
                }
            }
        }
    }

    /** True when at least one history card is switched on in the saved layout. */
    private fun historyVisible(): Boolean = _state.value.layout.visible.any { it.isHistory }

    /**
     * Load the selected range's summary, series and ranked tables together.
     *
     * Cancelling the previous job on every call keeps a fast range tap from
     * committing an older range after a newer one. A background poll defers to an
     * in-flight load rather than restarting it.
     */
    private fun loadHistory(background: Boolean = false) {
        if (!historyVisible()) return
        if (background && _state.value.history.isLoading) return
        historyJob?.cancel()
        val range = _state.value.history.range
        historyJob = viewModelScope.launch {
            _state.update { it.copy(history = it.history.copy(isLoading = true, error = null)) }
            try {
                val snapshot = historyRepository.load(range)
                val loadedAt = System.currentTimeMillis()
                _state.update { current ->
                    if (current.history.range != range) {
                        current
                    } else {
                        current.copy(
                            history = current.history.copy(
                                summary = snapshot.summary,
                                series = snapshot.series,
                                tops = snapshot.tops,
                                isLoading = false,
                                unavailable = false,
                                error = null,
                                updatedAtEpochMs = loadedAt,
                            ),
                        )
                    }
                }
                HistoryClock.markUpdated(loadedAt)
            } catch (e: ApiException) {
                _state.update { current ->
                    current.copy(
                        history = if (e.httpStatus == 404 || e.httpStatus == 503) {
                            current.history.copy(isLoading = false, unavailable = true, error = null)
                        } else {
                            current.history.copy(isLoading = false, error = e.userMessage)
                        },
                    )
                }
            } catch (e: java.io.IOException) {
                // A dropped poll keeps the last frame; only an explicit refresh
                // surfaces the transport failure.
                Timber.d(e, "history load failed")
                _state.update { current ->
                    current.copy(
                        history = current.history.copy(
                            isLoading = false,
                            error = if (background) current.history.error else (e.message ?: "Could not reach the server."),
                        ),
                    )
                }
            }
        }
    }

    /**
     * Hold a stream reference while the dashboard is on screen and derive the live
     * window from its buffer. The window is recomputed on every buffer change; the
     * stream itself self-throttles, so this is the 1 Hz cadence the panel shows.
     */
    private fun observeLiveStream() {
        if (liveJob?.isActive == true) return
        liveStream.start()
        liveJob = viewModelScope.launch {
            // One combined update per stream change instead of two independent
            // collectors. The live window is small and stable, so Compose skips the
            // recomposition when the count, blocked total and status are unchanged.
            combine(liveStream.queries, liveStream.status) { queries, status ->
                LiveWindow(
                    recentQueries = queries.size,
                    blocked = queries.count { q -> q.action.equals("BLOCK", ignoreCase = true) },
                    status = status,
                )
            }.distinctUntilChanged().collect { live ->
                _state.update { it.copy(live = live) }
            }
        }
    }

    private fun startPolling() {
        pollJob?.cancel()
        pollJob = viewModelScope.launch {
            var tick = 0
            while (isActive) {
                refreshOnce()
                tick++
                // History changes slowly. Ten live ticks (~30 s) is frequent enough
                // for a glance without turning every 3 s poll into seven requests.
                if (tick % HISTORY_EVERY_TICKS == 0) loadHistory(background = true)
                delay(POLL_INTERVAL_MS)
            }
        }
    }

    /** Manual refresh, for pull-to-refresh. */
    fun refresh() {
        // Raise the indicator before the first asynchronous step. The config and
        // resolution reads used to run first, leaving the pull gesture in limbo long
        // enough for the arrow to snap back and then reappear or freeze.
        val generation = ++manualRefreshGeneration
        manualRefreshJob?.cancel()
        _state.update { it.copy(isRefreshing = true) }
        manualRefreshJob = viewModelScope.launch {
            try {
                loadServerIp()
                loadResolution()
                refreshOnce()
                loadHistory()
            } finally {
                // Cancellation while the screen is being torn down must not leave
                // the pull arrow spinning forever. A newer pull owns the flag.
                if (generation == manualRefreshGeneration) {
                    _state.update { it.copy(isRefreshing = false) }
                }
            }
        }
    }

    /** Switch the resolver-latency window and repaint the card from a fresh poll. */
    fun setLatencyRange(range: String) {
        if (range !in LATENCY_RANGES || range == _state.value.latencyRange) return
        _state.update { it.copy(latencyRange = range) }
        viewModelScope.launch { refreshOnce() }
    }

    /** Switch the history window and fetch it, cancelling any in-flight range. */
    fun setHistoryRange(range: HistoryRange) {
        if (_state.value.history.range == range) return
        // The metric tiles read this summary too. Clearing it with the range
        // change prevents a repaint that shows the old range's totals under the
        // new chip while the new aggregate is in flight.
        _state.update {
            it.copy(
                history = it.history.copy(
                    range = range,
                    summary = null,
                    series = null,
                    tops = emptyMap(),
                    updatedAtEpochMs = null,
                ),
            )
        }
        loadHistory()
    }

    /**
     * Read the install's public address for the dashboard's top box. It comes from the
     * server config, which the 3 s stats tick does not carry, so it is fetched on entry
     * and on a manual refresh only — the address does not change under a poll. A failed
     * read is not worth an error banner; the box simply stays hidden until it succeeds.
     *
     * The generation counter is what keeps a switch honest: two loads can be in flight
     * when the active install changes mid-switch, and the slower read of the *previous*
     * server must not land after the newer one and repaint the box with a dead IP. Only
     * the freshest load wins.
     */
    private var resolutionLoading = false
    private var lastResolutionAttemptAt = 0L

    private fun loadResolution() {
        if (resolutionLoading) return
        resolutionLoading = true
        lastResolutionAttemptAt = System.currentTimeMillis()
        viewModelScope.launch {
            try {
                runCatching { settingsRepository.loadResolution() }
                    .onSuccess { loaded -> _state.update { it.copy(resolution = loaded) } }
                    .onFailure { Timber.d(it, "resolution settings load failed; keeping defaults") }
            } finally {
                resolutionLoading = false
            }
        }
    }

    /**
     * The resolution settings carry the upstream list and its encrypted subset. A
     * resolver added on another client (or before this page loaded) must enable the
     * encrypted choice and appear in the pickers without a manual refresh, so reload
     * when the polled pool no longer matches what the settings know.
     */
    private fun syncResolutionWithPool(upstreams: List<UpstreamStat>) {
        val current = _state.value.resolution
        val polled = upstreams.map { it.address }.sorted()
        val now = System.currentTimeMillis()
        when {
            current == null -> {
                // A load that failed at startup used to leave the card permanently
                // on defaults. Retry on the 3 s cadence, throttled to one attempt
                // per 10 s so an unreachable settings endpoint is not hammered.
                if (now - lastResolutionAttemptAt > RESOLUTION_RETRY_MS) loadResolution()
            }
            polled.isEmpty() -> Unit
            polled != current.upstreams.sorted() && now - lastResolutionAttemptAt > RESOLUTION_RETRY_MS -> loadResolution()
            // Adaptive's last-run/current fields change on the server's schedule.
            // Refresh them periodically so the green "current" row follows the
            // scheduler without a manual pull.
            normalizedResolutionStrategy(current.defaultStrategy) == "adaptive" &&
                now - lastResolutionAttemptAt > RESOLUTION_ADAPTIVE_REFRESH_MS -> loadResolution()
        }
    }

    /** Persist the global defaults (and the untouched profile map) and mirror the answer. */
    fun saveResolution(next: ResolutionSettings) {
        // A save built from the default state would post an empty profile map and
        // wipe every per-domain rule. Wait for the real snapshot.
        if (_state.value.resolution == null) {
            _state.update { it.copy(error = "Resolution settings are still loading") }
            loadResolution()
            return
        }
        viewModelScope.launch {
            if (next.defaultUpstream.isNotBlank()) {
                appPreferences.setLastSingleUpstream(next.defaultUpstream)
            }
            runCatching {
                settingsRepository.saveResolution(
                    ResolutionSaveRequest(
                        transport = next.transport,
                        transports = next.transports,
                        defaultUpstream = next.defaultUpstream,
                        defaultStrategy = next.defaultStrategy,
                        adaptiveIntervalMinutes = next.adaptiveIntervalMinutes
                            .takeIf { next.defaultStrategy == "adaptive" },
                        profiles = next.profiles,
                    ),
                )
            }.onSuccess { saved ->
                _state.update { it.copy(resolution = saved) }
            }.onFailure { error ->
                _state.update { it.copy(error = error.message ?: "Could not save the resolution policy") }
            }
        }
    }

    private fun loadServerIp() {
        val generation = ipLoadGeneration.incrementAndGet()
        viewModelScope.launch {
            val bundle = runCatching { settingsRepository.load() }
                .getOrElse {
                    Timber.d(it, "server IP load failed; keeping last value")
                    null
                }
            val server = bundle?.server
            val domain = bundle?.tls?.let { it.domain.ifBlank { it.dotDomain }.trim() }.orEmpty()
            if (server != null && ipLoadGeneration.get() == generation && server.publicIp.isNotBlank()) {
                _state.update {
                    it.copy(
                        serverIp = server.publicIp,
                        serverCountry = server.country,
                        serverDomain = domain,
                    )
                }
            }
        }
    }

    /**
     * One poll: `/stats` (aggregate counters) and `/upstreams/stats` (racer rows).
     * The 3 s tick and a manual pull share this network section; the caller owns
     * the pull indicator so a background tick cannot stop a manual refresh.
     */
    private suspend fun refreshOnce() {
        refreshMutex.withLock {
            refreshOnceLocked()
        }
    }

    private suspend fun refreshOnceLocked() {
        if (_state.value.stats == null) {
            _state.update { it.copy(isLoading = true) }
        }
        try {
            val stats = statsRepository.live(_state.value.latencyRange)
            // Current hubs carry the upstream rows in /stats. Keep the separate
            // read as a fallback for a hub that predates that field, so an older
            // server still renders its resolver list.
            val upstreams = stats.upstreams ?: runCatching { upstreamsRepository.stats() }
                .getOrElse {
                    Timber.d(it, "upstream stats poll failed; keeping last rows")
                    _state.value.upstreams
                }
            // Keep the same upstreams instance when nothing moved: Compose then skips
            // recomposing the resolver card (and its rows) on a tick that changed
            // nothing, which is the common case at 3 s cadence.
            val newUpstreams = if (upstreams == _state.value.upstreams) _state.value.upstreams else upstreams
            val current = _state.value
            val nextQps = pushQps(current.qpsHistory, stats.qps)
            // A quiet install changes nothing between ticks. Committing an equal
            // state still wakes every Compose collector, so skip it unless a
            // loading flag or an error needs clearing.
            val unchanged = stats == current.stats &&
                newUpstreams === current.upstreams &&
                nextQps == current.qpsHistory
            if (unchanged) {
                if (current.isLoading || current.error != null) {
                    _state.update { it.copy(isLoading = false, error = null) }
                }
            } else {
                _state.update {
                    it.copy(
                        stats = stats,
                        upstreams = newUpstreams,
                        qpsHistory = nextQps,
                        isLoading = false,
                        error = null,
                    )
                }
            }
            syncResolutionWithPool(upstreams)
        } catch (e: ApiException) {
            _state.update { it.copy(isLoading = false, error = e.userMessage) }
        } catch (e: java.io.IOException) {
            // A dropped poll is not worth an error banner over good numbers already on
            // screen; keep the last reading and try again on the next tick. It is still
            // logged, so a persistently unreachable install leaves a trail.
            Timber.d(e, "stats poll failed; keeping last reading")
            _state.update { it.copy(isLoading = false) }
        }
    }

    /** Kick off a fresh latency benchmark; the racer refreshes as probes land. */
    fun benchmarkUpstreams() {
        if (_state.value.isBenchmarking) return
        viewModelScope.launch {
            _state.update { it.copy(isBenchmarking = true) }
            try {
                upstreamsRepository.benchmark()
                // The server returns probes as they land, so refresh immediately and then
                // poll at a tighter cadence than the dashboard's 3 s tick, stopping early
                // once the racer's latency signature stops changing.
                var lastSignature: String? = null
                repeat(BENCHMARK_FOLLOW_UPS) {
                    delay(BENCHMARK_STEP_MS)
                    val upstreams = runCatching { upstreamsRepository.stats() }.getOrNull()
                    if (upstreams != null) {
                        _state.update { it.copy(upstreams = upstreams) }
                        val signature = upstreams.joinToString("|") { "%.1f".format(it.latencyMs) }
                        if (signature == lastSignature) return@launch
                        lastSignature = signature
                    }
                }
            } catch (e: ApiException) {
                _state.update { it.copy(error = e.userMessage) }
            } catch (e: java.io.IOException) {
                Timber.d(e, "benchmark failed")
            } finally {
                _state.update { it.copy(isBenchmarking = false) }
            }
        }
    }

    /**
     * Force one Adaptive benchmark/selection cycle. The server runs it
     * synchronously and returns the updated settings, so the card's last-run
     * line and the selected resolver update without waiting for the interval.
     */
    fun runAdaptiveNow() {
        if (_state.value.isAdaptiveRunning) return
        viewModelScope.launch {
            _state.update {
                it.copy(isAdaptiveRunning = true, adaptiveRunOk = null, adaptiveRunError = null)
            }
            try {
                val saved = settingsRepository.runAdaptive()
                // Apply the resolver choice and the racer rows from the same
                // response. The separate stats endpoint is cached for a second,
                // so its first answer can still describe the pre-switch pool.
                val freshRows = saved.upstreamStats
                _state.update {
                    it.copy(
                        resolution = saved,
                        upstreams = if (freshRows.isNotEmpty()) freshRows else it.upstreams,
                        adaptiveRunOk = true,
                    )
                }
                if (freshRows.isEmpty()) {
                    runCatching { upstreamsRepository.stats() }
                        .onSuccess { upstreams -> _state.update { it.copy(upstreams = upstreams) } }
                }
            } catch (e: ApiException) {
                _state.update { it.copy(adaptiveRunOk = false, adaptiveRunError = e.userMessage) }
            } catch (e: java.io.IOException) {
                Timber.d(e, "adaptive check failed")
                _state.update { it.copy(adaptiveRunOk = false) }
            } finally {
                _state.update { it.copy(isAdaptiveRunning = false) }
            }
        }
    }

    /** The shared public-provider catalogue for the racer card's add dropdown. */
    suspend fun loadUpstreamPresets(): List<UpstreamPresetProvider>? = try {
        upstreamsRepository.presets()
    } catch (e: ApiException) {
        Timber.d(e, "upstream presets failed")
        null
    } catch (e: java.io.IOException) {
        Timber.d(e, "upstream presets failed")
        null
    }

    /** Add an upstream by address, then refresh the racer. */
    suspend fun addUpstream(address: String): String? = try {
        upstreamsRepository.add(address.trim())
        val upstreams = runCatching { upstreamsRepository.stats() }
            .getOrElse {
                Timber.d(it, "upstream stats poll failed after add")
                _state.value.upstreams
            }
        _state.update { it.copy(upstreams = upstreams) }
        loadResolution()
        syncResolutionWithPool(upstreams)
        null
    } catch (e: ApiException) {
        e.userMessage
    } catch (e: java.io.IOException) {
        Timber.d(e, "add upstream failed")
        "Could not reach the server."
    }

    /** Remove an upstream by address, then refresh the racer. */
    suspend fun removeUpstream(address: String): String? = try {
        upstreamsRepository.remove(address)
        val upstreams = runCatching { upstreamsRepository.stats() }
            .getOrElse {
                Timber.d(it, "upstream stats poll failed after remove")
                _state.value.upstreams.filterNot { it.address == address }
            }
        _state.update { it.copy(upstreams = upstreams) }
        loadResolution()
        syncResolutionWithPool(upstreams)
        null
    } catch (e: ApiException) {
        e.userMessage
    } catch (e: java.io.IOException) {
        Timber.d(e, "remove upstream failed")
        "Could not reach the server."
    }

    override fun onCleared() {
        onPause()
        super.onCleared()
    }

    private companion object {
        /** Three seconds: the panel's own dashboard poll cadence. */
        const val POLL_INTERVAL_MS = 3_000L
        /** Fetch history every tenth live tick (~30 s), not on every tick. */
        const val HISTORY_EVERY_TICKS = 10
        /** Do not hammer a failing settings endpoint; one retry per ten seconds. */
        const val RESOLUTION_RETRY_MS = 10_000L
        /** Adaptive's server-side choice changes on its own schedule; refresh it periodically. */
        const val RESOLUTION_ADAPTIVE_REFRESH_MS = 30_000L
        const val QPS_HISTORY_POINTS = 60
        const val BENCHMARK_FOLLOW_UPS = 8
        const val BENCHMARK_STEP_MS = 800L

        /** Append a reading, keeping only the trailing window. */
        fun pushQps(history: List<Double>, value: Double): List<Double> =
            (history + value).takeLast(QPS_HISTORY_POINTS)
    }
}
