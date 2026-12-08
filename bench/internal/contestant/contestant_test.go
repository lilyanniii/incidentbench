package contestant

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"incidentbench/internal/config"
	"incidentbench/internal/protocol"
	"incidentbench/internal/record"
)

var req = protocol.Request{Categories: []protocol.Category{{ID: "dns_failure"}, {ID: "no_fault"}}}

const good = `{"root_cause":{"category":"dns_failure","component":"db","description":"x"},"summary":"s","evidence":[]}`

func TestCommandContestant(t *testing.T) {
	cases := []struct {
		name, script string
		status       record.Status
		timeout      time.Duration
	}{
		{"whole stdout", "cat >/dev/null; echo '" + good + "'", record.StatusOK, 5 * time.Second},
		{"progress then json", "cat >/dev/null; echo working; echo '" + good + "'", record.StatusOK, 5 * time.Second},
		{"bad category", `cat >/dev/null; echo '{"root_cause":{"category":"nope","component":"x"}}'`, record.StatusInvalid, 5 * time.Second},
		{"missing component", `cat >/dev/null; echo '{"root_cause":{"category":"dns_failure"}}'`, record.StatusInvalid, 5 * time.Second},
		{"crash", "exit 3", record.StatusError, 5 * time.Second},
		{"timeout", "sleep 30", record.StatusTimeout, 300 * time.Millisecond},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ct := New(config.Contestant{Name: "t", Command: []string{"sh", "-c", c.script}}, ".")
			ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
			defer cancel()
			res := ct.Investigate(ctx, req, io.Discard)
			if res.Status != c.status {
				t.Fatalf("status %s (%s), want %s", res.Status, res.Error, c.status)
			}
		})
	}
}

func TestHTTPContestant(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, good)
	}))
	defer srv.Close()
	t.Setenv("TOKEN", "secret")
	ct := New(config.Contestant{Name: "h", URL: srv.URL, Headers: map[string]string{"Authorization": "Bearer ${TOKEN}"}}, ".")
	res := ct.Investigate(context.Background(), req, io.Discard)
	if res.Status != record.StatusOK || res.Diagnosis.RootCause.Component != "db" {
		t.Fatalf("got %s %s", res.Status, res.Error)
	}
}
