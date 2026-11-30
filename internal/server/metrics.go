package server

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type EventType int

// EventType is a coarse category of Discord activity. Mute/deafen changes are not here; they have their own
// metrics (see VoiceRoute) with outcomes and durations.
const (
	MessageCreateDelete EventType = iota
	MessageEdit
	RateLimited
)

var metricTypeStrings = [...]string{
	"message_create_delete",
	"message_edit",
	"rate_limited",
}

// VoiceRoute is the path that finally applied (or failed to apply) a mute/deafen for one user.
type VoiceRoute string

const (
	VoiceRoutePrimary VoiceRoute = "primary" // the bot's own token
	VoiceRouteWorker  VoiceRoute = "worker"  // a premium worker token
	VoiceRouteCapture VoiceRoute = "capture" // the capture client's own token
)

var voiceRoutes = [...]VoiceRoute{VoiceRoutePrimary, VoiceRouteWorker, VoiceRouteCapture}

// CaptureTaskResult is what happened to one mute/deafen task handed to a capture client.
type CaptureTaskResult string

const (
	CaptureTaskApplied   CaptureTaskResult = "applied"   // the capture client acknowledged the change
	CaptureTaskThrottled CaptureTaskResult = "throttled" // the bot withheld the task to protect the client's rate limit
	CaptureTaskUnacked   CaptureTaskResult = "unacked"   // no ack before the timeout; the client is blacklisted
	CaptureTaskError     CaptureTaskResult = "error"     // the task could not be published or subscribed to
)

var captureTaskResults = [...]CaptureTaskResult{CaptureTaskApplied, CaptureTaskThrottled, CaptureTaskUnacked, CaptureTaskError}

// EndReason is why a game was ended. It is a small fixed set; the details (who, which notice) belong in logs.
type EndReason string

const (
	EndReasonManual          EndReason = "manual"           // /end
	EndReasonReplaced        EndReason = "replaced"         // /new in a channel that already had a game
	EndReasonInactivity      EndReason = "inactivity"       // the capture stopped sending events
	EndReasonCaptureShutdown EndReason = "capture_shutdown" // the capture service announced a restart
	EndReasonCriticalNotice  EndReason = "critical_notice"  // operators ended every game
	EndReasonOther           EndReason = "other"
)

var endReasons = [...]EndReason{EndReasonManual, EndReasonReplaced, EndReasonInactivity, EndReasonCaptureShutdown, EndReasonCriticalNotice, EndReasonOther}

// CleanupStep is one of the things that must happen when a game ends early.
type CleanupStep string

const (
	CleanupUnmute      CleanupStep = "unmute"       // players were left muted or deafened
	CleanupRecordMatch CleanupStep = "record_match" // the match was not marked aborted in Postgres
	CleanupNotify      CleanupStep = "notify"       // the end-of-game message was not posted
)

var cleanupSteps = [...]CleanupStep{CleanupUnmute, CleanupRecordMatch, CleanupNotify}

// ReminderAction is what happened to a status-message reminder (see bot/reminders.go).
type ReminderAction string

const (
	ReminderShown     ReminderAction = "shown"     // put at the bottom of a game's status message
	ReminderDismissed ReminderAction = "dismissed" // hidden for a week by an admin
)

var reminderActions = [...]ReminderAction{ReminderShown, ReminderDismissed}

// AdoptSource is how a process came to subscribe to a game another process created.
type AdoptSource string

const (
	AdoptAnnounce    AdoptSource = "announce"     // the creating or draining process announced it
	AdoptDiscovery   AdoptSource = "discovery"    // the periodic scan of recently active games found it
	AdoptGuildCreate AdoptSource = "guild_create" // the shard reconnected and resubscribed to the guild's games
)

var adoptSources = [...]AdoptSource{AdoptAnnounce, AdoptDiscovery, AdoptGuildCreate}

// LockKind is which of the bot's Redis locks an observation is about.
type LockKind string

const (
	LockGameState LockKind = "game_state" // guards one game's state blob
	LockNoGame    LockKind = "no_game"    // a state request that resolved to no game; guards the guild instead
	LockVoice     LockKind = "voice"      // holds voice-state handling back while a round of mutes is applied
	LockSnowflake LockKind = "snowflake"  // lets one process handle a Discord event that several received
)

// LockResult is how one attempt to take a Redis lock ended, after the attempt's own retries.
type LockResult string

const (
	LockObtained  LockResult = "obtained"
	LockContended LockResult = "contended" // still held elsewhere when the retries ran out
	LockError     LockResult = "error"     // Redis could not be asked
)

// Metrics holds every Prometheus collector for one bot process, across all of its shards.
type Metrics struct {
	workerGuilds     *prometheus.GaugeVec
	workerGuildLimit *prometheus.GaugeVec
	reminders        *prometheus.CounterVec
	// operations are activity counters, not an exact count of HTTP requests or successful responses.
	operations *prometheus.CounterVec

	voiceChanges      *prometheus.CounterVec
	workerFailures    prometheus.Counter
	captureTasks      *prometheus.CounterVec
	muteBatchDuration *prometheus.HistogramVec

	activeGames     prometheus.Gauge
	gamesStarted    prometheus.Counter
	gamesEnded      *prometheus.CounterVec
	cleanupFailures *prometheus.CounterVec

	// Consumer-lease and handover activity between processes sharing a shard. See bot/lease.go.
	leaseLost       prometheus.Counter
	leaseWaits      prometheus.Counter
	gamesAdopted    *prometheus.CounterVec
	gamesHandedOver prometheus.Counter

	// Redis lock activity, by kind of lock and by the function that asked for it. See bot/lock_tracking.go.
	lockAttempts *prometheus.CounterVec
	lockWait     *prometheus.HistogramVec
	lockHold     *prometheus.HistogramVec
	lockExpired  *prometheus.CounterVec
}

// DefaultMetrics is shared by the bot and token provider and is registered once per process.
var DefaultMetrics = NewMetrics(prometheus.DefaultRegisterer)

func NewMetrics(registry prometheus.Registerer) *Metrics {
	m := &Metrics{
		workerGuilds: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "automuteus_worker_guilds",
			Help: "Servers each worker bot is a member of, as last seen by this process's gateway for it.",
		}, []string{"worker"}),
		workerGuildLimit: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "automuteus_worker_guild_limit",
			Help: "Most servers Discord lets each worker bot join. Absent for verified bots, which have no limit.",
		}, []string{"worker"}),
		reminders: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "automuteus_reminders_total",
			Help: "Status-message reminders put on games, and hidden for a week by admins, by kind.",
		}, []string{"kind", "action"}),
		operations: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "automuteus_discord_operations_total",
			Help: "Coarse Discord message activity and observed rate limits in this process; not an exact HTTP request count.",
		}, []string{"type"}),
		voiceChanges: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "automuteus_voice_changes_total",
			Help: "Final outcome of each requested mute/deafen change, by the route that last handled it.",
		}, []string{"route", "outcome"}),
		workerFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "automuteus_worker_voice_failures_total",
			Help: "Mute/deafen attempts on a premium worker token that failed and fell back to another route.",
		}),
		captureTasks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "automuteus_capture_mute_tasks_total",
			Help: "Mute/deafen tasks routed to capture clients, by result. Games without a capture client able to mute are not counted.",
		}, []string{"result"}),
		muteBatchDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "automuteus_mute_batch_duration_seconds",
			Help:    "Wall time to apply one batch of mute/deafen changes across all routes, by whether the guild's tier includes priority mute bots.",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
		}, []string{"workers"}),
		activeGames: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "automuteus_active_games",
			Help: "Games whose capture events this process is currently subscribed to.",
		}),
		gamesStarted: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "automuteus_games_started_total",
			Help: "Games started with /new in this process.",
		}),
		gamesEnded: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "automuteus_games_ended_total",
			Help: "Games ended in this process, by reason.",
		}, []string{"reason"}),
		cleanupFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "automuteus_game_cleanup_failures_total",
			Help: "End-of-game cleanup steps that failed, by step.",
		}, []string{"step"}),
		leaseLost: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "automuteus_consumer_lease_lost_total",
			Help: "Times this process found a game's consumer lease held elsewhere while it believed it held it: a renewal failed or a burst stalled past the lease TTL. Should stay at zero.",
		}),
		leaseWaits: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "automuteus_consumer_lease_waits_total",
			Help: "End-of-game requests that had to wait for another process to finish a burst of capture events before cleaning up.",
		}),
		gamesAdopted: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "automuteus_games_adopted_total",
			Help: "Games created by another process that this process subscribed to as a standby consumer, by how it learned of them.",
		}, []string{"source"}),
		gamesHandedOver: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "automuteus_games_handed_over_total",
			Help: "Games whose consumer lease this process released mid-burst while draining, leaving queued events for a standby.",
		}),
		lockAttempts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "automuteus_redis_lock_attempts_total",
			Help: "Attempts to take a Redis lock, by kind of lock, the function asking, and result. For snowflake locks, contended is the normal result in the process that loses the event to its twin.",
		}, []string{"kind", "op", "result"}),
		lockWait: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "automuteus_redis_lock_wait_seconds",
			Help:    "Time spent obtaining a Redis lock, for attempts that obtained it. A contended attempt polls every 100ms.",
			Buckets: []float64{0.001, 0.005, 0.025, 0.1, 0.25, 0.5, 1, 2.5},
		}, []string{"kind", "op"}),
		lockHold: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "automuteus_redis_lock_hold_seconds",
			Help:    "Time between obtaining a Redis lock and releasing it. Game state locks expire after 0.25s and snowflake locks after 3s, so holds above those ran unprotected.",
			Buckets: []float64{0.005, 0.025, 0.1, 0.25, 0.5, 1, 3, 10, 30},
		}, []string{"kind", "op"}),
		lockExpired: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "automuteus_redis_lock_expired_total",
			Help: "Redis locks that had already expired when their holder released them, so another holder may have overwritten the work done under them.",
		}, []string{"kind", "op"}),
	}

	// Expose every label combination as zero so absent series read as "nothing happened", not "not scraped".
	for _, name := range metricTypeStrings {
		m.operations.WithLabelValues(name)
	}
	for _, route := range voiceRoutes {
		m.voiceChanges.WithLabelValues(string(route), "applied")
		m.voiceChanges.WithLabelValues(string(route), "failed")
	}
	for _, result := range captureTaskResults {
		m.captureTasks.WithLabelValues(string(result))
	}
	for _, reason := range endReasons {
		m.gamesEnded.WithLabelValues(string(reason))
	}
	for _, step := range cleanupSteps {
		m.cleanupFailures.WithLabelValues(string(step))
	}
	for _, source := range adoptSources {
		m.gamesAdopted.WithLabelValues(string(source))
	}

	registry.MustRegister(m.operations, m.voiceChanges, m.workerFailures, m.captureTasks, m.muteBatchDuration,
		m.activeGames, m.gamesStarted, m.gamesEnded, m.cleanupFailures,
		m.leaseLost, m.leaseWaits, m.gamesAdopted, m.gamesHandedOver)
	registry.MustRegister(m.workerGuilds, m.workerGuildLimit, m.reminders)
	// The op label is whichever function asked for the lock, so these series appear on first use instead of at zero.
	registry.MustRegister(m.lockAttempts, m.lockWait, m.lockHold, m.lockExpired)
	return m
}

func (m *Metrics) RecordDiscordRequests(requestType EventType, num int64) {
	if num > 0 {
		m.operations.WithLabelValues(metricTypeStrings[requestType]).Add(float64(num))
	}
}

// RecordVoiceChange counts the final outcome for one user in a mute/deafen batch, after any fallbacks.
func (m *Metrics) RecordVoiceChange(route VoiceRoute, applied bool) {
	outcome := "failed"
	if applied {
		outcome = "applied"
	}
	m.voiceChanges.WithLabelValues(string(route), outcome).Inc()
}

// RecordWorkerFailure counts a worker-token attempt that failed; the user is retried on another route.
func (m *Metrics) RecordWorkerFailure() {
	m.workerFailures.Inc()
}

// SetWorkerGuilds records how many servers a worker bot is in, and how many it may join; limit 0 means no limit.
func (m *Metrics) SetWorkerGuilds(worker string, guilds, limit int) {
	m.workerGuilds.WithLabelValues(worker).Set(float64(guilds))
	if limit > 0 {
		m.workerGuildLimit.WithLabelValues(worker).Set(float64(limit))
	} else {
		m.workerGuildLimit.DeleteLabelValues(worker)
	}
}

// RecordCaptureTask counts one task handed to (or withheld from) a capture client.
func (m *Metrics) RecordCaptureTask(result CaptureTaskResult) {
	m.captureTasks.WithLabelValues(string(result)).Inc()
}

// ObserveMuteBatch records how long one ModifyUsers call took end to end. workers is whether the guild's tier
// includes priority mute bots, so the slow-mute threshold can be tuned against the guilds it applies to.
func (m *Metrics) ObserveMuteBatch(elapsed time.Duration, workers bool) {
	label := "none"
	if workers {
		label = "included"
	}
	m.muteBatchDuration.WithLabelValues(label).Observe(elapsed.Seconds())
}

// AddActiveGames adjusts the process-wide count when a shard starts or stops
// tracking a game. Each shard must report only changes to its tracked set.
func (m *Metrics) AddActiveGames(delta int) {
	m.activeGames.Add(float64(delta))
}

func (m *Metrics) RecordGameStarted() {
	m.gamesStarted.Inc()
}

// RecordGameEnded counts a game ending. Reasons outside the fixed set are folded into "other".
func (m *Metrics) RecordGameEnded(reason EndReason) {
	m.gamesEnded.WithLabelValues(string(reason.known())).Inc()
}

// RecordCleanupFailure counts an end-of-game step that did not complete.
func (m *Metrics) RecordCleanupFailure(step CleanupStep) {
	m.cleanupFailures.WithLabelValues(string(step)).Inc()
}

// RecordLeaseLost counts a consumer lease this process believed it held turning out to be held elsewhere.
func (m *Metrics) RecordLeaseLost() {
	m.leaseLost.Inc()
}

// RecordLeaseWait counts an end-of-game request that found the consumer lease taken and had to wait for it.
func (m *Metrics) RecordLeaseWait() {
	m.leaseWaits.Inc()
}

// RecordGameAdopted counts a subscription to a game another process created. Unknown sources fold into "announce"
// so a new caller cannot grow the metric's cardinality.
func (m *Metrics) RecordGameAdopted(source AdoptSource) {
	m.gamesAdopted.WithLabelValues(string(source.known())).Inc()
}

// ExposeReminderKinds exposes every action for each reminder kind as zero, like the other labeled counters. The kinds
// are defined by the bot, so it calls this at startup.
func (m *Metrics) ExposeReminderKinds(kinds ...string) {
	for _, kind := range kinds {
		for _, action := range reminderActions {
			m.reminders.WithLabelValues(kind, string(action))
		}
	}
}

// RecordReminder counts one reminder of kind being shown on a game or dismissed.
func (m *Metrics) RecordReminder(kind string, action ReminderAction) {
	m.reminders.WithLabelValues(kind, string(action)).Inc()
}

// RecordGameHandedOver counts a game whose lease this process released mid-burst while draining.
func (m *Metrics) RecordGameHandedOver() {
	m.gamesHandedOver.Inc()
}

// RecordLockAttempt counts one attempt to take a Redis lock, and for a successful one, how long it waited.
func (m *Metrics) RecordLockAttempt(kind LockKind, op string, result LockResult, wait time.Duration) {
	// Export the rare outcomes at zero from a call site's first attempt. A counter that first appears already
	// incremented shows no increase, so each call site's first lost or expired lock would otherwise go unseen.
	m.lockAttempts.WithLabelValues(string(kind), op, string(LockContended))
	m.lockExpired.WithLabelValues(string(kind), op)

	m.lockAttempts.WithLabelValues(string(kind), op, string(result)).Inc()
	if result == LockObtained {
		m.lockWait.WithLabelValues(string(kind), op).Observe(wait.Seconds())
	}
}

// RecordLockReleased records how long a Redis lock was held, and whether it had expired by the time it was released.
func (m *Metrics) RecordLockReleased(kind LockKind, op string, held time.Duration, expired bool) {
	m.lockHold.WithLabelValues(string(kind), op).Observe(held.Seconds())
	if expired {
		m.lockExpired.WithLabelValues(string(kind), op).Inc()
	}
}

func (s AdoptSource) known() AdoptSource {
	for _, known := range adoptSources {
		if s == known {
			return s
		}
	}
	return AdoptAnnounce
}

// known maps arbitrary reasons onto the fixed label set, so a new caller cannot grow the metric's cardinality.
func (r EndReason) known() EndReason {
	for _, known := range endReasons {
		if r == known {
			return r
		}
	}
	return EndReasonOther
}

func metricsHandler(gatherer prometheus.Gatherer) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(gatherer, promhttp.HandlerOpts{}))
	return mux
}

func PrometheusMetricsServer(port string) error {
	return http.ListenAndServe(":"+port, metricsHandler(prometheus.DefaultGatherer))
}
