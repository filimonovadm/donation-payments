package metrics

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestInstrument_LabelsByRoutePatternAndCode(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /things/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == "missing" {
			w.WriteHeader(http.StatusNotFound)
		}
	})
	h := Instrument(mux)

	before200 := testutil.ToFloat64(HTTPRequests.WithLabelValues("GET /things/{id}", "200"))
	before404 := testutil.ToFloat64(HTTPRequests.WithLabelValues("GET /things/{id}", "404"))
	beforeUnmatched := testutil.ToFloat64(HTTPRequests.WithLabelValues("unmatched", "404"))

	for _, path := range []string{"/things/1", "/things/2", "/things/missing", "/nowhere/42"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}

	if d := testutil.ToFloat64(HTTPRequests.WithLabelValues("GET /things/{id}", "200")) - before200; d != 2 {
		t.Errorf("two IDs must be one series: got %v requests, want 2", d)
	}
	if d := testutil.ToFloat64(HTTPRequests.WithLabelValues("GET /things/{id}", "404")) - before404; d != 1 {
		t.Errorf("404 from the handler: got %v, want 1", d)
	}
	if d := testutil.ToFloat64(HTTPRequests.WithLabelValues("unmatched", "404")) - beforeUnmatched; d != 1 {
		t.Errorf("unknown path: got %v, want 1 under \"unmatched\"", d)
	}
	if n := testutil.CollectAndCount(HTTPRequests); n > 4 {
		t.Errorf("%d series: a path or ID leaked into the labels", n)
	}
}
