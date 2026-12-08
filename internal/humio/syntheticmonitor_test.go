package humio_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/humio/humio-operator/internal/api"
	"github.com/humio/humio-operator/internal/humio"
)

// newSyntheticTestFixture creates a humio.ClientConfig and an api.Client
// pointing at the given test HTTP server handler.
func newSyntheticTestFixture(t *testing.T, handler http.Handler) (*humio.ClientConfig, *api.Client) {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parsing test server URL: %v", err)
	}

	apiClient := api.NewClient(api.Config{
		Address: u,
		Token:   "test-token",
	})

	cc := humio.NewClient(logr.Discard(), "test-agent")
	return cc, apiClient
}

// ---------------------------------------------------------------------------
// HealthJSON
// ---------------------------------------------------------------------------

func TestSyntheticMonitor_HealthJSON(t *testing.T) {
	t.Run("success returns populated response", func(t *testing.T) {
		var requestReceived bool
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestReceived = true
			if r.Method != http.MethodGet || r.URL.Path != "/api/v1/health-json" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"status": "WARN",
				"statusMessage": "disk is close to full",
				"version": "1.200.0",
				"uptime": "2 days",
				"downs": [],
				"warnings": [{"name": "primary-disk-usage", "status": "WARN", "statusMessage": "disk is close to full", "fields": {"usage": "91.0%"}}],
				"oks": [{"name": "global-topic", "status": "OK", "statusMessage": "", "fields": {}}]
			}`)
		})
		cc, client := newSyntheticTestFixture(t, handler)

		resp, err := cc.HealthJSON(context.Background(), client)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !requestReceived {
			t.Error("expected server to receive health request")
		}
		if resp == nil {
			t.Fatal("expected non-nil HealthResponse")
		}
		if resp.Status != "WARN" {
			t.Errorf("expected status WARN, got %q", resp.Status)
		}
		checks := map[string]string{}
		for _, check := range resp.AllChecks() {
			checks[check.Name] = check.Status
		}
		wantChecks := map[string]string{"global-topic": "OK", "primary-disk-usage": "WARN"}
		if !maps.Equal(checks, wantChecks) {
			t.Errorf("expected checks %v, got %v", wantChecks, checks)
		}
	})

	t.Run("HTTP 503 with health body returns DOWN response", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{
				"status": "DOWN",
				"statusMessage": "global topic is unavailable",
				"version": "1.200.0",
				"uptime": "2 days",
				"downs": [{"name": "global-topic", "status": "DOWN", "statusMessage": "global topic is unavailable", "fields": {}}],
				"warnings": [],
				"oks": []
			}`)
		})
		cc, client := newSyntheticTestFixture(t, handler)

		resp, err := cc.HealthJSON(context.Background(), client)
		if err != nil {
			t.Fatalf("a DOWN cluster must be returned as a response, not an error: %v", err)
		}
		if resp.Status != "DOWN" {
			t.Errorf("expected status DOWN, got %q", resp.Status)
		}
		if len(resp.Downs) != 1 || resp.Downs[0].Name != "global-topic" {
			t.Errorf("expected the global-topic check to be down, got %+v", resp.Downs)
		}
	})

	t.Run("HTTP 503 without health body returns error", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "<html>Service Unavailable</html>")
		})
		cc, client := newSyntheticTestFixture(t, handler)

		resp, err := cc.HealthJSON(context.Background(), client)
		if err == nil {
			t.Fatal("expected error for HTTP 503 without a health body")
		}
		if resp != nil {
			t.Error("expected nil response on error")
		}
		if !strings.Contains(err.Error(), "health endpoint returned HTTP 503") {
			t.Errorf("error should contain 'health endpoint returned HTTP 503', got: %v", err)
		}
	})

	t.Run("HTTP 500 returns descriptive error", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		})
		cc, client := newSyntheticTestFixture(t, handler)

		resp, err := cc.HealthJSON(context.Background(), client)
		if err == nil {
			t.Fatal("expected error for HTTP 500")
		}
		if resp != nil {
			t.Error("expected nil response on error")
		}
		if !strings.Contains(err.Error(), "health endpoint returned HTTP 500") {
			t.Errorf("error should contain 'health endpoint returned HTTP 500', got: %v", err)
		}
	})

	t.Run("unreachable cluster returns error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // cancel immediately to simulate unreachable

		handler := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
			t.Error("handler should not be called for cancelled context")
		})
		cc, client := newSyntheticTestFixture(t, handler)

		resp, err := cc.HealthJSON(ctx, client)
		if err == nil {
			t.Fatal("expected error for cancelled context")
		}
		if resp != nil {
			t.Error("expected nil response on error")
		}
	})
}

// ---------------------------------------------------------------------------
// IngestSyntheticEvent
// ---------------------------------------------------------------------------

func TestSyntheticMonitor_IngestSyntheticEvent(t *testing.T) {
	t.Run("success sends event to the repository ingest endpoint", func(t *testing.T) {
		var requestReceived bool
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestReceived = true
			if r.Method != http.MethodPost {
				t.Errorf("expected POST, got %s", r.Method)
			}
			if r.URL.Path != "/api/v1/repositories/test-repo/ingest" {
				t.Errorf("expected path /api/v1/repositories/test-repo/ingest, got %s", r.URL.Path)
			}
			// The payload must use the structured tags+events format
			var payload []struct {
				Tags   map[string]string `json:"tags"`
				Events []struct {
					Timestamp  string            `json:"timestamp"`
					Rawstring  string            `json:"rawstring"`
					Attributes map[string]string `json:"attributes"`
				} `json:"events"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("decoding ingest payload: %v", err)
			}
			if len(payload) != 1 || len(payload[0].Events) != 1 {
				t.Errorf("expected 1 payload entry with 1 event, got %+v", payload)
			} else {
				// Each distinct tag set is a LogScale datasource, so the tags hold only fixed values.
				if want := map[string]string{"source": "synthetic-monitor"}; !maps.Equal(payload[0].Tags, want) {
					t.Errorf("expected tags %v, got %v", want, payload[0].Tags)
				}
				event := payload[0].Events[0]
				if event.Attributes["trace_id"] != "trace-456" {
					t.Errorf("expected field trace_id=trace-456, got attributes %v", event.Attributes)
				}
				if event.Rawstring != "event-123" {
					t.Errorf("expected rawstring event-123, got %q", event.Rawstring)
				}
				if _, err := time.Parse(time.RFC3339Nano, event.Timestamp); err != nil {
					t.Errorf("expected an RFC 3339 timestamp, got %q: %v", event.Timestamp, err)
				}
			}
			w.WriteHeader(http.StatusOK)
		})
		cc, client := newSyntheticTestFixture(t, handler)

		err := cc.IngestSyntheticEvent(context.Background(), client, "test-repo", "event-123", "trace-456")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !requestReceived {
			t.Error("expected server to receive ingest request")
		}
	})

	t.Run("HTTP 400 returns descriptive error", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
		})
		cc, client := newSyntheticTestFixture(t, handler)

		err := cc.IngestSyntheticEvent(context.Background(), client, "test-repo", "event-123", "trace-456")
		if err == nil {
			t.Fatal("expected error for HTTP 400")
		}
		if !strings.Contains(err.Error(), "ingest returned HTTP 400") {
			t.Errorf("error should contain 'ingest returned HTTP 400', got: %v", err)
		}
		var rejected *humio.IngestRejectedError
		if errors.As(err, &rejected) {
			t.Errorf("HTTP 400 is an outage, not a rejection: got %v", err)
		}
	})

	// LogScale rejecting the token or the repository is a configuration error: retrying fails the
	// same way, so the controller must not count it against ingest availability.
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		t.Run(fmt.Sprintf("HTTP %d is a rejection", code), func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(code)
			})
			cc, client := newSyntheticTestFixture(t, handler)

			err := cc.IngestSyntheticEvent(context.Background(), client, "test-repo", "event-123", "trace-456")
			var rejected *humio.IngestRejectedError
			if !errors.As(err, &rejected) {
				t.Fatalf("expected *IngestRejectedError, got %T: %v", err, err)
			}
			if rejected.StatusCode != code {
				t.Errorf("expected StatusCode %d, got %d", code, rejected.StatusCode)
			}
			if want := fmt.Sprintf("ingest returned HTTP %d", code); err.Error() != want {
				t.Errorf("expected error %q, got %q", want, err.Error())
			}
		})
	}
}

// ---------------------------------------------------------------------------
// SearchSyntheticEvent
// ---------------------------------------------------------------------------

// queryJobServer serves the QueryJob API of test-repo for a single job. It records the
// query the job was created with, answers polls with polls in order (repeating the last
// one), and records whether the job was deleted.
type queryJobServer struct {
	t         *testing.T
	polls     []string
	query     map[string]any
	pollCount int
	deleted   bool
}

func (s *queryJobServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const jobsPath = "/api/v1/repositories/test-repo/queryjobs"
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == jobsPath:
		if err := json.NewDecoder(r.Body).Decode(&s.query); err != nil {
			s.t.Errorf("decoding query job request: %v", err)
		}
		_, _ = io.WriteString(w, `{"id":"job-1"}`)
	case r.Method == http.MethodGet && r.URL.Path == jobsPath+"/job-1":
		poll := s.polls[min(s.pollCount, len(s.polls)-1)]
		s.pollCount++
		_, _ = io.WriteString(w, poll)
	case r.Method == http.MethodDelete && r.URL.Path == jobsPath+"/job-1":
		s.deleted = true
		w.WriteHeader(http.StatusNoContent)
	default:
		s.t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

func TestSyntheticMonitor_SearchSyntheticEvent(t *testing.T) {
	// LogScale returns @timestamp as a JSON number and @ingesttimestamp as a string, both in epoch milliseconds.
	const foundEvent = `{"@rawstring":"event-123","@timestamp":1794400153005,"@ingesttimestamp":"1794400153025"}`

	t.Run("event found returns its timestamps", func(t *testing.T) {
		server := &queryJobServer{t: t, polls: []string{
			`{"done":true,"events":[` + foundEvent + `],"metaData":{"pollAfter":0}}`,
		}}
		cc, client := newSyntheticTestFixture(t, server)

		event, err := cc.SearchSyntheticEvent(context.Background(), client, "test-repo", "event-123")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if event == nil {
			t.Fatal("expected event to be found")
		}
		if want := time.UnixMilli(1794400153005); !event.Timestamp.Equal(want) {
			t.Errorf("expected Timestamp %v, got %v", want, event.Timestamp)
		}
		if want := time.UnixMilli(1794400153025); !event.IngestTimestamp.Equal(want) {
			t.Errorf("expected IngestTimestamp %v, got %v", want, event.IngestTimestamp)
		}
		// The event ID must be matched exactly, not as a free-text search, over the last 5 minutes.
		if got := server.query["queryString"]; got != `@rawstring="event-123"` {
			t.Errorf(`expected queryString @rawstring="event-123", got %v`, got)
		}
		if got := server.query["start"]; got != "5m" {
			t.Errorf("expected start 5m, got %v", got)
		}
		if got := server.query["end"]; got != "now" {
			t.Errorf("expected end now, got %v", got)
		}
		if !server.deleted {
			t.Error("expected the query job to be deleted")
		}
	})

	t.Run("event not found returns nil", func(t *testing.T) {
		server := &queryJobServer{t: t, polls: []string{
			`{"done":true,"events":[],"metaData":{"pollAfter":0}}`,
		}}
		cc, client := newSyntheticTestFixture(t, server)

		event, err := cc.SearchSyntheticEvent(context.Background(), client, "test-repo", "event-123")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if event != nil {
			t.Errorf("expected event not to be found, got %+v", event)
		}
		if !server.deleted {
			t.Error("expected the query job to be deleted")
		}
	})

	t.Run("event ingested twice returns the earliest ingest", func(t *testing.T) {
		server := &queryJobServer{t: t, polls: []string{
			`{"done":true,"events":[
				{"@rawstring":"event-123","@timestamp":1794400153005,"@ingesttimestamp":"1794400153090"},
				` + foundEvent + `
			],"metaData":{"pollAfter":0}}`,
		}}
		cc, client := newSyntheticTestFixture(t, server)

		event, err := cc.SearchSyntheticEvent(context.Background(), client, "test-repo", "event-123")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if event == nil {
			t.Fatal("expected event to be found")
		}
		if want := time.UnixMilli(1794400153025); !event.IngestTimestamp.Equal(want) {
			t.Errorf("expected the earliest IngestTimestamp %v, got %v", want, event.IngestTimestamp)
		}
	})

	t.Run("found event without valid timestamps returns error", func(t *testing.T) {
		for name, ev := range map[string]string{
			"missing @ingesttimestamp":     `{"@rawstring":"event-123","@timestamp":1794400153005}`,
			"missing @timestamp":           `{"@rawstring":"event-123","@ingesttimestamp":"1794400153025"}`,
			"non-numeric @ingesttimestamp": `{"@rawstring":"event-123","@timestamp":1794400153005,"@ingesttimestamp":"soon"}`,
		} {
			t.Run(name, func(t *testing.T) {
				server := &queryJobServer{t: t, polls: []string{
					`{"done":true,"events":[` + ev + `],"metaData":{"pollAfter":0}}`,
				}}
				cc, client := newSyntheticTestFixture(t, server)

				if _, err := cc.SearchSyntheticEvent(context.Background(), client, "test-repo", "event-123"); err == nil {
					t.Error("expected error for an event without valid timestamps")
				}
			})
		}
	})

	// A result is only final once the query job is done.
	t.Run("waits until the query job is done", func(t *testing.T) {
		server := &queryJobServer{t: t, polls: []string{
			`{"done":false,"events":[],"metaData":{"pollAfter":0}}`,
			`{"done":true,"events":[` + foundEvent + `],"metaData":{"pollAfter":0}}`,
		}}
		cc, client := newSyntheticTestFixture(t, server)

		event, err := cc.SearchSyntheticEvent(context.Background(), client, "test-repo", "event-123")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if event == nil {
			t.Error("expected the event in the final result to be found")
		}
		if server.pollCount != 2 {
			t.Errorf("expected 2 polls, got %d", server.pollCount)
		}
	})

	t.Run("query job not done before the context expires returns error and deletes the job", func(t *testing.T) {
		server := &queryJobServer{t: t, polls: []string{
			`{"done":false,"events":[` + foundEvent + `],"metaData":{"pollAfter":10}}`,
		}}
		cc, client := newSyntheticTestFixture(t, server)
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()

		event, err := cc.SearchSyntheticEvent(ctx, client, "test-repo", "event-123")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got: %v", err)
		}
		if event != nil {
			t.Error("events of an unfinished query job must not count as found")
		}
		if !server.deleted {
			t.Error("expected the query job to be deleted after the context expired")
		}
	})

	// A cancelled job's events are partial, so they can't show whether the event is there.
	t.Run("cancelled query job returns error and deletes the job", func(t *testing.T) {
		server := &queryJobServer{t: t, polls: []string{
			`{"cancelled":true,"done":true,"events":[` + foundEvent + `],"metaData":{"pollAfter":0}}`,
		}}
		cc, client := newSyntheticTestFixture(t, server)

		event, err := cc.SearchSyntheticEvent(context.Background(), client, "test-repo", "event-123")
		if err == nil || !strings.Contains(err.Error(), "query job job-1 was cancelled") {
			t.Fatalf("expected a cancelled error, got event=%v err=%v", event, err)
		}
		if event != nil {
			t.Error("events of a cancelled query job must not count as found")
		}
		if !server.deleted {
			t.Error("expected the query job to be deleted")
		}
	})

	t.Run("quotes and backslashes in the event ID are escaped", func(t *testing.T) {
		server := &queryJobServer{t: t, polls: []string{
			`{"done":true,"events":[],"metaData":{"pollAfter":0}}`,
		}}
		cc, client := newSyntheticTestFixture(t, server)

		if _, err := cc.SearchSyntheticEvent(context.Background(), client, "test-repo", `evt-"quoted"\path`); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := server.query["queryString"]; got != `@rawstring="evt-\"quoted\"\\path"` {
			t.Errorf(`expected queryString @rawstring="evt-\"quoted\"\\path", got %v`, got)
		}
	})

	t.Run("HTTP error returns error", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		})
		cc, client := newSyntheticTestFixture(t, handler)

		_, err := cc.SearchSyntheticEvent(context.Background(), client, "test-repo", "event-123")
		if err == nil {
			t.Fatal("expected error for HTTP 500")
		}
	})
}

// ---------------------------------------------------------------------------
// CreateSearchQueryJob
// ---------------------------------------------------------------------------

func TestSyntheticMonitor_CreateSearchQueryJob(t *testing.T) {
	t.Run("success returns job ID", func(t *testing.T) {
		var query map[string]any
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/api/v1/repositories/test-repo/queryjobs" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
				return
			}
			if err := json.NewDecoder(r.Body).Decode(&query); err != nil {
				t.Errorf("decoding query job request: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "job-42"})
		})
		cc, client := newSyntheticTestFixture(t, handler)

		jobID, err := cc.CreateSearchQueryJob(context.Background(), client, "test-repo", "count()", "1h")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if jobID != "job-42" {
			t.Errorf("expected job ID %q, got %q", "job-42", jobID)
		}
		// The window comes from the caller, so the search covers the configured searchWindow.
		wantQuery := map[string]any{"queryString": "count()", "isLive": false, "start": "1h", "end": "now"}
		if !maps.Equal(query, wantQuery) {
			t.Errorf("expected query %v, got %v", wantQuery, query)
		}
	})

	// A rejection is a configuration error and is not counted in the search SLI; any other
	// error is a failed search. Throttling and a cluster-wide query block clear by themselves.
	for _, tt := range []struct {
		name         string
		status       int
		blocked      string // X-LogScale-All-Queries-Blocked; "" sends no header
		wantRejected bool
	}{
		{name: "HTTP 400 is rejected", status: http.StatusBadRequest, wantRejected: true},
		{name: "HTTP 401 is rejected", status: http.StatusUnauthorized, wantRejected: true},
		{name: "HTTP 403 is rejected", status: http.StatusForbidden, wantRejected: true},
		{name: "HTTP 404 is rejected", status: http.StatusNotFound, wantRejected: true},
		{name: "HTTP 400 for a view-level query block is rejected", status: http.StatusBadRequest, blocked: "false", wantRejected: true},
		{name: "HTTP 400 while all queries are blocked is an outage", status: http.StatusBadRequest, blocked: "true"},
		{name: "HTTP 408 is an outage", status: http.StatusRequestTimeout},
		{name: "HTTP 429 is an outage", status: http.StatusTooManyRequests},
		{name: "HTTP 500 is an outage", status: http.StatusInternalServerError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tt.blocked != "" {
					w.Header().Set("X-LogScale-All-Queries-Blocked", tt.blocked)
				}
				w.WriteHeader(tt.status)
			})
			cc, client := newSyntheticTestFixture(t, handler)

			_, err := cc.CreateSearchQueryJob(context.Background(), client, "test-repo", "count()", "1h")
			if err == nil {
				t.Fatalf("expected error for HTTP %d", tt.status)
			}
			var rejected *humio.QueryJobRejectedError
			if got := errors.As(err, &rejected); got != tt.wantRejected {
				t.Fatalf("expected rejected=%v, got %T: %v", tt.wantRejected, err, err)
			}
			if tt.wantRejected && rejected.StatusCode != tt.status {
				t.Errorf("expected status %d, got %d", tt.status, rejected.StatusCode)
			}
			if want := fmt.Sprintf("query job creation returned HTTP %d", tt.status); !strings.Contains(err.Error(), want) {
				t.Errorf("error should contain %q, got: %v", want, err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// PollSearchQueryJob
// ---------------------------------------------------------------------------

func TestSyntheticMonitor_PollSearchQueryJob(t *testing.T) {
	t.Run("done returns the result with its scope", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/api/v1/repositories/test-repo/queryjobs/job-42" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			// Shape of a real LogScale 1.159 poll response, trimmed.
			_, _ = w.Write([]byte(`{"cancelled":false,"done":true,"events":[{"_count":"287"}],"warnings":[],` +
				`"metaData":{"processedEvents":344,"timeMillis":1087,"eventCount":1}}`))
		})
		cc, client := newSyntheticTestFixture(t, handler)

		result, err := cc.PollSearchQueryJob(context.Background(), client, "test-repo", "job-42")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !result.Done || result.Cancelled {
			t.Errorf("expected done and not cancelled, got done=%v cancelled=%v", result.Done, result.Cancelled)
		}
		if len(result.Events) != 1 {
			t.Errorf("expected 1 event, got %d", len(result.Events))
		}
		if result.Metadata.ProcessedEvents != 344 {
			t.Errorf("expected processedEvents 344, got %d", result.Metadata.ProcessedEvents)
		}
	})

	t.Run("warnings and cancellation are decoded", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"cancelled":true,"done":true,"events":[],` +
				`"warnings":[{"code":"SegmentsUnavailable","message":"some segments could not be searched","category":"CLUSTER"}],` +
				`"metaData":{}}`))
		})
		cc, client := newSyntheticTestFixture(t, handler)

		result, err := cc.PollSearchQueryJob(context.Background(), client, "test-repo", "job-42")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !result.Cancelled {
			t.Error("expected cancelled to be true")
		}
		if len(result.Warnings) != 1 || result.Warnings[0].Code != "SegmentsUnavailable" {
			t.Errorf("expected one SegmentsUnavailable warning, got %+v", result.Warnings)
		}
	})

	t.Run("not done returns partial state", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"done":false,"events":[],"metaData":{}}`))
		})
		cc, client := newSyntheticTestFixture(t, handler)

		result, err := cc.PollSearchQueryJob(context.Background(), client, "test-repo", "job-42")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result.Done {
			t.Error("expected done to be false")
		}
	})

	t.Run("HTTP 404 returns descriptive error", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		cc, client := newSyntheticTestFixture(t, handler)

		result, err := cc.PollSearchQueryJob(context.Background(), client, "test-repo", "nonexistent-job")
		if result != nil {
			t.Error("expected nil result on error")
		}
		if err == nil || !strings.Contains(err.Error(), "query job poll returned HTTP 404") {
			t.Errorf("error should contain 'query job poll returned HTTP 404', got: %v", err)
		}
	})

	t.Run("HTTP 500 returns descriptive error", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		})
		cc, client := newSyntheticTestFixture(t, handler)

		_, err := cc.PollSearchQueryJob(context.Background(), client, "test-repo", "job-42")
		if err == nil {
			t.Fatal("expected error for HTTP 500")
		}
		if !strings.Contains(err.Error(), "query job poll returned HTTP 500") {
			t.Errorf("error should contain 'query job poll returned HTTP 500', got: %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// DeleteSearchQueryJob
// ---------------------------------------------------------------------------

func TestSyntheticMonitor_DeleteSearchQueryJob(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		wantErr string
	}{
		{name: "HTTP 204 completes without error", status: http.StatusNoContent},
		{name: "HTTP 200 completes without error", status: http.StatusOK},
		{name: "HTTP 404 is treated as idempotent", status: http.StatusNotFound},
		{name: "HTTP 500 returns descriptive error", status: http.StatusInternalServerError, wantErr: "query job delete returned HTTP 500"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requestReceived bool
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requestReceived = true
				if r.Method != http.MethodDelete || r.URL.Path != "/api/v1/repositories/test-repo/queryjobs/job-42" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tt.status)
			})
			cc, client := newSyntheticTestFixture(t, handler)

			err := cc.DeleteSearchQueryJob(context.Background(), client, "test-repo", "job-42")
			if !requestReceived {
				t.Error("expected server to receive delete request")
			}
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error should contain %q, got: %v", tt.wantErr, err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// WaitForQueryJob
// ---------------------------------------------------------------------------

// pollerFunc is a humio.QueryJobPoller whose n-th poll, counting from 0, returns poll(n).
type pollerFunc struct {
	poll  func(n int) (*humio.QueryJobResult, error)
	calls int
}

func (p *pollerFunc) PollSearchQueryJob(_ context.Context, _ *api.Client, _ string, _ string) (*humio.QueryJobResult, error) {
	n := p.calls
	p.calls++
	return p.poll(n)
}

func TestWaitForQueryJob(t *testing.T) {
	done := &humio.QueryJobResult{Done: true}
	notDone := func(pollAfterMs int) *humio.QueryJobResult {
		return &humio.QueryJobResult{Metadata: humio.QueryJobMetadata{PollAfter: pollAfterMs}}
	}
	// sequence returns results in order, then repeats the last one.
	sequence := func(results ...*humio.QueryJobResult) *pollerFunc {
		return &pollerFunc{poll: func(n int) (*humio.QueryJobResult, error) {
			return results[min(n, len(results)-1)], nil
		}}
	}
	wait := func(ctx context.Context, p humio.QueryJobPoller, defaultDelay time.Duration) (*humio.QueryJobResult, error) {
		return humio.WaitForQueryJob(ctx, p, nil, "test-repo", "job-1", defaultDelay)
	}

	t.Run("a done job is returned after one poll", func(t *testing.T) {
		p := sequence(done)
		result, err := wait(context.Background(), p, time.Second)
		if err != nil || result != done || p.calls != 1 {
			t.Fatalf("got result=%v err=%v polls=%d, want the done result after 1 poll", result, err, p.calls)
		}
	})

	t.Run("a cancelled job is returned, not an error", func(t *testing.T) {
		cancelled := &humio.QueryJobResult{Cancelled: true}
		result, err := wait(context.Background(), sequence(cancelled), time.Second)
		if err != nil || result != cancelled {
			t.Fatalf("got result=%v err=%v, want the cancelled result", result, err)
		}
	})

	t.Run("without a pollAfter hint it waits defaultDelay", func(t *testing.T) {
		p := sequence(notDone(0), done)
		start := time.Now()
		if _, err := wait(context.Background(), p, 50*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed < 50*time.Millisecond || p.calls != 2 {
			t.Errorf("got %d polls in %v, want 2 polls at least 50ms apart", p.calls, elapsed)
		}
	})

	t.Run("pollAfter overrides defaultDelay", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		p := sequence(notDone(10), done)
		if _, err := wait(ctx, p, time.Minute); err != nil || p.calls != 2 {
			t.Fatalf("got err=%v polls=%d, want the 10ms pollAfter used instead of the 1m defaultDelay", err, p.calls)
		}
	})

	t.Run("a poll error is returned", func(t *testing.T) {
		pollErr := errors.New("poll failed")
		p := &pollerFunc{poll: func(int) (*humio.QueryJobResult, error) { return nil, pollErr }}
		if _, err := wait(context.Background(), p, time.Second); !errors.Is(err, pollErr) {
			t.Fatalf("got %v, want %v", err, pollErr)
		}
	})

	t.Run("an empty poll result is an error", func(t *testing.T) {
		p := &pollerFunc{poll: func(int) (*humio.QueryJobResult, error) { return nil, nil }}
		if _, err := wait(context.Background(), p, time.Second); err == nil {
			t.Fatal("expected an error for a nil poll result")
		}
	})

	t.Run("it stops when ctx is done", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		if _, err := wait(ctx, sequence(notDone(0)), 10*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v, want context.DeadlineExceeded", err)
		}
	})
}
