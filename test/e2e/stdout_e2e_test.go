package e2e

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// The stdout sink is the only one whose destination is the collector's own
// stdout, which is why `forward` puts every log line on stderr: a pipe into
// telegraf or jq must carry data and nothing else.

func TestStdoutSinkPrintsLineProtocol(t *testing.T) {
	t.Parallel()
	a := newFakeAgent(t, "")

	p := forwardFor(t, a, 5*time.Second, "--stdout", "lp")

	data := p.Stdout()
	lines := nonEmptyLines(data)
	if len(lines) < 100 {
		t.Fatalf("the stdout sink printed %d lines:\n%s", len(lines), p.Stderr())
	}
	if !strings.Contains(p.Stderr(), "kernel samples,") {
		t.Errorf("the end-of-run summary is not on stderr:\n%s", p.Stderr())
	}
	points := parseLineProtocol(t, data)
	if measurementsOf(points)["mikroscope_cpu"] == 0 {
		t.Errorf("no mikroscope_cpu point was printed")
	}
	// Nothing but data: a log line in the pipe is a parse error downstream.
	for _, line := range lines {
		if strings.HasPrefix(line, "sink:") || strings.HasPrefix(line, "agent ") || strings.HasPrefix(line, "forwarded ") {
			t.Fatalf("a log line reached stdout: %q", line)
		}
	}
	// The log stream carries the startup lines too.
	if !strings.Contains(p.Stderr(), "sink: stdout lp") {
		t.Errorf("the startup line did not go to stderr:\n%s", p.Stderr())
	}
}

func TestStdoutSinkPrintsNDJSON(t *testing.T) {
	t.Parallel()
	a := newFakeAgent(t, "")

	p := forwardFor(t, a, 5*time.Second, "--stdout", "json")

	data := p.Stdout()
	var records, gaps int
	for _, line := range nonEmptyLines(data) {
		var m map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("a printed line is not JSON: %v\n%s", err, line)
		}
		records++
		if _, ok := m["gap"]; ok {
			gaps++
			continue
		}
		// The collector's own line kinds ride beside the samples: derived
		// values after each sample, detections and trigger markers as they
		// happen. A consumer that wants raw samples skips them by key.
		if m["derived"] != nil || m["detection"] != nil || m["trigger"] != nil || m["device"] != nil || m["sampler"] != nil {
			continue
		}
		if _, ok := m["seq"]; !ok {
			t.Fatalf("a printed record is neither a sample, a gap nor a collector line:\n%s", line)
		}
	}
	if records < 30 {
		t.Fatalf("only %d records were printed:\n%s", records, p.Stderr())
	}
	if gaps == 0 {
		t.Errorf("the sequence gap was not printed")
	}
}

func TestStdoutSinkRefusesAnUnknownFormat(t *testing.T) {
	t.Parallel()
	a := newFakeAgent(t, "")

	args := append([]string{"forward"}, a.Flags()...)
	args = append(args, "--api-mode", "off", "--for", "1s", "--stdout", "csv")
	p := startCollector(t, childEnv(), args...)
	p.WaitForExit(2 * time.Minute)
	if p.err == nil {
		t.Fatalf("--stdout csv was accepted:\n%s", p.Output())
	}
	if !strings.Contains(p.Stderr(), "lp or json") {
		t.Errorf("the failure does not name the two formats:\n%s", p.Stderr())
	}
}

// TestSQLToStdoutCarriesNoRunSummary: --sql - has the same stdout the summary
// used to end, and psql reads whatever is there as a statement.
func TestSQLToStdoutCarriesNoRunSummary(t *testing.T) {
	t.Parallel()
	a := newFakeAgent(t, "")

	p := forwardFor(t, a, 3*time.Second, "--sql", "-")
	if !strings.Contains(p.Stdout(), "INSERT INTO ") {
		t.Fatalf("no statement reached stdout:\n%s", p.Stderr())
	}
	if strings.Contains(p.Stdout(), "kernel samples,") || !strings.Contains(p.Stderr(), "kernel samples,") {
		t.Errorf("the end-of-run summary is not on stderr alone")
	}
}
