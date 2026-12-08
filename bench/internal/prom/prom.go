// Package prom is a minimal Prometheus HTTP API client: enough for health
// checks and for re-running the PromQL that contestants cite as evidence.
package prom

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

type Client struct {
	base string
	http *http.Client
}

func New(base string) *Client {
	return &Client{base: base, http: &http.Client{Timeout: 20 * time.Second}}
}

type apiResponse struct {
	Status    string `json:"status"`
	Error     string `json:"error"`
	ErrorType string `json:"errorType"`
	Data      struct {
		ResultType string            `json:"resultType"`
		Result     []json.RawMessage `json:"result"`
	} `json:"data"`
}

type sample struct {
	Metric map[string]string `json:"metric"`
	Value  [2]any            `json:"value"`
	Values [][2]any          `json:"values"`
}

func (c *Client) get(ctx context.Context, path string, q url.Values) (*apiResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var r apiResponse
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, fmt.Errorf("prometheus %s: HTTP %d, undecodable body: %w", path, resp.StatusCode, err)
	}
	if r.Status != "success" {
		return nil, fmt.Errorf("prometheus: %s: %s", r.ErrorType, r.Error)
	}
	return &r, nil
}

// Scalar runs an instant query that should return one value. ok is false when
// the result is empty or NaN.
func (c *Client) Scalar(ctx context.Context, query string, at time.Time) (v float64, ok bool, err error) {
	q := url.Values{"query": {query}, "time": {strconv.FormatInt(at.Unix(), 10)}}
	r, err := c.get(ctx, "/api/v1/query", q)
	if err != nil {
		return 0, false, err
	}
	switch r.Data.ResultType {
	case "scalar":
		return 0, false, fmt.Errorf("scalar results are not supported; wrap the query in vector()")
	case "vector":
		if len(r.Data.Result) == 0 {
			return 0, false, nil
		}
		var s sample
		if err := json.Unmarshal(r.Data.Result[0], &s); err != nil {
			return 0, false, err
		}
		f, err := parseValue(s.Value[1])
		if err != nil || math.IsNaN(f) {
			return 0, false, err
		}
		return f, true, nil
	}
	return 0, false, fmt.Errorf("unexpected result type %q", r.Data.ResultType)
}

// RangeSamples runs a range query and returns the number of series and samples.
// Used to check that a contestant's cited query actually returns data.
func (c *Client) RangeSamples(ctx context.Context, query string, start, end time.Time, step time.Duration) (series, samples int, err error) {
	q := url.Values{
		"query": {query},
		"start": {strconv.FormatInt(start.Unix(), 10)},
		"end":   {strconv.FormatInt(end.Unix(), 10)},
		"step":  {strconv.Itoa(int(step.Seconds()))},
	}
	r, err := c.get(ctx, "/api/v1/query_range", q)
	if err != nil {
		return 0, 0, err
	}
	for _, raw := range r.Data.Result {
		var s sample
		if err := json.Unmarshal(raw, &s); err != nil {
			return 0, 0, err
		}
		series++
		samples += len(s.Values)
	}
	return series, samples, nil
}

func parseValue(v any) (float64, error) {
	s, ok := v.(string)
	if !ok {
		return 0, fmt.Errorf("unexpected sample value %v", v)
	}
	return strconv.ParseFloat(s, 64)
}
