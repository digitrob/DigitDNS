package com.digitrob.digitdns.core.network

import androidx.compose.runtime.Immutable

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import retrofit2.http.GET
import retrofit2.http.Query

/**
 * The v3 live telemetry surface.
 *
 * `GET /stats` returns the same `LiveStatsResponse` the panel's dashboard tiles read
 * (`internal/service/stats_service.go`). The app renders a subset of it — the tiles a
 * phone screen fits — but the DTO declares the fields it uses, and unknown members
 * are ignored, so the server may add a metric without breaking this client.
 */
interface StatsApi {

    @GET("stats")
    suspend fun live(@Query("range") range: String? = null): LiveStats
}

@Serializable
@Immutable
data class LiveStats(
    @SerialName("total_queries") val totalQueries: Long = 0,
    val qps: Double = 0.0,
    @SerialName("active_relays") val activeRelays: Long = 0,
    @SerialName("total_relays") val totalRelays: Long = 0,
    @SerialName("proxied_active") val proxiedActive: Long = 0,
    @SerialName("proxied_total") val proxiedTotal: Long = 0,
    @SerialName("bytes_sent") val bytesSent: Long = 0,
    @SerialName("bytes_recv") val bytesRecv: Long = 0,
    @SerialName("cache_items") val cacheItems: Int = 0,
    @SerialName("cache_hits") val cacheHits: Long = 0,
    @SerialName("cache_misses") val cacheMisses: Long = 0,
    @SerialName("cache_hit_rate") val cacheHitRate: Double = 0.0,
    @SerialName("cpu_usage_percent") val cpuUsagePercent: Double = 0.0,
    @SerialName("ram_usage_mb") val ramUsageMb: Double = 0.0,
    @SerialName("num_cpu") val numCpu: Int = 0,
    @SerialName("num_goroutines") val numGoroutines: Int = 0,
    @SerialName("speed_in_kbps") val speedInKbps: Double = 0.0,
    @SerialName("speed_out_kbps") val speedOutKbps: Double = 0.0,
    @SerialName("uptime_sec") val uptimeSec: Long = 0,
    @SerialName("system_cpu_percent") val systemCpuPercent: Double = 0.0,
    @SerialName("system_mem_used_mb") val systemMemUsedMb: Double = 0.0,
    @SerialName("system_mem_total_mb") val systemMemTotalMb: Double = 0.0,
    @SerialName("system_mem_percent") val systemMemPercent: Double = 0.0,
    // The per-source rate limiter: how many were dropped, and the limit in force.
    @SerialName("rate_limited") val rateLimited: Long = 0,
    @SerialName("rate_limit_qps") val rateLimitQps: Int = 0,
    // SNI proxy connections that never became relays.
    @SerialName("relays_refused") val relaysRefused: Long = 0,
    // Refusals caused by the per-source penalty box after repeated malformed
    // probes. One scanner can produce thousands of these, so the dashboard
    // subtracts them from the actionable drop count.
    @SerialName("relays_refused_flood") val relaysRefusedFlood: Long = 0,
    @SerialName("relays_unreadable") val relaysUnreadable: Long = 0,
    // QUIC attempts the relay answered at once with a Version Negotiation
    // packet, so the client retried over TCP instead of waiting out its own
    // handshake timeout. A success counter, not a drop counter.
    @SerialName("relays_quic_rejected") val relaysQuicRejected: Long = 0,
    @SerialName("relays_quic_limited") val relaysQuicLimited: Long = 0,
    // Cache serve-stale / background refresh health.
    @SerialName("stale_served") val staleServed: Long = 0,
    @SerialName("refresh_started") val refreshStarted: Long = 0,
    @SerialName("refresh_failed") val refreshFailed: Long = 0,
    @SerialName("refresh_dropped") val refreshDropped: Long = 0,
    // Query service-time distributions: all queries, and cache-misses only.
    val latency: LatencySnapshot = LatencySnapshot(),
    @SerialName("latency_uncached") val latencyUncached: LatencySnapshot = LatencySnapshot(),
    /** The window the two snapshots and the stage figures used. */
    @SerialName("latency_range") val latencyRange: String = "5m",
    @SerialName("upstream_metrics") val upstreamMetrics: UpstreamMetrics = UpstreamMetrics(),
    // The per-upstream rows are already in this response. The dashboard used to
    // poll /upstreams/stats every three seconds as well, doubling the request
    // count for data that had just arrived here.
    val upstreams: List<UpstreamStat>? = null,
) {
    /** Total bytes moved: what the panel's "Live Traffic" footer shows. */
    val totalBytesTransferred: Long get() = bytesSent + bytesRecv
}

/** Service-time percentiles in milliseconds, from `internal/service/latency.go`. */
@Serializable
@Immutable
data class LatencySnapshot(
    val count: Long = 0,
    @SerialName("avg_ms") val avgMs: Double = 0.0,
    @SerialName("p50_ms") val p50Ms: Double = 0.0,
    @SerialName("p95_ms") val p95Ms: Double = 0.0,
    @SerialName("p99_ms") val p99Ms: Double = 0.0,
    @SerialName("max_ms") val maxMs: Double = 0.0,
    @SerialName("peak_ms") val peakMs: Double = 0.0,
    @SerialName("peak_5m_ms") val peak5mMs: Double = 0.0,
    /** The window this snapshot describes (5m/15m/1h/6h/24h). */
    val range: String = "",
    /** Rolling five-minute sample count. -1 means an older server omitted it. */
    @SerialName("window_count") val windowCount: Long = -1,
    @SerialName("window_avg_ms") val windowAvgMs: Double = 0.0,
    @SerialName("since_start_p50_ms") val sinceStartP50Ms: Double = 0.0,
    @SerialName("since_start_p95_ms") val sinceStartP95Ms: Double = 0.0,
    @SerialName("since_start_p99_ms") val sinceStartP99Ms: Double = 0.0,
) {
    /**
     * True when the card's five-minute window has an observation. An older
     * server sends no window_count, so its lifetime count is the fallback.
     */
    val hasData: Boolean get() = if (windowCount >= 0) windowCount > 0 else count > 0
}

/** Query-path counters: why a cache miss needed more than one resolver. */
@Serializable
@Immutable
data class UpstreamMetrics(
    val timeouts: Long = 0,
    val hedges: Long = 0,
    val failovers: Long = 0,
    @SerialName("hedge_losses") val hedgeLosses: Long = 0,
    val coalesced: Long = 0,
)
