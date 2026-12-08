// Package contestant calls the agents under test. Two adapters cover any
// language: a command (request JSON on stdin, diagnosis JSON on stdout) and an
// HTTP endpoint (request JSON POSTed, diagnosis JSON returned).
package contestant

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"incidentbench/internal/config"
	"incidentbench/internal/protocol"
	"incidentbench/internal/record"
)

const maxOutput = 8 << 20 // 8 MiB is far more than any diagnosis needs

type Result struct {
	Status    record.Status       `json:"status"`
	Error     string              `json:"error,omitempty"`
	Duration  time.Duration       `json:"duration"`
	Raw       json.RawMessage     `json:"-"`
	Diagnosis *protocol.Diagnosis `json:"-"`
}

type Contestant interface {
	Name() string
	Investigate(ctx context.Context, req protocol.Request, log io.Writer) Result
}

func New(c config.Contestant, baseDir string) Contestant {
	if c.URL != "" {
		return &httpContestant{cfg: c, client: &http.Client{}}
	}
	return &commandContestant{cfg: c, baseDir: baseDir}
}

// ---------- command ----------

type commandContestant struct {
	cfg     config.Contestant
	baseDir string
}

func (c *commandContestant) Name() string { return c.cfg.Name }

func (c *commandContestant) Investigate(ctx context.Context, req protocol.Request, log io.Writer) Result {
	start := time.Now()
	body, _ := json.Marshal(req) // Request holds only strings, times and string maps: Marshal cannot fail
	cmd := exec.Command(c.cfg.Command[0], c.cfg.Command[1:]...)
	cmd.Dir = c.baseDir
	if c.cfg.Dir != "" {
		cmd.Dir = c.cfg.Dir
	}
	cmd.Env = os.Environ()
	for k, v := range c.cfg.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Stdin = bytes.NewReader(body)
	var stdout limitedBuffer
	stdout.limit = maxOutput
	cmd.Stdout = &stdout
	cmd.Stderr = log
	// Own process group, so a timeout kills the agent and anything it spawned.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return Result{Status: record.StatusError, Error: "start: " + err.Error(), Duration: time.Since(start)}
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) // ESRCH just means the group already exited; Wait reports the outcome
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // ESRCH just means the group already exited; Wait reports the outcome
			<-done
		}
		return Result{Status: record.StatusTimeout, Error: "no answer before the deadline", Duration: time.Since(start)}
	}
	dur := time.Since(start)
	if err != nil {
		return Result{Status: record.StatusError, Error: "exited: " + err.Error(), Duration: dur}
	}
	if stdout.overflow {
		return Result{Status: record.StatusInvalid, Error: "stdout exceeded 8 MiB", Duration: dur}
	}
	return decode(extractJSON(stdout.Bytes()), req, dur)
}

// extractJSON accepts either a whole-stdout JSON document or, for agents that
// print progress, a JSON object on the last non-empty line.
func extractJSON(b []byte) []byte {
	t := bytes.TrimSpace(b)
	if json.Valid(t) {
		return t
	}
	lines := bytes.Split(t, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		if l := bytes.TrimSpace(lines[i]); len(l) > 0 {
			return l
		}
	}
	return t
}

type limitedBuffer struct {
	bytes.Buffer
	limit    int
	overflow bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.limit {
		b.overflow = true
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

// ---------- http ----------

type httpContestant struct {
	cfg    config.Contestant
	client *http.Client
}

func (c *httpContestant) Name() string { return c.cfg.Name }

func (c *httpContestant) Investigate(ctx context.Context, req protocol.Request, log io.Writer) Result {
	start := time.Now()
	body, _ := json.Marshal(req) // Request holds only strings, times and string maps: Marshal cannot fail
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.URL, bytes.NewReader(body))
	if err != nil {
		return Result{Status: record.StatusError, Error: err.Error()}
	}
	hr.Header.Set("Content-Type", "application/json")
	for k, v := range c.cfg.Headers {
		hr.Header.Set(k, os.ExpandEnv(v)) // lets bench.yaml say "Bearer ${MY_TOKEN}"
	}
	resp, err := c.client.Do(hr)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return Result{Status: record.StatusTimeout, Error: "no answer before the deadline", Duration: time.Since(start)}
		}
		return Result{Status: record.StatusError, Error: err.Error(), Duration: time.Since(start)}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxOutput+1))
	dur := time.Since(start)
	if err != nil {
		return Result{Status: record.StatusError, Error: err.Error(), Duration: dur}
	}
	fmt.Fprintf(log, "HTTP %d, %d bytes\n", resp.StatusCode, len(b))
	if resp.StatusCode != http.StatusOK {
		return Result{Status: record.StatusError, Error: fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncate(string(b), 300)), Duration: dur}
	}
	return decode(b, req, dur)
}

// ---------- shared ----------

func decode(b []byte, req protocol.Request, dur time.Duration) Result {
	r := Result{Duration: dur, Raw: append(json.RawMessage(nil), b...)}
	var d protocol.Diagnosis
	if err := json.Unmarshal(b, &d); err != nil {
		r.Status, r.Error = record.StatusInvalid, "output is not a diagnosis JSON object: "+truncate(err.Error(), 200)
		return r
	}
	if err := d.Validate(req.Categories); err != nil {
		r.Status, r.Error = record.StatusInvalid, err.Error()
		r.Diagnosis = &d
		return r
	}
	r.Status, r.Diagnosis = record.StatusOK, &d
	return r
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}
