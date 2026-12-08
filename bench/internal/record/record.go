// Package record defines the on-disk results format: one JSON line per
// (scenario, run, contestant) in results.jsonl, plus meta.json for the run.
package record

import (
	"bufio"
	"encoding/json"
	"os"
	"sync"
	"time"

	"incidentbench/internal/protocol"
	"incidentbench/internal/score"
)

// Status is the outcome of one contestant's attempt at one incident.
type Status string

const (
	StatusOK           Status = "ok"
	StatusTimeout      Status = "timeout"
	StatusError        Status = "error"         // crashed, non-zero exit, HTTP error
	StatusInvalid      Status = "invalid"       // answered, but the answer breaks the protocol
	StatusHarnessError Status = "harness_error" // the bench, not the contestant, failed
)

type Record struct {
	Scenario   string `json:"scenario"`
	Run        int    `json:"run"`
	Contestant string `json:"contestant"`
	IncidentID string `json:"incident_id"`

	ExpectedCategory   string   `json:"expected_category"`
	ExpectedComponents []string `json:"expected_components,omitempty"`

	Status      Status  `json:"status"`
	Error       string  `json:"error,omitempty"`
	DurationSec float64 `json:"duration_sec"`

	GotCategory  string   `json:"got_category,omitempty"`
	GotComponent string   `json:"got_component,omitempty"`
	Confidence   *float64 `json:"confidence,omitempty"`
	Summary      string   `json:"summary,omitempty"`

	Score score.Score     `json:"score"`
	Usage *protocol.Usage `json:"usage,omitempty"`

	InjectedAt  time.Time `json:"injected_at"`
	WindowStart time.Time `json:"window_start"`
	WindowEnd   time.Time `json:"window_end"`
}

type Meta struct {
	StartedAt   time.Time `json:"started_at"`
	FinishedAt  time.Time `json:"finished_at,omitempty"`
	Target      string    `json:"target"`
	Contestants []string  `json:"contestants"`
	Scenarios   []string  `json:"scenarios"`
	Runs        int       `json:"runs"`
	PreWindow   string    `json:"pre_window"`
	Protocol    string    `json:"protocol_version"`
	Aborted     string    `json:"aborted,omitempty"`
}

// Writer appends records to results.jsonl, safe for concurrent use.
type Writer struct {
	mu sync.Mutex
	f  *os.File
}

func NewWriter(path string) (*Writer, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	return &Writer{f: f}, nil
}

func (w *Writer) Write(r Record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := w.f.Write(append(b, '\n')); err != nil {
		return err
	}
	return w.f.Sync()
}

func (w *Writer) Close() error { return w.f.Close() }

func Read(path string) ([]Record, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Record
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var r Record
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, sc.Err()
}

func WriteJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}
