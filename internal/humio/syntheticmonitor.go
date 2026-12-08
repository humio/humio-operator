/*
Copyright 2020 Humio https://humio.com

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package humio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	humioapi "github.com/humio/humio-operator/internal/api"
)

// SyntheticMonitorClient defines the REST API methods for synthetic monitoring probes.
type SyntheticMonitorClient interface {
	// HealthJSON fetches the LogScale health check JSON.
	// Endpoint: GET /api/v1/health-json
	HealthJSON(ctx context.Context, client *humioapi.Client) (*HealthResponse, error)

	// IngestSyntheticEvent posts a synthetic event whose raw string is eventID, tagged
	// source=synthetic-monitor, with traceID in its trace_id field.
	// Endpoint: POST /api/v1/repositories/{repo}/ingest
	IngestSyntheticEvent(ctx context.Context, client *humioapi.Client, repository string, eventID string, traceID string) error

	// SearchSyntheticEvent searches the last 5 minutes of the repository for the
	// synthetic event, waiting for the QueryJob to finish (bounded by ctx).
	// Returns nil when the event isn't found.
	SearchSyntheticEvent(ctx context.Context, client *humioapi.Client, repository string, eventID string) (*SyntheticEvent, error)

	// CreateSearchQueryJob creates an async search QueryJob over the last window, a LogScale
	// relative time such as "1h". A 4xx response that rejects the request itself is returned as
	// *QueryJobRejectedError; see isQueryJobRejection.
	// Endpoint: POST /api/v1/repositories/{repo}/queryjobs
	CreateSearchQueryJob(ctx context.Context, client *humioapi.Client, repository string, queryString string, window string) (string, error)

	// PollSearchQueryJob performs a single non-blocking poll of a QueryJob.
	// Endpoint: GET /api/v1/repositories/{repo}/queryjobs/{id}
	PollSearchQueryJob(ctx context.Context, client *humioapi.Client, repository string, jobID string) (*QueryJobResult, error)

	// DeleteSearchQueryJob deletes a QueryJob. Best-effort; 404 is not an error.
	// Endpoint: DELETE /api/v1/repositories/{repo}/queryjobs/{id}
	DeleteSearchQueryJob(ctx context.Context, client *humioapi.Client, repository string, jobID string) error
}

// The statuses LogScale's health-json endpoint reports, for the whole cluster and for each check.
const (
	HealthStatusOK   = "OK"
	HealthStatusWarn = "WARN"
	HealthStatusDown = "DOWN"
)

// HealthResponse represents the LogScale health-json endpoint response.
type HealthResponse struct {
	Status        string        `json:"status"` // HealthStatusOK, HealthStatusWarn or HealthStatusDown
	StatusMessage string        `json:"statusMessage,omitempty"`
	Oks           []HealthCheck `json:"oks"`
	Warnings      []HealthCheck `json:"warnings"`
	Downs         []HealthCheck `json:"downs"`
}

// AllChecks returns every individual check result, regardless of its status.
func (h *HealthResponse) AllChecks() []HealthCheck {
	return slices.Concat(h.Oks, h.Warnings, h.Downs)
}

// HealthCheck represents a single health check result.
type HealthCheck struct {
	Name          string `json:"name"`
	Status        string `json:"status"` // HealthStatusOK, HealthStatusWarn or HealthStatusDown
	StatusMessage string `json:"statusMessage,omitempty"`
}

// SyntheticEvent holds the timestamps LogScale stored for a synthetic event.
type SyntheticEvent struct {
	// Timestamp is @timestamp: the event time the operator put in the ingest payload.
	Timestamp time.Time
	// IngestTimestamp is @ingesttimestamp: the time LogScale received the ingest request.
	IngestTimestamp time.Time
}

// QueryJobResult is the result of one poll of a QueryJob: the fields of the LogScale poll
// response the synthetic probes read.
type QueryJobResult struct {
	Done      bool                  `json:"done"`
	Cancelled bool                  `json:"cancelled"`
	Events    []humioapi.QueryEvent `json:"events"`
	Metadata  QueryJobMetadata      `json:"metaData"`
	// Warnings are the warnings LogScale attached to the result, e.g. that results are
	// incomplete because the cluster is slow or a segment could not be searched.
	Warnings []QueryWarning `json:"warnings,omitempty"`
}

// QueryJobMetadata is the part of a QueryJob poll's metaData the synthetic probes read.
type QueryJobMetadata struct {
	// PollAfter is how many milliseconds LogScale asks the client to wait before polling again.
	PollAfter int `json:"pollAfter"`
	// ProcessedEvents is the number of events the query scanned.
	ProcessedEvents uint64 `json:"processedEvents"`
}

// QueryWarning is a warning LogScale attached to a query result.
type QueryWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// IngestRejectedError is returned when LogScale rejects an ingest POST with a 4xx response,
// e.g. a repository that does not exist, or a token that may not ingest to it.
// Retrying the same request fails the same way, so it is a configuration error
// rather than an outage.
type IngestRejectedError struct {
	StatusCode int
}

// Error returns the error string for IngestRejectedError.
func (e *IngestRejectedError) Error() string {
	return fmt.Sprintf("ingest returned HTTP %d", e.StatusCode)
}

// QueryJobRejectedError is returned when LogScale rejects a QueryJob with a 4xx response,
// e.g. a query that does not parse, a repository that does not exist, or a token that may not
// search it. Retrying the same request fails the same way, so it is a configuration error
// rather than an outage.
type QueryJobRejectedError struct {
	StatusCode int
}

// Error returns the error string for QueryJobRejectedError.
func (e *QueryJobRejectedError) Error() string {
	return fmt.Sprintf("query job creation returned HTTP %d", e.StatusCode)
}

// queryJobCreateResponse holds the response from QueryJob creation.
type queryJobCreateResponse struct {
	ID string `json:"id"`
}

// HealthJSON fetches the LogScale health check JSON.
func (h *ClientConfig) HealthJSON(ctx context.Context, client *humioapi.Client) (*HealthResponse, error) {
	resp, err := client.HTTPRequestContext(ctx, http.MethodGet, "api/v1/health-json", nil, humioapi.JSONContentType)
	if err != nil {
		return nil, fmt.Errorf("health check request failed: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	// LogScale answers 503 when the overall status is DOWN, but still returns the per-check results.
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusServiceUnavailable {
		return nil, fmt.Errorf("health endpoint returned HTTP %d", resp.StatusCode)
	}

	var health HealthResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&health); err != nil {
		if resp.StatusCode != http.StatusOK {
			// A 503 without a health body comes from something in front of LogScale, e.g. a proxy.
			return nil, fmt.Errorf("health endpoint returned HTTP %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("decoding health response: %w", err)
	}
	return &health, nil
}

// IngestSyntheticEvent posts a synthetic event to the structured ingest endpoint of the
// repository: its raw string is eventID, it is tagged source=synthetic-monitor, and traceID is
// its trace_id field.
func (h *ClientConfig) IngestSyntheticEvent(ctx context.Context, client *humioapi.Client, repository string, eventID string, traceID string) error {
	payload := []map[string]any{
		{
			// LogScale makes a datasource for each distinct tag set and keeps it until its data
			// ages out, so a value that changes per event must be a field, not a tag.
			"tags": map[string]string{"source": "synthetic-monitor"},
			"events": []map[string]any{{
				"timestamp":  time.Now().UTC().Format(time.RFC3339Nano),
				"rawstring":  eventID,
				"attributes": map[string]string{"trace_id": traceID},
			}},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshaling ingest event: %w", err)
	}

	path := fmt.Sprintf("api/v1/repositories/%s/ingest", url.PathEscape(repository))
	resp, err := client.HTTPRequestContext(ctx, http.MethodPost, path, bytes.NewReader(body), humioapi.JSONContentType)
	if err != nil {
		return fmt.Errorf("ingest request failed: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		// 401/403/404 are configuration errors (bad credentials or repository).
		// These should not count against availability SLI.
		if resp.StatusCode == http.StatusUnauthorized ||
			resp.StatusCode == http.StatusForbidden ||
			resp.StatusCode == http.StatusNotFound {
			return &IngestRejectedError{StatusCode: resp.StatusCode}
		}
		return fmt.Errorf("ingest returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// SearchSyntheticEvent runs an exact @rawstring match for the synthetic event and waits for the
// result, bounded by ctx. If the event was ingested more than once, the earliest ingest is returned.
func (h *ClientConfig) SearchSyntheticEvent(ctx context.Context, client *humioapi.Client, repository string, eventID string) (*SyntheticEvent, error) {
	escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(eventID)
	jobID, err := h.CreateSearchQueryJob(ctx, client, repository, fmt.Sprintf(`@rawstring="%s"`, escaped), "5m")
	if err != nil {
		return nil, fmt.Errorf("searching for synthetic event: %w", err)
	}
	defer func() {
		// Detach from ctx so the job is still deleted when waiting ended because ctx expired.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = h.DeleteSearchQueryJob(cleanupCtx, client, repository, jobID)
	}()

	result, err := WaitForQueryJob(ctx, h, client, repository, jobID, verifyPollDelay)
	if err != nil {
		return nil, fmt.Errorf("searching for synthetic event: %w", err)
	}
	// A cancelled job's events are partial, so they can't show whether the event is there.
	if result.Cancelled {
		return nil, fmt.Errorf("searching for synthetic event: query job %s was cancelled", jobID)
	}

	var earliest *SyntheticEvent
	for _, ev := range result.Events {
		timestamp, err := eventMillis(ev, "@timestamp")
		if err != nil {
			return nil, err
		}
		ingestTimestamp, err := eventMillis(ev, "@ingesttimestamp")
		if err != nil {
			return nil, err
		}
		if earliest == nil || ingestTimestamp.Before(earliest.IngestTimestamp) {
			earliest = &SyntheticEvent{Timestamp: timestamp, IngestTimestamp: ingestTimestamp}
		}
	}
	return earliest, nil
}

// QueryJobPoller polls a QueryJob once. Client and *ClientConfig implement it.
type QueryJobPoller interface {
	// PollSearchQueryJob performs a single non-blocking poll of a QueryJob.
	PollSearchQueryJob(ctx context.Context, client *humioapi.Client, repository string, jobID string) (*QueryJobResult, error)
}

// verifyPollDelay is how long SearchSyntheticEvent waits between polls when LogScale gives no
// pollAfter hint. It is LogScale's own floor for pollAfter, so the loop can't spin on a 0.
const verifyPollDelay = 300 * time.Millisecond

// WaitForQueryJob polls the QueryJob jobID with p until LogScale reports it done or cancelled,
// and returns that poll's result: a cancelled job is a result, not an error. Between polls it
// waits as long as LogScale's pollAfter asks, or defaultDelay when LogScale gives none. It is
// bounded by ctx.
func WaitForQueryJob(ctx context.Context, p QueryJobPoller, client *humioapi.Client, repository, jobID string, defaultDelay time.Duration) (*QueryJobResult, error) {
	for {
		result, err := p.PollSearchQueryJob(ctx, client, repository, jobID)
		if err != nil {
			return nil, err
		}
		if result == nil {
			// p is an interface, so a mock or another implementation can return nil, nil.
			return nil, errors.New("empty poll result")
		}
		if result.Done || result.Cancelled {
			return result, nil
		}
		delay := defaultDelay
		if result.Metadata.PollAfter > 0 {
			delay = time.Duration(result.Metadata.PollAfter) * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
}

// eventMillis reads an epoch-milliseconds field of a search result event. LogScale returns
// @timestamp as a JSON number and other fields, such as @ingesttimestamp, as strings.
func eventMillis(ev humioapi.QueryEvent, field string) (time.Time, error) {
	switch v := ev[field].(type) {
	case float64:
		return time.UnixMilli(int64(v)), nil
	case string:
		ms, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return time.Time{}, fmt.Errorf("parsing synthetic event field %s: %w", field, err)
		}
		return time.UnixMilli(ms), nil
	default:
		return time.Time{}, fmt.Errorf("synthetic event field %s is missing or has type %T", field, v)
	}
}

// CreateSearchQueryJob creates an async QueryJob over the last window.
func (h *ClientConfig) CreateSearchQueryJob(ctx context.Context, client *humioapi.Client, repository string, queryString string, window string) (string, error) {
	reqBody := map[string]any{
		"queryString": queryString,
		"isLive":      false,
		"start":       window,
		"end":         "now",
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("marshaling query job request: %w", err)
	}

	path := fmt.Sprintf("api/v1/repositories/%s/queryjobs", url.PathEscape(repository))
	resp, err := client.HTTPRequestContext(ctx, http.MethodPost, path, bytes.NewReader(body), humioapi.JSONContentType)
	if err != nil {
		return "", fmt.Errorf("query job creation request failed: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if isQueryJobRejection(resp) {
		return "", &QueryJobRejectedError{StatusCode: resp.StatusCode}
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("query job creation returned HTTP %d", resp.StatusCode)
	}

	var result queryJobCreateResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		return "", fmt.Errorf("decoding query job response: %w", err)
	}
	return result.ID, nil
}

// isQueryJobRejection reports whether a QueryJob creation response is a rejection of the
// request itself. Throttling (429), a proxy timeout (408) and the 400 LogScale returns while it
// blocks all queries cluster-wide, e.g. during an upgrade, clear without a change to the request,
// so they are not.
func isQueryJobRejection(resp *http.Response) bool {
	switch {
	case resp.StatusCode < 400 || resp.StatusCode >= 500:
		return false
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode == http.StatusRequestTimeout:
		return false
	case resp.StatusCode == http.StatusBadRequest && resp.Header.Get("X-LogScale-All-Queries-Blocked") == "true":
		return false
	}
	return true
}

// PollSearchQueryJob performs a single non-blocking poll of a QueryJob.
func (h *ClientConfig) PollSearchQueryJob(ctx context.Context, client *humioapi.Client, repository string, jobID string) (*QueryJobResult, error) {
	path := fmt.Sprintf("api/v1/repositories/%s/queryjobs/%s", url.PathEscape(repository), url.PathEscape(jobID))
	resp, err := client.HTTPRequestContext(ctx, http.MethodGet, path, nil, humioapi.JSONContentType)
	if err != nil {
		return nil, fmt.Errorf("query job poll request failed: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("query job poll returned HTTP %d", resp.StatusCode)
	}

	var result QueryJobResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		return nil, fmt.Errorf("decoding query job result: %w", err)
	}
	return &result, nil
}

// DeleteSearchQueryJob deletes a QueryJob. Returns nil on 404 (idempotent).
func (h *ClientConfig) DeleteSearchQueryJob(ctx context.Context, client *humioapi.Client, repository string, jobID string) error {
	path := fmt.Sprintf("api/v1/repositories/%s/queryjobs/%s", url.PathEscape(repository), url.PathEscape(jobID))
	resp, err := client.HTTPRequestContext(ctx, http.MethodDelete, path, nil, humioapi.JSONContentType)
	if err != nil {
		return fmt.Errorf("query job delete request failed: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent, http.StatusNotFound:
		return nil
	default:
		return fmt.Errorf("query job delete returned HTTP %d", resp.StatusCode)
	}
}
