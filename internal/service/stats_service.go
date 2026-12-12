package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"digitdns/internal/aggregate"
	"digitdns/internal/database"
	"digitdns/internal/safego"
	"digitdns/internal/sysmetrics"
)

type StatsService struct {
	db           *database.DB
	startedAt    time.Time
	totalQueries atomic.Uint64
	logCounter   atomic.Uint64
	telemetryMu  sync.Mutex // guards qps window, speeds & cached runtime metrics
	qpsWindow    [10]uint64
	qpsIndex     int
	qpsRate      float64
	cachedRAMMB  float64
	cachedSysMB  float64
	cachedCPUPct float64
	// System-wide (machine) metrics, sampled once per second by telemetryLoop so
	// GetLiveStats (1 Hz per dashboard) does not read /proc on every call.
	cachedSysCPUPct     float64
	cachedSysMemUsedMB  float64
	cachedSysMemTotalMB float64
	cachedSysMemPct     float64
	numGoroutines       int
	numCPU              int
	speedInKBps         float64
	speedOutKBps        float64
	lastBytesSent       uint64
	lastBytesRecv       uint64
	// Relay counters are process-lifetime totals. telemetryLoop differences them
	// once a second and feeds the delta to the 90-day aggregate, so historical
	// cards can answer for the selected range without replaying every relay.
	lastRelayConnections  uint64
	lastProxiedRelays     uint64
	lastRelayRefused      uint64
	lastRelayUnreadable   uint64
	lastRelayQUICRejected uint64
	lastRelayBytesSent    uint64
	lastRelayBytesRecv    uint64
	lastRateLimited       uint64
	relaySampleReady      bool
	// recentLogs is a lock-free ring of immutable snapshots. A slot is published
	// with atomic.Pointer.Store only after the writer has claimed its sequence
	// number, so readers can never see a partly written item and two writers can
	// never race on the same struct field. The sequence travels with the item so
	// a clear can exclude old entries without zeroing slots under a writer.
	recentLogs [recentLogsCap]atomic.Pointer[recentLogEntry]
	// recentLogSeq is the number of items ever accepted. Add() claims the slot;
	// recentLogClear records the seq at the last Clear so old slots are skipped
	// without zeroing them under a concurrent writer.
	recentLogSeq   atomic.Uint64
	recentLogClear atomic.Uint64
	// sseSubscribers counts open live-log streams. It is read on the query path
	// to skip JSON encoding and fan-out when no dashboard is watching; the map
	// itself is only consulted when the count says there is someone to send to.
	sseSubscribers atomic.Int64
	// lastLiveLogViewer is the Unix-nano time of the last live-log read (an SSE
	// subscribe or the recent-queries fallback poll). The DNS handler keeps
	// attaching answer sections for a short grace period after it, so hiding the
	// tab or reconnecting does not leave the ring full of rows with no IPs. Zero
	// means no dashboard has asked yet, and an idle install pays nothing.
	lastLiveLogViewer atomic.Int64
	// sseQueue decouples live-log JSON encoding from the resolver goroutine.
	// PushQueryLog hands the item over and returns; the encoder goroutine
	// marshals once and fans the frame out. It is bounded and lossy like the
	// old per-client channels, and the ring still holds the last hundred.
	sseQueue chan database.QueryLogItem
	// statsQueue carries the aggregate-store update off the resolver goroutine.
	// The live-log ring and the histograms stay inline: the ring must be exact,
	// and the histograms are a handful of atomics. RecordDetail is the expensive
	// part — map lookups and a shard lock per query — so it runs on this worker.
	// The queue is bounded and lossy: a resolver must never block on statistics.
	statsQueue   chan database.QueryLogItem
	statsDropped atomic.Uint64
	// aggregator is optional: a test harness or a build with stats.db disabled
	// simply leaves it nil. It is set once during startup, before listeners
	// accept, but an atomic pointer keeps the read in PushQueryLog safe against
	// a late close.
	aggregator atomic.Pointer[aggregate.Aggregator]
	// sseClients stores one record per stream. The channel is bounded and the
	// counter is atomic because PushQueryLog and ClearRecentLogs can both overflow
	// a slow subscriber while holding only the map's read lock.
	sseClients      map[*sseClient]struct{}
	sseMu           sync.RWMutex
	getProxyStats   func() (int64, uint64, uint64, uint64)
	getProxiedStats func() (int64, uint64)
	getAgentStats   func() (int64, uint64, uint64, uint64)
	getCacheStats   func() (int, uint64, uint64)

	// getGuardStats reports (queries dropped by the rate limiter, limit in qps).
	// It is a setter rather than a constructor argument because the DNS handler is
	// built *after* this service — the handler takes it as its telemetry sink — so
	// there is nothing to close over at construction time. Read under guardMu
	// because the DNS listeners are started later still, and a dashboard poll can
	// land in between.
	//
	// getPrefetchStats reports the cache's background-refresh counters and shares
	// the same lock for the same reason: it is wired during startup while the HTTP
	// server may already be answering.
	//
	// getProxyGuardStats reports the SNI proxy's two non-relay outcomes (refused,
	// unreadable). It is a setter rather than a second constructor argument only to
	// keep NewStatsService's signature stable; the proxy does exist by then.
	guardMu             sync.RWMutex
	getGuardStats       func() (uint64, int)
	getPrefetchStats    func() (uint64, uint64, uint64, uint64)
	getProxyGuardStats  func() (uint64, uint64)
	getProxyGuardDetail func() ProxyGuardStats
	// statsSnapshot builds the compact telemetry document pushed on the live SSE
	// stream. It is set once during startup; nil means do not push stats (tests
	// that only exercise the query stream).
	statsSnapshot func() any

	// Latency distributions, fed from PushQueryLog because every terminal path in
	// the DNS handler logs exactly once. latencyAll is what a client experiences;
	// latencyResolve covers only the queries the cache did not answer.
	latencyAll     latencyHistogram
	latencyResolve latencyHistogram
	// stop ends telemetryLoop, which used to be a bare `for range ticker.C` with no
	// way out. That is harmless for the daemon's single long-lived service, but this
	// loop ticks once a *second*, so every service that outlives its owner keeps
	// charging the whole process for telemetry nobody reads. The web package's test
	// helper builds one per test: fifty-four abandoned loops is fifty-four wasted
	// ticks a second, which is how a package that passes in seconds hits a six-minute
	// timeout under -race. closeOnce keeps a second Close from panicking on an
	// already-closed channel, so callers may pair it with defer.
	stop      chan struct{}
	closeOnce sync.Once
}

// maxSSEClients bounds concurrent live-log subscribers. Each one holds a
// buffered channel and a goroutine, so an unbounded map is a cheap way to
// exhaust the daemon by opening connections and never reading them.
const maxSSEClients = 64

// recentLogsCap is how many recent queries the daemon keeps in memory for the
// live log. It is the ceiling for the history snapshot every new subscriber
// receives, so it is also, in effect, the panel's log length: browsers are told
// to keep the same number and cannot show more than this on connect. The ring
// lives only in memory — nothing here is written to the database — so a busy
// resolver costs one fixed slice rather than unbounded growth.
const recentLogsCap = 100

// recentLogsClearFrame is the frame broadcast when an operator clears the log, so
// every other open dashboard drops its rows instead of keeping entries the server
// no longer holds.
const recentLogsClearFrame = "event: cleared\ndata: {}\n\n"

// sseClient is the per-subscriber state behind a live-log stream. `dropped` is
// the number of frames that could not be queued because this subscriber's
// channel was full; it is reported back to the browser so a gap in the log has
// an explanation instead of looking like a resolver that never saw a query.
type sseClient struct {
	frames  chan string
	dropped atomic.Uint64
}

type recentLogEntry struct {
	seq  uint64
	item database.QueryLogItem
}

// Live-log batching: a busy resolver can produce more query frames than a browser
// or a socket write can comfortably absorb one at a time. Collecting a short
// window's worth and flushing them in one write cuts syscall and flush overhead
// without making the log feel less live — 20 ms is below the eye's notice.
const (
	sseBatchWindow    = 20 * time.Millisecond
	sseBatchMaxFrames = 64
)

func NewStatsService(
	db *database.DB,
	proxyStats func() (int64, uint64, uint64, uint64),
	cacheStats func() (int, uint64, uint64),
) *StatsService {
	s := &StatsService{
		db:            db,
		startedAt:     time.Now(),
		sseClients:    make(map[*sseClient]struct{}),
		getProxyStats: proxyStats,
		getCacheStats: cacheStats,
		numCPU:        runtime.NumCPU(),
		stop:          make(chan struct{}),
		sseQueue:      make(chan database.QueryLogItem, 512),
		statsQueue:    make(chan database.QueryLogItem, 4096),
	}

	go s.telemetryLoop()
	go s.sseEncodeLoop()
	go s.statsLoop()
	return s
}

func (s *StatsService) RecordQuery() {
	s.totalQueries.Add(1)
	if a := s.aggregator.Load(); a != nil {
		a.RecordTotal(time.Now())
	}
}

// SetAggregator attaches the 90-day aggregate store. Call it once during
// startup, before the DNS listeners are accepting.
// SSESubscribers reports how many live query-log streams are open. The DNS hot
// path uses it to skip work (frame marshalling, ProtocolOf parsing) when no
// dashboard is watching.
func (s *StatsService) SSESubscribers() int64 {
	if s == nil {
		return 0
	}
	return s.sseSubscribers.Load()
}

// liveLogCaptureGrace is how long after the last live-log read the resolver
// keeps attaching answer sections. The dashboard closes its stream when the tab
// is hidden, so without this window every query resolved while the operator was
// on another tab landed in the ring with no IPs — and was still there when they
// came back. A browser reconnect or a brief network drop is covered by the same
// window. Capture is memory-only; nothing is written to disk unless the
// persistent query log is enabled.
const liveLogCaptureGrace = 30 * time.Minute

// NoteLiveLogViewer records that a dashboard just read the live log. Called on
// an SSE subscribe and on the recent-queries fallback poll.
func (s *StatsService) NoteLiveLogViewer() {
	if s == nil {
		return
	}
	s.lastLiveLogViewer.Store(time.Now().UnixNano())
}

// LiveLogCaptureActive reports whether a dashboard has read the live log within
// the grace window. The DNS handler uses it, via a narrow optional interface, to
// keep answer capture on across tab hides and reconnects.
func (s *StatsService) LiveLogCaptureActive() bool {
	if s == nil {
		return false
	}
	last := s.lastLiveLogViewer.Load()
	if last == 0 {
		return false
	}
	return time.Since(time.Unix(0, last)) < liveLogCaptureGrace
}

func (s *StatsService) SetAggregator(a *aggregate.Aggregator) {
	s.aggregator.Store(a)
}

// Aggregate returns the optional history store. The v3 stats endpoints use it;
// a nil result means the store could not be opened and the caller should answer
// 503 rather than pretending the history is empty.
func (s *StatsService) Aggregate() *aggregate.Aggregator {
	return s.aggregator.Load()
}

// SetGuardStatsSource wires in the DNS handler's rate-limiter counters. Called
// once during startup, after the handler exists and before any listener accepts.
func (s *StatsService) SetGuardStatsSource(fn func() (uint64, int)) {
	s.guardMu.Lock()
	s.getGuardStats = fn
	s.guardMu.Unlock()
}

// SetPrefetchStatsSource wires in the cache's serve-stale and background-refresh
// counters. Call it once during startup.
func (s *StatsService) SetPrefetchStatsSource(fn func() (uint64, uint64, uint64, uint64)) {
	s.guardMu.Lock()
	s.getPrefetchStats = fn
	s.guardMu.Unlock()
}

// SetProxiedStatsSource wires in the local SNI proxy's proxied-connection subset.
// The dashboard card uses this instead of every relay, so relay-client traffic
// for another hub and self-dial attempts do not inflate it.
func (s *StatsService) SetProxiedStatsSource(fn func() (int64, uint64)) {
	s.guardMu.Lock()
	s.getProxiedStats = fn
	s.guardMu.Unlock()
}

// SetAgentRelayStatsSource wires in the relay agents' live counters. It is
// additive to the local SNI proxy: the dashboard card represents the whole
// deployment, not just the hub's own listener.
func (s *StatsService) SetAgentRelayStatsSource(fn func() (int64, uint64, uint64, uint64)) {
	s.guardMu.Lock()
	s.getAgentStats = fn
	s.guardMu.Unlock()
}

// SetProxyGuardStatsSource wires in the SNI proxy's refused and unreadable
// counters. Kept for callers that do not have the reason breakdown.
func (s *StatsService) SetProxyGuardStatsSource(fn func() (uint64, uint64)) {
	s.guardMu.Lock()
	s.getProxyGuardStats = fn
	s.guardMu.Unlock()
}

// ProxyGuardStats is the SNI proxy's drop breakdown. The reasons sum to
// Refused; Malformed is the scanner-noise counter.
type ProxyGuardStats struct {
	Refused         uint64
	Unreadable      uint64
	UnreadableKnown uint64
	Malformed       uint64
	Blocked         uint64
	Self            uint64
	Quota           uint64
	TableFull       uint64
	ResolveFailed   uint64
	RelayHost       uint64
	Flood           uint64
	QUICRejected    uint64
	QUICIgnored     uint64
	QUICLimited     uint64
}

// ActionableRefused is the refusal count the dashboard card shows: a destination
// was known and the relay declined it for a reason an operator can act on.
// Self-dial, relay-host/catalogue and flood/penalty-box drops are guard or
// scanner events and stay out.
func (p ProxyGuardStats) ActionableRefused() uint64 {
	excluded := p.Self + p.Flood + p.RelayHost
	if excluded >= p.Refused {
		return 0
	}
	return p.Refused - excluded
}

// SetProxyGuardDetailSource wires in the reason breakdown. Call it once during
// startup; it takes precedence over the older two-value source.
func (s *StatsService) SetProxyGuardDetailSource(fn func() ProxyGuardStats) {
	s.guardMu.Lock()
	s.getProxyGuardDetail = fn
	s.guardMu.Unlock()
}

// SetStatsSnapshotSource installs the compact telemetry builder the live SSE
// stream pushes once per second. The web server owns the payload shape, so the
// service stays independent of the panel's field names.
func (s *StatsService) SetStatsSnapshotSource(fn func() any) {
	s.guardMu.Lock()
	s.statsSnapshot = fn
	s.guardMu.Unlock()
}

func (s *StatsService) PushQueryLog(item database.QueryLogItem) {
	item.ID = s.logCounter.Add(1)
	// Respect a timestamp the caller already set: the DNS handler passes the
	// moment the query arrived, which is what the latency figure is measured from.
	if item.Timestamp.IsZero() {
		item.Timestamp = time.Now()
	}

	// The aggregate store is the expensive part of logging, so it runs on its own
	// worker. Drop the answer section first: statistics never read it, and keeping
	// it here would retain a whole response for every queued sample.
	if a := s.aggregator.Load(); a != nil {
		statsItem := item
		statsItem.Answers = nil
		statsItem.ResolvedIPs = nil
		select {
		case s.statsQueue <- statsItem:
		default:
			s.statsDropped.Add(1)
		}
	}

	// Fold the reading into the histograms before anything can fail or be dropped:
	// the SSE fan-out below is deliberately lossy, and the ring buffer only keeps a
	// hundred entries, so neither is a place percentiles can be computed from.
	s.latencyAll.observe(item.LatencyMs)
	// Resolution latency means a query that actually reached an upstream. A
	// blocked name, a custom record, a self-service answer or a quota refusal is
	// logged with cached=false too, and folding those sub-millisecond policy
	// answers into this histogram made its median the time to say "blocked".
	if !item.Cached && item.Upstream != "" {
		s.latencyResolve.observe(item.LatencyMs)
	}

	// Lock-free ring buffer. Add() atomically claims the next sequence number;
	// the winning slot is then published with one pointer store. The old code
	// wrote the slot *before* a CAS on the count, so a losing writer could still
	// overwrite a slot another writer had already published — and readers saw
	// torn structs because QueryLogItem contains slices and strings. Publishing
	// the whole item as one pointer makes the ring safe under -race without
	// putting a mutex back on every query.
	seq := s.recentLogSeq.Add(1) - 1
	s.recentLogs[seq%recentLogsCap].Store(&recentLogEntry{seq: seq, item: item})

	// Nobody is watching the live log: the histogram and aggregate above still
	// need the item, but encoding it and walking the SSE map would be pure waste.
	if s.sseSubscribers.Load() == 0 {
		return
	}

	// Hand the item to the encoder goroutine. JSON encoding used to run on the
	// resolver goroutine for every query whenever any dashboard was watching;
	// the queue keeps that cost off the packet path. It is deliberately lossy:
	// a full queue drops this frame, exactly as a full per-client channel did,
	// and the ring still holds the last hundred for a reconnect.
	select {
	case s.sseQueue <- item:
	default:
	}
}

// statsLoop drains the aggregate-store queue. RecordDetail is sharded and
// locks only the shard for this client/domain pair, but it is still work the
// resolver goroutine should not wait for. A full queue drops samples rather than
// adding latency to DNS; the dropped counter makes that visible.
func (s *StatsService) statsLoop() {
	for {
		select {
		case <-s.stop:
			return
		case item := <-s.statsQueue:
			if a := s.aggregator.Load(); a != nil {
				a.RecordDetail(item)
			}
		}
	}
}

// StatsDropped reports how many aggregate samples were dropped because the
// worker could not keep up. The live log and the counters are unaffected.
func (s *StatsService) StatsDropped() uint64 {
	if s == nil {
		return 0
	}
	return s.statsDropped.Load()
}

// sseEncodeLoop marshals queued log items once and fans the frame out to every
// live-log subscriber. It runs on its own goroutine so the resolver never pays
// for JSON encoding or a slow subscriber's channel.
func (s *StatsService) sseEncodeLoop() {
	for {
		select {
		case <-s.stop:
			return
		case item := <-s.sseQueue:
			s.broadcastQueryFrame(item)
		}
	}
}

func (s *StatsService) broadcastQueryFrame(item database.QueryLogItem) {
	if s.sseSubscribers.Load() == 0 {
		return
	}
	data, err := json.Marshal(item)
	if err != nil {
		return
	}
	frame := "event: query\ndata: " + string(data) + "\n\n"
	s.sseMu.RLock()
	for client := range s.sseClients {
		select {
		case client.frames <- frame:
		default:
			client.dropped.Add(1)
		}
	}
	s.sseMu.RUnlock()
}

// ClearRecentLogs empties the in-memory ring and tells every connected dashboard
// to drop its rows. Clearing only the browser used to look like a broken button:
// the ring still held the entries, so the next SSE reconnect replayed them and the
// table refilled with the "cleared" queries.
func (s *StatsService) ClearRecentLogs() {
	// Advance the clear floor instead of zeroing slots: a writer may have
	// already claimed a slot and be about to publish it. Readers derive the
	// visible window from this floor together with the monotonic sequence, so
	// nothing written before the clear can leak back into a reconnecting log.
	s.recentLogClear.Store(s.recentLogSeq.Load())

	s.sseMu.RLock()
	for client := range s.sseClients {
		select {
		case client.frames <- recentLogsClearFrame:
		default:
			client.dropped.Add(1)
		}
	}
	s.sseMu.RUnlock()
}

func (s *StatsService) GetRecentLogs() []database.QueryLogItem {
	ceiling := s.recentLogSeq.Load()
	floor := s.recentLogClear.Load()
	// Keep only the last cap items, and never anything from before a Clear.
	var start uint64
	if ceiling > recentLogsCap {
		start = ceiling - recentLogsCap
	}
	if start < floor {
		start = floor
	}
	res := make([]database.QueryLogItem, 0, ceiling-start)
	for i := start; i < ceiling; i++ {
		if entry := s.recentLogs[i%recentLogsCap].Load(); entry != nil && entry.seq == i {
			res = append(res, entry.item)
		}
	}
	return res
}

// cpuWindowTicks is how many one-second samples the CPU percentage is measured over.
//
// This is the one number in the loop worth explaining. CPU% is a ratio of CPU time to
// wall time, so it needs a window, and the window and the refresh interval do not have
// to be the same length. Differencing against the immediately preceding tick would give
// a one-second window — and on Linux the source is /proc/self/stat, which counts in
// USER_HZ ticks of 10 ms, so a one-second window can only ever resolve CPU% to the
// nearest 1%. A near-idle resolver would read 0% and occasionally 1%, which is not
// information.
//
// Differencing against the sample from five ticks ago instead keeps the 0.2% resolution
// the old five-second cadence had, while still producing a fresh figure every second:
// the window slides rather than resetting. The cost is that a one-second spike is
// averaged across five, which is the same trade top(1) and htop make and the right one
// for a panel someone leaves open.
const cpuWindowTicks = 5

// The two runtime/metrics counters that correspond exactly to the runtime.MemStats
// fields this dashboard reports — Go's own documentation pairs Alloc with the first and
// Sys with the second. They are read instead of calling runtime.ReadMemStats, which
// stops the world; see sampleMemory.
const (
	metricHeapObjectBytes = "/memory/classes/heap/objects:bytes"
	metricTotalBytes      = "/memory/classes/total:bytes"
)

// cpuSample is one reading of the process's cumulative CPU time, with the wall clock
// it was taken at. Both halves are needed: the ratio is meaningless without the
// interval, and the interval cannot be assumed to be exactly one second — a ticker
// under load, or a laptop resuming from sleep, will hand back something else.
type cpuSample struct {
	seconds float64
	at      time.Time
}

// newMemorySamples prepares the runtime/metrics request for the two figures the panel
// shows, and reports whether this Go runtime actually implements them.
//
// The check matters because runtime/metrics names are explicitly *not* covered by the
// Go compatibility promise — a future release may rename or retire one. If that
// happens the sample comes back as KindBad, and silently reporting a KindBad sample
// would put a confident 0.0 MB on the dashboard of a process using 40 MB. Detecting it
// once here lets the caller fall back to runtime.ReadMemStats instead, at the old
// five-second cadence, which is a slower panel rather than a lying one.
func newMemorySamples() ([]metrics.Sample, bool) {
	samples := []metrics.Sample{
		{Name: metricHeapObjectBytes},
		{Name: metricTotalBytes},
	}
	metrics.Read(samples)
	for i := range samples {
		if samples[i].Value.Kind() != metrics.KindUint64 {
			return nil, false
		}
	}
	return samples, true
}

// sampleMemory reads heap and total memory. samples is reused across ticks, so the
// fast path allocates nothing.
//
// runtime.ReadMemStats — what this used to call — stops the world for the duration of
// the read. That is why the old loop only called it every fifth tick, and why the panel
// could not show memory more often than every five seconds: the pause is charged to
// every DNS query in flight, and on a resolver whose whole purpose is latency, paying
// it once a second to animate a number would be the wrong trade. runtime/metrics is the
// supported way to read the same counters without that pause, so the frequency
// question stops being a trade at all.
//
// The third return reports whether new values were obtained; a false leaves the
// previously cached figures in place rather than zeroing the tiles.
func sampleMemory(samples []metrics.Sample, ok bool, tick int) (heap, total uint64, got bool) {
	if ok {
		metrics.Read(samples)
		return samples[0].Value.Uint64(), samples[1].Value.Uint64(), true
	}
	// Degraded path: runtime/metrics did not offer these names, so accept the pause
	// and keep the cadence it was chosen for.
	if tick%5 != 0 {
		return 0, 0, false
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.Alloc, m.Sys, true
}

// sampleCPU appends the current CPU reading to ring and returns the percentage over
// the span the ring covers. ring is trimmed to cpuWindowTicks+1 entries, so it holds
// the oldest sample the window needs and nothing more.
//
// It reports false until there are two samples to difference, and on any reading that
// would be nonsense — a non-monotonic CPU counter, a zero or negative wall interval —
// so that a bad sample leaves the last good figure on screen instead of replacing it
// with a spike or a zero.
func sampleCPU(ring *[]cpuSample, numCPU int) (float64, bool) {
	cs, err := processCPUSeconds()
	if err != nil {
		return 0, false
	}
	now := time.Now()

	*ring = append(*ring, cpuSample{seconds: cs, at: now})
	if len(*ring) > cpuWindowTicks+1 {
		*ring = (*ring)[len(*ring)-(cpuWindowTicks+1):]
	}
	if len(*ring) < 2 {
		return 0, false
	}

	oldest := (*ring)[0]
	dCPU := cs - oldest.seconds
	dWall := now.Sub(oldest.at).Seconds()
	if dCPU < 0 || dWall <= 0 {
		return 0, false
	}

	pct := (dCPU / dWall) * 100.0
	// A process can legitimately exceed 100% across several cores, but not more than
	// one core's worth per core. Anything above that is a measurement artefact —
	// clock skew, a suspended host — and is clamped rather than displayed.
	if limit := 100 * numCPUFactor(numCPU); pct > limit {
		pct = limit
	}
	return pct, true
}

// telemetryLoop samples the process's own vital signs once a second, for the tiles on
// the dashboard's home tab: query rate, throughput, memory, CPU, goroutines.
//
// Everything is read *outside* telemetryMu and written inside it, in one critical
// section per tick. The reads include a file read or a syscall (processCPUSeconds), and
// holding the lock across those would make a dashboard poll wait on /proc.
func (s *StatsService) telemetryLoop() {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	var lastTotal uint64
	var counter int

	memSamples, memOK := newMemorySamples()

	cpuRing := make([]cpuSample, 0, cpuWindowTicks+1)
	if cs, err := processCPUSeconds(); err == nil {
		cpuRing = append(cpuRing, cpuSample{seconds: cs, at: time.Now()})
	}

	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
		}

		current := s.totalQueries.Load()
		delta := current - lastTotal
		lastTotal = current

		var totalRelays, bytesSent, bytesRecv uint64
		if s.getProxyStats != nil {
			_, totalRelays, bytesSent, bytesRecv = s.getProxyStats()
		}
		proxiedTotal := totalRelays
		s.guardMu.RLock()
		proxiedSource := s.getProxiedStats
		s.guardMu.RUnlock()
		if proxiedSource != nil {
			_, proxiedTotal = proxiedSource()
		}

		// The relay guard counters and the DNS rate limiter are process-lifetime
		// totals too. Read them here, once a second, so the aggregate store gets a
		// delta instead of every dashboard poll writing the same absolute value.
		s.guardMu.RLock()
		guardStats := s.getGuardStats
		proxyGuardStats := s.getProxyGuardStats
		proxyGuardDetail := s.getProxyGuardDetail
		s.guardMu.RUnlock()

		var rateLimited uint64
		if guardStats != nil {
			rateLimited, _ = guardStats()
		}
		var refused, unreadable, quicRejected uint64
		if proxyGuardDetail != nil {
			d := proxyGuardDetail()
			refused = d.ActionableRefused()
			unreadable = d.UnreadableKnown
			quicRejected = d.QUICRejected
		} else if proxyGuardStats != nil {
			refused, unreadable = proxyGuardStats()
		}

		// runtime.NumCPU is fixed for the life of the process, but it is read here
		// rather than once before the loop because sampleCPU needs it to clamp, and a
		// zero would clamp the first reading of a multi-core process to 100%.
		numCPU := runtime.NumCPU()
		heapBytes, sysBytes, haveMem := sampleMemory(memSamples, memOK, counter)
		cpuPct, haveCPU := sampleCPU(&cpuRing, numCPU)
		goroutines := runtime.NumGoroutine()

		// System-wide (machine) metrics: sample here, once per second, instead of
		// on every /api/stats call. sysmetrics reads /proc/stat and /proc/meminfo,
		// which is cheap but not free, and GetLiveStats runs at 1 Hz per dashboard.
		sysCPUPct := sysmetrics.CPUPercent()
		sysMemUsed, sysMemTotal, sysMemPct := sysmetrics.Memory()

		s.telemetryMu.Lock()

		s.qpsWindow[s.qpsIndex] = delta
		s.qpsIndex = (s.qpsIndex + 1) % 10

		var sum uint64
		for _, v := range s.qpsWindow {
			sum += v
		}
		s.qpsRate = float64(sum) / 10.0

		// Network throughput (KB/s) from SNI proxy byte counters. Skipped on the very
		// first tick, where there is no earlier reading to difference against and the
		// counters' absolute values would be reported as one second of traffic.
		if s.lastBytesSent > 0 || s.lastBytesRecv > 0 || counter > 0 {
			dOut := bytesSent - s.lastBytesSent
			dIn := bytesRecv - s.lastBytesRecv
			s.speedInKBps = float64(dIn) / 1024.0
			s.speedOutKBps = float64(dOut) / 1024.0
		}
		s.lastBytesSent = bytesSent
		s.lastBytesRecv = bytesRecv

		if haveMem {
			s.cachedRAMMB = float64(heapBytes) / 1024.0 / 1024.0
			s.cachedSysMB = float64(sysBytes) / 1024.0 / 1024.0
		}
		if haveCPU {
			s.cachedCPUPct = cpuPct
		}
		s.numGoroutines = goroutines
		s.numCPU = numCPU

		s.cachedSysCPUPct = sysCPUPct
		s.cachedSysMemUsedMB = sysMemUsed
		s.cachedSysMemTotalMB = sysMemTotal
		s.cachedSysMemPct = sysMemPct

		s.telemetryMu.Unlock()

		// The first tick only establishes the baseline. A daemon that has just
		// started has zero counters, but a restart or a hot reload must not treat
		// the absolute process totals as one second of traffic.
		var relayDelta aggregate.RelayDelta
		if s.relaySampleReady {
			relayDelta = aggregate.RelayDelta{
				Connections:  counterDelta(proxiedTotal, s.lastProxiedRelays),
				Refused:      counterDelta(refused, s.lastRelayRefused),
				Unreadable:   counterDelta(unreadable, s.lastRelayUnreadable),
				QUICRejected: counterDelta(quicRejected, s.lastRelayQUICRejected),
				BytesSent:    counterDelta(bytesSent, s.lastRelayBytesSent),
				BytesRecv:    counterDelta(bytesRecv, s.lastRelayBytesRecv),
				RateLimited:  counterDelta(rateLimited, s.lastRateLimited),
			}
		} else {
			s.relaySampleReady = true
		}
		s.lastRelayConnections = totalRelays
		s.lastProxiedRelays = proxiedTotal
		s.lastRelayRefused = refused
		s.lastRelayUnreadable = unreadable
		s.lastRelayQUICRejected = quicRejected
		s.lastRelayBytesSent = bytesSent
		s.lastRelayBytesRecv = bytesRecv
		s.lastRateLimited = rateLimited
		if a := s.aggregator.Load(); a != nil {
			a.RecordRelayStats(relayDelta, time.Now())
		}

		counter++
	}
}

// counterDelta returns current-last, or zero when the source counter went
// backwards. A process restart resets every relay counter; the aggregate must
// not subtract that from history or record a huge wrapped value.
func counterDelta(current, last uint64) uint64 {
	if current < last {
		return 0
	}
	return current - last
}

// Close stops the telemetry loop. Every counter the service already holds stays
// readable afterwards and PushQueryLog keeps working — GetLiveStats simply reports
// the last sampled QPS, memory and CPU figures instead of fresh ones, which is the
// right trade for a service whose owner is shutting down. Safe to call more than
// once and safe to call concurrently with GetLiveStats.
//
// Live SSE subscribers are deliberately left alone: each one is owned by its own
// request and exits when that request's context is cancelled, so tearing their
// channels down from here would race with the handler writing to them.
func (s *StatsService) Close() {
	s.closeOnce.Do(func() {
		if a := s.aggregator.Swap(nil); a != nil {
			a.Close()
		}
		close(s.stop)
	})
}

// numCPUFactor caps process CPU%% against the core count (100%% per core).
func numCPUFactor(n int) float64 {
	if n <= 0 {
		return 1
	}
	return float64(n)
}

type LiveStatsResponse struct {
	TotalQueries  uint64  `json:"total_queries"`
	QPS           float64 `json:"qps"`
	ActiveRelays  int64   `json:"active_relays"`
	TotalRelays   uint64  `json:"total_relays"`
	ProxiedActive int64   `json:"proxied_active"`
	ProxiedTotal  uint64  `json:"proxied_total"`
	BytesSent     uint64  `json:"bytes_sent"`
	BytesRecv     uint64  `json:"bytes_recv"`
	CacheItems    int     `json:"cache_items"`
	CacheHits     uint64  `json:"cache_hits"`
	CacheMisses   uint64  `json:"cache_misses"`
	CacheHitRate  float64 `json:"cache_hit_rate"`
	CPUUsage      float64 `json:"cpu_usage"`
	RAMUsageMB    float64 `json:"ram_usage_mb"`
	// Extended telemetry consumed by the dashboard
	AllocMemoryMB   float64 `json:"alloc_memory_mb"`
	SysMemoryMB     float64 `json:"sys_memory_mb"`
	CPUUsagePercent float64 `json:"cpu_usage_percent"`
	NumCPU          int     `json:"num_cpu"`
	NumGoroutines   int     `json:"num_goroutines"`
	SpeedInKBps     float64 `json:"speed_in_kbps"`
	SpeedOutKBps    float64 `json:"speed_out_kbps"`
	UptimeSec       int64   `json:"uptime_sec"`

	// RateLimited is how many queries the per-source limiter has dropped or
	// refused since start; RateLimitQPS is the limit in force, 0 when disabled.
	// The limiter answers a UDP flood with silence by design, so without these two
	// the only evidence an operator has that it is working at all is a QPS graph
	// that stops rising — indistinguishable from traffic simply going away.
	RateLimited  uint64 `json:"rate_limited"`
	RateLimitQPS int    `json:"rate_limit_qps"`

	// PanicsTotal is the number of panics recovered at a request boundary since
	// start. A non-zero value means the daemon stayed up after a bug that would
	// otherwise have killed it; the stack is in the log.
	PanicsTotal uint64 `json:"panics_total"`

	// Machine-wide figures (internal/sysmetrics): the whole server's CPU and
	// RAM, as opposed to the process-only numbers above — the operator reads
	// these as "how loaded is my box". Negative values mean the platform
	// cannot answer (a Windows dev build); the UI renders a dash.
	SystemCPUPercent float64 `json:"system_cpu_percent"`
	SystemMemUsedMB  float64 `json:"system_mem_used_mb"`
	SystemMemTotalMB float64 `json:"system_mem_total_mb"`
	SystemMemPercent float64 `json:"system_mem_percent"`

	// The cache's serve-stale and prefetch counters. StaleServed rising on its own
	// is healthy — it is the feature working. StaleServed rising *together with*
	// RefreshFailed is the one failure serve-stale hides from clients on purpose:
	// they keep getting instant answers from a cache nothing is refilling, so
	// without these two numbers the first symptom an operator sees is names going
	// dark thirty seconds after an upstream dies. RefreshDropped rising means the
	// background worker pool is saturated and renewals are being skipped.
	StaleServed    uint64 `json:"stale_served"`
	RefreshStarted uint64 `json:"refresh_started"`
	RefreshFailed  uint64 `json:"refresh_failed"`
	RefreshDropped uint64 `json:"refresh_dropped"`

	// The SNI proxy's two non-relay outcomes. RelaysRefused counts connections
	// dropped for a blocked target, a self-dial or a full relay table.
	// RelaysUnreadable counts connections whose opening bytes named no
	// destination — nothing to dial, so nothing to count as a relay.
	//
	// Unreadable rising steadily is the one number here that points at a
	// configuration fault rather than at the internet: a name is answered with
	// this server's address, the client connects, and the protocol it speaks is
	// not TLS-with-SNI or HTTP-with-Host, so the proxy cannot learn where it
	// wanted to go. The client sees a connection that opens and dies; the
	// operator, until now, saw nothing at all.
	RelaysRefused          uint64 `json:"relays_refused"`
	RelaysUnreadable       uint64 `json:"relays_unreadable"`
	RelaysRefusedMalformed uint64 `json:"relays_refused_malformed"`
	RelaysRefusedBlocked   uint64 `json:"relays_refused_blocked"`
	RelaysRefusedSelf      uint64 `json:"relays_refused_self"`
	RelaysRefusedQuota     uint64 `json:"relays_refused_quota"`
	RelaysRefusedTableFull uint64 `json:"relays_refused_table_full"`
	RelaysRefusedResolve   uint64 `json:"relays_refused_resolve"`
	RelaysRefusedFlood     uint64 `json:"relays_refused_flood"`
	// QUIC attempts answered by the relay's fast-fail Version Negotiation guard.
	// Rejected is the number of clients that were told at once to retry over TCP;
	// Ignored is UDP noise that was not a QUIC Initial; Limited is replies the
	// rate limiter suppressed.
	RelaysQUICRejected uint64 `json:"relays_quic_rejected"`
	RelaysQUICIgnored  uint64 `json:"relays_quic_ignored"`
	RelaysQUICLimited  uint64 `json:"relays_quic_limited"`

	// Latency is the service-time distribution of every query; LatencyUncached is
	// the same restricted to the ones the cache did not answer, which is where an
	// upstream round trip shows up. Reporting only the first would hide a slow
	// upstream behind a good hit rate — at an 85% hit rate the median query is a
	// cache hit, so p50 measures the cache and nothing else.
	Latency         LatencySnapshot `json:"latency"`
	LatencyUncached LatencySnapshot `json:"latency_uncached"`
	// LatencyRange is the window those two snapshots and the stage figures used.
	LatencyRange string `json:"latency_range"`
}

func (s *StatsService) GetLiveStats() LiveStatsResponse {
	return s.GetLiveStatsForRange(LatencyRange5m)
}

// GetLiveStatsForRange builds the same document as GetLiveStats, but with every
// latency window (card percentiles, stage breakdown and slow-query list) computed
// for the requested range.
func (s *StatsService) GetLiveStatsForRange(rangeKey string) LiveStatsResponse {
	rangeKey = NormalizeLatencyRange(rangeKey)
	now := time.Now()
	var activeRelays int64
	var totalRelays, bytesSent, bytesRecv uint64
	if s.getProxyStats != nil {
		activeRelays, totalRelays, bytesSent, bytesRecv = s.getProxyStats()
	}
	proxiedActive, proxiedTotal := activeRelays, totalRelays
	s.guardMu.RLock()
	proxiedSource := s.getProxiedStats
	s.guardMu.RUnlock()
	if proxiedSource != nil {
		proxiedActive, proxiedTotal = proxiedSource()
	}

	var cacheItems int
	var cacheHits, cacheMisses uint64
	if s.getCacheStats != nil {
		cacheItems, cacheHits, cacheMisses = s.getCacheStats()
	}

	var hitRate float64
	if total := cacheHits + cacheMisses; total > 0 {
		hitRate = (float64(cacheHits) / float64(total)) * 100.0
	}

	s.guardMu.RLock()
	guard := s.getGuardStats
	prefetch := s.getPrefetchStats
	proxyGuard := s.getProxyGuardStats
	agentStats := s.getAgentStats
	s.guardMu.RUnlock()
	var rateLimited uint64
	var rateLimitQPS int
	if guard != nil {
		rateLimited, rateLimitQPS = guard()
	}
	var staleServed, refreshStarted, refreshFailed, refreshDropped uint64
	if prefetch != nil {
		staleServed, refreshStarted, refreshFailed, refreshDropped = prefetch()
	}
	var proxyDrops ProxyGuardStats
	if detail := s.getProxyGuardDetail; detail != nil {
		d := detail()
		proxyDrops = d
		proxyDrops.Refused = d.ActionableRefused()
		proxyDrops.Unreadable = d.UnreadableKnown
	} else if proxyGuard != nil {
		proxyDrops.Refused, proxyDrops.Unreadable = proxyGuard()
	}
	if agentStats != nil {
		agentActive, agentTotal, agentRefused, agentUnreadable := agentStats()
		activeRelays += agentActive
		totalRelays += agentTotal
		proxiedActive += agentActive
		proxiedTotal += agentTotal
		proxyDrops.Refused += agentRefused
		proxyDrops.Unreadable += agentUnreadable
	}

	// qpsRate is written by telemetryLoop under telemetryMu, so it has to be
	// read here under the same lock — it was previously read outside, which is a
	// genuine data race on a float64 (and reported as such by -race).
	s.telemetryMu.Lock()
	qps := s.qpsRate
	ramMB := s.cachedRAMMB
	sysMB := s.cachedSysMB
	cpuPct := s.cachedCPUPct
	numCPU := s.numCPU
	numGoroutines := s.numGoroutines
	speedIn := s.speedInKBps
	speedOut := s.speedOutKBps
	sysCPU := s.cachedSysCPUPct
	sysMemUsed := s.cachedSysMemUsedMB
	sysMemTotal := s.cachedSysMemTotalMB
	sysMemPct := s.cachedSysMemPct
	s.telemetryMu.Unlock()

	return LiveStatsResponse{
		TotalQueries:    s.totalQueries.Load(),
		QPS:             qps,
		ActiveRelays:    activeRelays,
		TotalRelays:     totalRelays,
		ProxiedActive:   proxiedActive,
		ProxiedTotal:    proxiedTotal,
		BytesSent:       bytesSent,
		BytesRecv:       bytesRecv,
		CacheItems:      cacheItems,
		CacheHits:       cacheHits,
		CacheMisses:     cacheMisses,
		CacheHitRate:    hitRate,
		CPUUsage:        cpuPct,
		RAMUsageMB:      ramMB,
		AllocMemoryMB:   ramMB,
		SysMemoryMB:     sysMB,
		CPUUsagePercent: cpuPct,
		NumCPU:          numCPU,
		NumGoroutines:   numGoroutines,
		SpeedInKBps:     speedIn,
		SpeedOutKBps:    speedOut,
		// UptimeSec is declared in the response and rendered by the dashboard, but
		// was never assigned, so the "Uptime" tile always showed 0.
		UptimeSec:    int64(time.Since(s.startedAt).Seconds()),
		RateLimited:  rateLimited,
		RateLimitQPS: rateLimitQPS,
		PanicsTotal:  safego.Count(),

		StaleServed:    staleServed,
		RefreshStarted: refreshStarted,
		RefreshFailed:  refreshFailed,
		RefreshDropped: refreshDropped,

		RelaysRefused:          proxyDrops.Refused,
		RelaysUnreadable:       proxyDrops.Unreadable,
		RelaysRefusedMalformed: proxyDrops.Malformed,
		RelaysRefusedBlocked:   proxyDrops.Blocked,
		RelaysRefusedSelf:      proxyDrops.Self,
		RelaysRefusedQuota:     proxyDrops.Quota,
		RelaysRefusedTableFull: proxyDrops.TableFull,
		RelaysRefusedResolve:   proxyDrops.ResolveFailed,
		RelaysRefusedFlood:     proxyDrops.Flood,
		RelaysQUICRejected:     proxyDrops.QUICRejected,
		RelaysQUICIgnored:      proxyDrops.QUICIgnored,
		RelaysQUICLimited:      proxyDrops.QUICLimited,

		Latency:         s.latencyAll.snapshotRangeAt(now, rangeKey),
		LatencyUncached: s.latencyResolve.snapshotRangeAt(now, rangeKey),
		LatencyRange:    rangeKey,

		// Machine-wide load (internal/sysmetrics): the whole server's CPU and
		// RAM, as opposed to the process-only figures above.
		SystemCPUPercent: sysCPU,
		SystemMemUsedMB:  sysMemUsed,
		SystemMemTotalMB: sysMemTotal,
		SystemMemPercent: sysMemPct,
	}
}

// ServeSSE handles real-time Server-Sent Events stream for live query log
func (s *StatsService) ServeSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "SSE not supported", http.StatusBadRequest)
		return
	}

	// Reserve a slot before writing any headers, so a rejected subscriber gets a
	// plain 503 rather than a half-open event stream. The channel carries
	// pre-rendered SSE frames (see PushQueryLog): one marshal per query, not
	// one per subscriber.
	client := &sseClient{frames: make(chan string, 32)}
	s.sseMu.Lock()
	if len(s.sseClients) >= maxSSEClients {
		s.sseMu.Unlock()
		w.Header().Set("Retry-After", "5")
		http.Error(w, "too many live-log subscribers", http.StatusServiceUnavailable)
		return
	}
	s.sseClients[client] = struct{}{}
	s.sseSubscribers.Add(1)
	s.sseMu.Unlock()
	// Keep answer capture on for the grace window after this stream ends, so a
	// hidden tab or a reconnect does not leave the live log with blank answers.
	s.NoteLiveLogViewer()

	defer func() {
		s.sseMu.Lock()
		delete(s.sseClients, client)
		s.sseSubscribers.Add(-1)
		s.sseMu.Unlock()
		close(client.frames)
	}()

	s.guardMu.RLock()
	statsSnapshot := s.statsSnapshot
	s.guardMu.RUnlock()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	// No Access-Control-Allow-Origin: this stream sits behind session auth and
	// leaks every client's query history, so it must stay same-origin.
	w.Header().Set("X-Accel-Buffering", "no")

	// A stalled reader must not pin the connection's slot and goroutine
	// forever. The server runs with WriteTimeout 0 (a global deadline would
	// sever a stream the dashboard holds open for its whole session), so each
	// write carries its own deadline instead: a client that stops reading
	// fails the current write within sseWriteTimeout, the error returns, and
	// the deferred cleanup below frees the subscriber slot. Without this, an
	// authenticated client could pin every slot until restart (Mantis C-1).
	// The deadline is reset before every write, so the quiet gaps between
	// keep-alives never trip it — it only fires while a write is actually
	// blocked.
	const sseWriteTimeout = 15 * time.Second
	rc := http.NewResponseController(w)
	writeFrame := func(frame string) bool {
		// Best-effort: a ResponseWriter that cannot take a deadline (test
		// recorders, custom wrappers) still writes, and the deadline is the
		// production listener's protection.
		if err := rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return false
		}
		if _, err := fmt.Fprint(w, frame); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	// Report overflow only when the count changes, once a frame (or keep-alive)
	// has been written. Repeating the same count on every tick would turn a
	// diagnostic into noise, and reporting before the first real write might be
	// swallowed by a proxy still setting up the stream.
	var lastReportedDrops uint64
	reportDrops := func() bool {
		dropped := client.dropped.Load()
		if dropped == lastReportedDrops {
			return true
		}
		if !writeFrame(fmt.Sprintf("event: dropped\ndata: {\"count\":%d}\n\n", dropped)) {
			return false
		}
		lastReportedDrops = dropped
		return true
	}

	// Send initial snapshot as a named 'history' event (frontend listener)
	snapshot := s.GetRecentLogs()
	if data, err := json.Marshal(snapshot); err == nil {
		if !writeFrame("event: history\ndata: " + string(data) + "\n\n") {
			return
		}
	}

	// Comment frames keep idle streams alive: proxies and load balancers drop a
	// connection that sends nothing, and a quiet resolver can be idle for minutes.
	keepAlive := time.NewTicker(25 * time.Second)
	defer keepAlive.Stop()
	statsTicker := time.NewTicker(time.Second)
	defer statsTicker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepAlive.C:
			if !writeFrame(": keep-alive\n\n") || !reportDrops() {
				return
			}
		case <-statsTicker.C:
			if statsSnapshot == nil {
				continue
			}
			payload := statsSnapshot()
			if payload == nil {
				continue
			}
			data, err := json.Marshal(payload)
			if err != nil {
				continue
			}
			if !writeFrame("event: stats\ndata: " + string(data) + "\n\n") {
				return
			}
		case frame := <-client.frames:
			// Collect a short burst into one write. The first frame starts the
			// window; every following frame that arrives before it closes joins
			// the same write. A per-frame Fprint+Flush was the cheap shape at one
			// dashboard and a poor one at a few hundred queries per second.
			var batch strings.Builder
			batch.WriteString(frame)
			frames := 1
			timer := time.NewTimer(sseBatchWindow)
		collect:
			for frames < sseBatchMaxFrames {
				select {
				case next := <-client.frames:
					batch.WriteString(next)
					frames++
				case <-timer.C:
					break collect
				}
			}
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			if !writeFrame(batch.String()) || !reportDrops() {
				return
			}
		}
	}
}
