package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// histogramCount totals the observations across every series of a histogram family.
func histogramCount(t *testing.T, registry *prometheus.Registry, family string) uint64 {
	t.Helper()
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var total uint64
	for _, f := range families {
		if f.GetName() != family {
			continue
		}
		for _, metric := range f.Metric {
			total += metric.GetHistogram().GetSampleCount()
		}
	}
	return total
}

func TestMetricsRedisLocks(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := NewMetrics(registry)

	metrics.RecordLockAttempt(LockGameState, "processPlayer", LockObtained, 3*time.Millisecond)
	metrics.RecordLockAttempt(LockGameState, "processPlayer", LockContended, time.Second)
	metrics.RecordLockAttempt(LockSnowflake, "slashCommandHandler", LockError, 0)
	metrics.RecordLockReleased(LockGameState, "processPlayer", 400*time.Millisecond, true)
	metrics.RecordLockReleased(LockGameState, "processPlayer", time.Millisecond, false)

	for labels, want := range map[[3]string]float64{
		{"game_state", "processPlayer", "obtained"}:   1,
		{"game_state", "processPlayer", "contended"}:  1,
		{"snowflake", "slashCommandHandler", "error"}: 1,
	} {
		if got := testutil.ToFloat64(metrics.lockAttempts.WithLabelValues(labels[0], labels[1], labels[2])); got != want {
			t.Errorf("lock attempts %v = %v, want %v", labels, got, want)
		}
	}
	if got := testutil.ToFloat64(metrics.lockExpired.WithLabelValues("game_state", "processPlayer")); got != 1 {
		t.Errorf("expired locks = %v, want 1", got)
	}
	// only an obtained lock has a wait worth plotting: a contended attempt always waits out its retries
	if got := histogramCount(t, registry, "automuteus_redis_lock_wait_seconds"); got != 1 {
		t.Errorf("lock wait observations = %d, want 1", got)
	}
	if got := histogramCount(t, registry, "automuteus_redis_lock_hold_seconds"); got != 2 {
		t.Errorf("lock hold observations = %d, want 2", got)
	}
}

// A lost or expired lock is rare, and a rate over a counter cannot see the sample that creates the series, so both
// must already be exported at zero by the time a call site first loses a lock or lets one expire.
func TestMetricsRedisLocks_RareOutcomesStartAtZero(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := NewMetrics(registry)

	metrics.RecordLockAttempt(LockGameState, "processPlayer", LockObtained, time.Millisecond)

	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	exported := make(map[string]float64)
	for _, f := range families {
		for _, metric := range f.Metric {
			key := f.GetName()
			for _, label := range metric.Label {
				key += " " + label.GetValue()
			}
			exported[key] = metric.GetCounter().GetValue()
		}
	}
	for _, series := range []string{
		"automuteus_redis_lock_attempts_total game_state processPlayer contended",
		"automuteus_redis_lock_expired_total game_state processPlayer",
	} {
		if got, ok := exported[series]; !ok || got != 0 {
			t.Errorf("%s: exported=%v value=%v, want exported at 0", series, ok, got)
		}
	}
}

// counterValues gathers one counter family and returns its values keyed by the value of its single label.
func counterValues(t *testing.T, registry *prometheus.Registry, family, label string) map[string]float64 {
	t.Helper()
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != family {
			continue
		}
		if f.GetType().String() != "COUNTER" {
			t.Fatalf("%s is a %s, want a counter", family, f.GetType())
		}
		counts := make(map[string]float64)
		for _, metric := range f.Metric {
			labels := metric.GetLabel()
			if len(labels) != 1 || labels[0].GetName() != label {
				t.Fatalf("%s must have only a %s label, got %v", family, label, labels)
			}
			counts[labels[0].GetValue()] = metric.GetCounter().GetValue()
		}
		return counts
	}
	t.Fatalf("metric family %s not registered", family)
	return nil
}

func operationCounts(t *testing.T, registry *prometheus.Registry) map[string]float64 {
	t.Helper()
	return counterValues(t, registry, "automuteus_discord_operations_total", "type")
}

func TestMetricsConcurrentRecordingAndProcessIsolation(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := NewMetrics(registry)
	otherRegistry := prometheus.NewRegistry()
	NewMetrics(otherRegistry)

	var workers sync.WaitGroup
	for i := 0; i < 32; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for j := 0; j < 100; j++ {
				metrics.RecordDiscordRequests(MessageEdit, 3)
				metrics.RecordDiscordRequests(MessageCreateDelete, 1)
			}
		}()
	}
	workers.Wait()
	metrics.RecordDiscordRequests(MessageEdit, 0)
	metrics.RecordDiscordRequests(MessageEdit, -1)
	metrics.RecordDiscordRequests(MessageCreateDelete, 2)
	metrics.RecordDiscordRequests(RateLimited, 1)

	want := map[string]float64{
		"message_edit":          9600,
		"message_create_delete": 3202,
		"rate_limited":          1,
	}
	got := operationCounts(t, registry)
	if len(got) != len(want) {
		t.Fatalf("counts = %v, want exactly three operation categories", got)
	}
	for name, count := range want {
		if got[name] != count {
			t.Errorf("%s = %v, want %v", name, got[name], count)
		}
	}
	other := operationCounts(t, otherRegistry)
	for name := range want {
		if count, ok := other[name]; !ok || count != 0 {
			t.Errorf("independent process counter %s = %v (present %v), want zero", name, count, ok)
		}
	}
}

func TestMetricsEndpointExposesProcessCounters(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := NewMetrics(registry)
	metrics.RecordDiscordRequests(MessageEdit, 7)

	// Constructing handlers must not register collectors or routes in the global registry/mux again.
	for i := 0; i < 2; i++ {
		handler := metricsHandler(registry)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if response.Code != http.StatusOK {
			t.Fatalf("scrape status = %d: %s", response.Code, response.Body.String())
		}
		body := response.Body.String()
		if !strings.Contains(body, "# TYPE automuteus_discord_operations_total counter") ||
			!strings.Contains(body, `automuteus_discord_operations_total{type="message_edit"} 7`) {
			t.Fatalf("unexpected scrape output: %s", body)
		}
		if strings.Contains(body, "nodeID") || strings.Contains(body, "discord_requests_by_node_and_type") {
			t.Fatalf("scrape still exposes legacy node-attributed counters: %s", body)
		}
	}
}

func TestMetricsGameLifecycleAndCleanupLabelsAreFixed(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := NewMetrics(registry)

	metrics.RecordGameStarted()
	metrics.RecordGameStarted()
	metrics.AddActiveGames(2)
	metrics.RecordGameEnded(EndReasonManual)
	metrics.RecordGameEnded(EndReasonInactivity)
	metrics.RecordGameEnded(EndReason("ended by 12345")) // free text must not become a new series
	metrics.RecordGameEnded("")
	metrics.AddActiveGames(-2)
	metrics.RecordCleanupFailure(CleanupUnmute)

	if got := testutil.ToFloat64(metrics.gamesStarted); got != 2 {
		t.Errorf("games started = %v, want 2", got)
	}
	if got := testutil.ToFloat64(metrics.activeGames); got != 0 {
		t.Errorf("active games = %v, want 0 after both games ended", got)
	}
	ended := counterValues(t, registry, "automuteus_games_ended_total", "reason")
	wantEnded := map[string]float64{"manual": 1, "inactivity": 1, "other": 2, "replaced": 0, "capture_shutdown": 0, "critical_notice": 0}
	if len(ended) != len(wantEnded) {
		t.Fatalf("ended reasons = %v, want exactly the fixed set %v", ended, wantEnded)
	}
	for reason, want := range wantEnded {
		if ended[reason] != want {
			t.Errorf("games ended %s = %v, want %v", reason, ended[reason], want)
		}
	}
	cleanup := counterValues(t, registry, "automuteus_game_cleanup_failures_total", "step")
	if cleanup["unmute"] != 1 || cleanup["record_match"] != 0 || cleanup["notify"] != 0 || len(cleanup) != 3 {
		t.Errorf("cleanup failures = %v, want unmute=1 and the other two steps present at zero", cleanup)
	}
}

func TestMetricsLeaseAndHandoverCounters(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := NewMetrics(registry)

	metrics.RecordLeaseLost()
	metrics.RecordLeaseWait()
	metrics.RecordLeaseWait()
	metrics.RecordGameAdopted(AdoptDiscovery)
	metrics.RecordGameAdopted(AdoptSource("made up")) // free text must not become a new series
	metrics.RecordGameHandedOver()

	if got := testutil.ToFloat64(metrics.leaseLost); got != 1 {
		t.Errorf("lease lost = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.leaseWaits); got != 2 {
		t.Errorf("lease waits = %v, want 2", got)
	}
	if got := testutil.ToFloat64(metrics.gamesHandedOver); got != 1 {
		t.Errorf("games handed over = %v, want 1", got)
	}
	adopted := counterValues(t, registry, "automuteus_games_adopted_total", "source")
	want := map[string]float64{"announce": 1, "discovery": 1, "guild_create": 0}
	if len(adopted) != len(want) {
		t.Fatalf("adopt sources = %v, want exactly the fixed set %v", adopted, want)
	}
	for source, n := range want {
		if adopted[source] != n {
			t.Errorf("games adopted %s = %v, want %v", source, adopted[source], n)
		}
	}
}

func TestMetricsReminders(t *testing.T) {
	registry := prometheus.NewRegistry()
	m := NewMetrics(registry)
	m.ExposeReminderKinds("missing-workers", "slow-mutes")
	m.RecordReminder("slow-mutes", ReminderShown)
	m.RecordReminder("slow-mutes", ReminderShown)
	m.RecordReminder("slow-mutes", ReminderDismissed)

	response := httptest.NewRecorder()
	metricsHandler(registry).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, line := range []string{
		`automuteus_reminders_total{action="shown",kind="slow-mutes"} 2`,
		`automuteus_reminders_total{action="dismissed",kind="slow-mutes"} 1`,
		`automuteus_reminders_total{action="shown",kind="missing-workers"} 0`,
		`automuteus_reminders_total{action="dismissed",kind="missing-workers"} 0`,
	} {
		if !strings.Contains(response.Body.String(), line) {
			t.Errorf("metrics endpoint missing %q:\n%s", line, response.Body.String())
		}
	}
	if strings.Contains(response.Body.String(), "automuteus_worker_cleanup") {
		t.Error("worker cleanup metrics are still exposed")
	}
}

func TestMetricsVoiceOutcomesAndBatchDuration(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := NewMetrics(registry)

	metrics.RecordVoiceChange(VoiceRouteCapture, true)
	metrics.RecordVoiceChange(VoiceRoutePrimary, true)
	metrics.RecordVoiceChange(VoiceRoutePrimary, false)
	metrics.RecordWorkerFailure()
	metrics.RecordCaptureTask(CaptureTaskThrottled)
	metrics.RecordCaptureTask(CaptureTaskUnacked)
	metrics.ObserveMuteBatch(300*time.Millisecond, false)
	metrics.ObserveMuteBatch(7*time.Second, false)
	metrics.ObserveMuteBatch(time.Second, true)

	want := []struct {
		route   VoiceRoute
		outcome string
		count   float64
	}{
		{VoiceRouteCapture, "applied", 1},
		{VoiceRoutePrimary, "applied", 1},
		{VoiceRoutePrimary, "failed", 1},
		{VoiceRouteWorker, "applied", 0},
		{VoiceRouteWorker, "failed", 0},
		{VoiceRouteCapture, "failed", 0},
	}
	for _, w := range want {
		if got := testutil.ToFloat64(metrics.voiceChanges.WithLabelValues(string(w.route), w.outcome)); got != w.count {
			t.Errorf("voice changes {route=%s,outcome=%s} = %v, want %v", w.route, w.outcome, got, w.count)
		}
	}
	if got := testutil.ToFloat64(metrics.workerFailures); got != 1 {
		t.Errorf("worker failures = %v, want 1", got)
	}
	capture := counterValues(t, registry, "automuteus_capture_mute_tasks_total", "result")
	if capture["throttled"] != 1 || capture["unacked"] != 1 || capture["applied"] != 0 || capture["error"] != 0 || len(capture) != 4 {
		t.Errorf("capture tasks = %v", capture)
	}
	// Capture throttling is the bot's own decision and must not be reported as a Discord rate limit.
	if got := operationCounts(t, registry)["rate_limited"]; got != 0 {
		t.Errorf("rate_limited = %v, want 0 when only capture throttling happened", got)
	}

	handler := metricsHandler(registry)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := response.Body.String()
	for _, line := range []string{
		"# TYPE automuteus_mute_batch_duration_seconds histogram",
		`automuteus_mute_batch_duration_seconds_bucket{workers="none",le="0.5"} 1`,
		`automuteus_mute_batch_duration_seconds_bucket{workers="none",le="10"} 2`,
		`automuteus_mute_batch_duration_seconds_count{workers="none"} 2`,
		`automuteus_mute_batch_duration_seconds_count{workers="included"} 1`,
		"# TYPE automuteus_active_games gauge",
	} {
		if !strings.Contains(body, line) {
			t.Errorf("scrape output missing %q:\n%s", line, body)
		}
	}
}
