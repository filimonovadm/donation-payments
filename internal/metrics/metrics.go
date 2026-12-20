// Package metrics holds every Prometheus metric of the service in one
// place. They live in the default registry, which also carries the Go
// runtime and process metrics; Handler serves them all.
//
// Labels only take a few fixed values (a route pattern, a status), never
// IDs or keys: each label value is a separate time series.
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
)

// Handler serves the metrics for Prometheus to scrape.
func Handler() http.Handler { return promhttp.Handler() }

// Instrument counts and times every request that next serves. The route
// label is the pattern the mux matched (r.Pattern, "GET /donations/{id}"),
// so one route is one series whatever the IDs in the path.
func Instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rec, r)
		route := r.Pattern
		if route == "" {
			route = "unmatched" // 404 from the mux: do not let random paths become series
		}
		HTTPRequests.WithLabelValues(route, strconv.Itoa(rec.code)).Inc()
		HTTPDuration.WithLabelValues(route).Observe(time.Since(start).Seconds())
	})
}

// statusRecorder remembers the status code a handler wrote.
type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}
