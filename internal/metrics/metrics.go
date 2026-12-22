// Package metrics: label values are few and fixed, never IDs; each value
// is a separate time series.
package metrics

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	// API

	HTTPRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "http_requests_total",
		Help: "HTTP requests by route pattern and status code.",
	}, []string{"route", "code"})

	HTTPDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "http_request_duration_seconds",
		Help:    "HTTP request latency by route pattern.",
		Buckets: prometheus.DefBuckets,
	}, []string{"route"})

	OutboxBacklog = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "outbox_backlog",
		Help: "Tasks written to the outbox and not yet published to the queue.",
	})

	// Donation outcomes: the base for the SLI.

	StatusChanges = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "donation_status_changes_total",
		Help: "Donation status changes by new status and by what made them (worker, webhook, reconciler).",
	}, []string{"status", "source"})

	WebhookEvents = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "webhook_events_total",
		Help: "Provider webhooks by result: applied, duplicate, rejected (bad signature), ignored (unknown type), error.",
	}, []string{"result"})

	// Worker

	ProviderCalls = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "provider_calls_total",
		Help: "Charge calls by result: succeeded, declined, timeout, error, breaker_open (not sent).",
	}, []string{"result"})

	ProviderDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "provider_call_duration_seconds",
		Help:    "Latency of charge calls that were sent to the provider.",
		Buckets: prometheus.DefBuckets,
	})

	BreakerState = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "circuit_breaker_state",
		Help: "Circuit breaker in front of the provider: 0 closed, 1 open, 2 half-open.",
	})

	QueuePending = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "queue_pending_tasks",
		Help: "Tasks not done yet: waiting in the stream plus taken and not acked. The queue's lag.",
	})

	TaskRetries = promauto.NewCounter(prometheus.CounterOpts{
		Name: "task_retries_total",
		Help: "Tasks handed back to the queue to be tried again later.",
	})

	TaskGiveUps = promauto.NewCounter(prometheus.CounterOpts{
		Name: "task_give_ups_total",
		Help: "Tasks dropped after too many attempts; reconciliation picks up their donations.",
	})

	// A gauge, not a counter: every audit pass recounts the whole report window.
	ProviderMismatches = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "provider_mismatches",
		Help: "Donations whose records disagree with the payment provider's report, by kind.",
	}, []string{"kind"})
	ReconcileRequeues = promauto.NewCounter(prometheus.CounterOpts{
		Name: "reconcile_requeues_total",
		Help: "Stuck pending donations whose task the reconciler sent again.",
	})
)

func Handler() http.Handler { return promhttp.Handler() }

// Instrument labels by the matched pattern, not the path.
func Instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rec, r)
		route := r.Pattern
		if route == "" {
			route = "unmatched"
		}
		HTTPRequests.WithLabelValues(route, strconv.Itoa(rec.code)).Inc()
		HTTPDuration.WithLabelValues(route).Observe(time.Since(start).Seconds())
	})
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}
