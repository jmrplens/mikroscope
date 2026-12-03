//go:build !windows

package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/jmrplens/mikroscope/internal/router"
	"github.com/jmrplens/mikroscope/internal/transport"
	"github.com/jmrplens/mikroscope/internal/version"
)

// ringAgent is a fake agent whose ring holds 60 one-second samples; events
// decides the kernel-log records of each, as JSON. The snapshot also carries a
// gap line and a capture marker, the two non-sample lines a real one can.
func ringAgent(t *testing.T, events func(i int) string) (host string, port int) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"ok":true,"seq":160,"oldest_seq":101,"rate_hz":1,"version":"1.1.0","board":"RB5009"}`)
	})
	mux.HandleFunc("/snapshot", func(w http.ResponseWriter, r *http.Request) {
		since, _ := strconv.Atoi(r.URL.Query().Get("since"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("max"))
		if since < 100 {
			http.Error(w, "doctor must not ask for samples older than the ring", http.StatusBadRequest)
			return
		}
		fmt.Fprintln(w, `{"gap":{"from":1,"to":100}}`)
		fmt.Fprintln(w, `{"trigger":{"seq":130,"reason":"test"}}`)
		for i := since - 100; i < min(60, since-100+limit); i++ {
			fmt.Fprintf(w, `{"seq":%d,"wall_ns":%d,"events":[%s]}`+"\n", 101+i, int64(1788000000000000000)+int64(i)*1e9, events(i))
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	h, p, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.Atoi(p)
	return h, n
}

// The reference RB5009's loop, as its agent recorded it: the three-record
// group every 2.0 s. The records carry only text, the way an agent older than
// the Kind annotation ships them.
func loopEvents(i int) string {
	if i%2 != 0 {
		return ""
	}
	return `{"msg":"br0: received packet on eth1 with own address as source address (addr:78:9a:18:b7:06:5d, vlan:0)"},` +
		`{"msg":"br0: port 2(eth1) entered blocking state"},{"msg":"br0: port 2(eth1) entered learning state"}`
}

func TestDoctorHealthNamesTheLoopFromTheRing(t *testing.T) {
	host, port := ringAgent(t, loopEvents)
	var buf bytes.Buffer
	doctorHealth(context.Background(), &buf, host, port, "")
	out := buf.String()
	for _, want := range []string{"read 60 samples covering 59 s", "WARN  layer2-loop: 30 frames", "on ether2", "fix: something downstream of ether2"} {
		if !strings.Contains(out, want) {
			t.Errorf("health printed:\n%s\nmissing %q", out, want)
		}
	}
}

func TestDoctorHealthQuietOnAHealthyRing(t *testing.T) {
	host, port := ringAgent(t, func(int) string { return "" })
	var buf bytes.Buffer
	doctorHealth(context.Background(), &buf, host, port, "")
	if !strings.Contains(buf.String(), "ok    no loop signature") || strings.Contains(buf.String(), "WARN") {
		t.Fatalf("healthy ring printed:\n%s", buf.String())
	}
}

func TestDoctorHealthSaysWhyItSkipped(t *testing.T) {
	var buf bytes.Buffer
	doctorHealth(context.Background(), &buf, "127.0.0.1", 1, "")
	if !strings.Contains(buf.String(), "skipped: no agent answered at 127.0.0.1:1") {
		t.Fatalf("unreachable agent printed:\n%s", buf.String())
	}

	// An agent that answers /healthz but refuses the ring: a token it was not
	// given, typically.
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"ok":true,"seq":1}`) })
	mux.HandleFunc("/snapshot", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "unauthorized", http.StatusUnauthorized) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	h, p, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	n, _ := strconv.Atoi(p)
	buf.Reset()
	doctorHealth(context.Background(), &buf, h, n, "")
	if !strings.Contains(buf.String(), "asks for a token") || !strings.Contains(buf.String(), "--token") {
		t.Fatalf("refused ring printed:\n%s", buf.String())
	}
}

// The agent half runs even when prerequisites fail, and a finding in it does
// not change doctor's exit status in either direction.
func TestDoctorRunsTheHealthHalfWhateverThePrerequisitesSay(t *testing.T) {
	stubRouter(t, "0")
	c := deployCLI(t)
	c.opts.ContainerIP, c.opts.Port = ringAgent(t, loopEvents)
	var err error
	out := capture(t, func() { err = doctor(c) })
	if err == nil || !strings.Contains(err.Error(), "prerequisite(s) missing") {
		t.Errorf("doctor error = %v", err)
	}
	if !strings.Contains(out, "MISSING") || !strings.Contains(out, "WARN  layer2-loop") {
		t.Errorf("doctor printed:\n%s", out)
	}
}

// A ring longer than one snapshot request (BUFFER_S=3600 at 10 Hz holds
// 36 000 samples) must be read from its newest end: doctor reports what is
// happening now, and the oldest ringMax samples are an hour old.
func TestDoctorHealthReadsTheNewestEndOfALongRing(t *testing.T) {
	const seq, oldest = 36000, 1
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"ok":true,"seq":%d,"oldest_seq":%d,"rate_hz":10,"board":"RB5009"}`, seq, oldest)
	})
	var gotSince string
	mux.HandleFunc("/snapshot", func(w http.ResponseWriter, r *http.Request) {
		gotSince = r.URL.Query().Get("since")
		since, _ := strconv.ParseUint(gotSince, 10, 64)
		// Two samples right after since, so the answer is well-formed.
		for i := range uint64(2) {
			fmt.Fprintf(w, `{"seq":%d,"wall_ns":%d}`+"\n", since+1+i, int64(1788000000000000000)+int64(i)*1e8)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	h, p, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	n, _ := strconv.Atoi(p)
	var buf bytes.Buffer
	doctorHealth(context.Background(), &buf, h, n, "")
	if want := strconv.Itoa(seq - ringMax); gotSince != want {
		t.Fatalf("doctor asked since=%s, want %s (the newest %d of %d samples)\n%s", gotSince, want, ringMax, seq-oldest+1, buf.String())
	}

	for _, c := range []struct{ seq, oldest, want uint64 }{
		{160, 101, 100},       // short ring: from just before the oldest
		{10000, 1, 0},         // exactly ringMax: the whole ring
		{36000, 1, 26000},     // long ring: the newest ringMax
		{36000, 30000, 29999}, // oldest already inside the last ringMax
		{0, 0, 0},             // an empty ring
	} {
		if got := healthSince(c.seq, c.oldest); got != c.want {
			t.Errorf("healthSince(%d, %d) = %d, want %d", c.seq, c.oldest, got, c.want)
		}
	}
}

// Standalone doctor asks for the flash the install would need: with
// --remote-image no tar is uploaded, so the root the pulled image is
// extracted into, about 7 MiB, and 4 MiB of headroom, as install asks; from
// a tar, twice the assumed 7 MiB image plus that headroom.
func TestDoctorSizesTheFlashCheckLikeInstall(t *testing.T) {
	stubRouter(t, "0")
	for _, c := range []struct {
		remote string
		want   string
	}{
		{"jmrplens/mikroscope-agent:1.0.10", "free flash ≥ 11.0 MiB (extracted root)"},
		{"", "free flash ≥ 18.0 MiB (image tar + extracted root)"},
	} {
		cl := deployCLI(t)
		cl.opts.RemoteImage = c.remote
		cl.opts.ContainerIP, cl.opts.Port = "127.0.0.1", 1
		out := capture(t, func() { _ = doctor(cl) })
		if !strings.Contains(out, c.want) {
			t.Errorf("doctor with remote-image %q printed:\n%s\nwant %q", c.remote, out, c.want)
		}
	}
}

// What the agent says of itself is printed before the ring: its version beside
// this command's, and late ticks once they pass one in a hundred.
func TestDoctorHealthSaysWhatTheAgentReportsOfItself(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		h         router.Health
		want, not string
	}{
		"same version":   {router.Health{Version: version.Version + " (abc) built x", Seq: 1000}, "ok    agent " + version.Version, "late-ticks"},
		"other version":  {router.Health{Version: "0.0.1", Seq: 1000}, "agent 0.0.1, this command " + version.Version, "ok    agent"},
		"no version":     {router.Health{Seq: 1000}, "of an unknown version", "ok    agent"},
		"one percent":    {router.Health{Version: version.Version, Seq: 1000, Slipped: 10}, "ok    agent", "late-ticks"},
		"past a percent": {router.Health{Version: version.Version, Seq: 1000, Slipped: 11}, "late-ticks: 11 of the 1000", "note"},
	} {
		var buf bytes.Buffer
		printAgent(&buf, tc.h)
		if !strings.Contains(buf.String(), tc.want) || strings.Contains(buf.String(), tc.not) {
			t.Errorf("%s: printed %q, want %q and not %q", name, buf.String(), tc.want, tc.not)
		}
	}
}

// slowPuller answers n pulls and then runs into the deadline.
type slowPuller struct {
	answers int
	oldest  uint64 // the ring's oldest sample; the agent starts there
	cancel  context.CancelFunc
	asked   []string
}

func (p *slowPuller) Name() string { return "slow" }
func (p *slowPuller) Health(context.Context) (transport.Health, error) {
	return transport.Health{}, nil
}

func (p *slowPuller) Pull(ctx context.Context, since uint64, limit int) ([][]byte, *transport.Gap, error) {
	p.asked = append(p.asked, fmt.Sprintf("%d+%d", since, limit))
	if len(p.asked) > p.answers {
		p.cancel()
		return nil, nil, ctx.Err()
	}
	first := max(since+1, p.oldest)
	out := make([][]byte, 0, limit+1)
	out = append(out, []byte(`{"trigger":{"seq":1}}`))
	for i := range limit {
		out = append(out, fmt.Appendf(nil, `{"seq":%d}`, first+uint64(i))) // #nosec G115 -- a test's small count
	}
	return out, nil, nil
}

// The last two cases are a ring that moved while it was read: an old chunk the
// agent half dropped, and one it dropped whole and answers past its end.
func TestTheRingIsReadNewestFirst(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		answers        int
		oldest, from   uint64
		partial, fails bool
		asked          string
	}{
		{9, 101, 101, false, false, "490+10 470+20 430+40 350+80 190+160 100+90"},
		{2, 101, 471, true, false, "490+10 470+20 430+40"},
		{0, 101, 0, false, true, "490+10"},
		{9, 140, 140, false, false, "490+10 470+20 430+40 350+80 190+160 100+90"},
		{9, 220, 220, false, false, "490+10 470+20 430+40 350+80 190+160 100+90"},
	} {
		ctx, cancel := context.WithCancel(context.Background())
		p := &slowPuller{answers: tc.answers, oldest: tc.oldest, cancel: cancel}
		got, partial, err := newestFirst(ctx, p, 100, 500)
		cancel()
		if partial != tc.partial || (err != nil) != tc.fails || strings.Join(p.asked, " ") != tc.asked {
			t.Errorf("oldest %d, %d answers: partial %v, err %v, asked %v", tc.oldest, tc.answers, partial, err, p.asked)
		}
		if tc.fails {
			continue
		}
		if want := 500 - tc.from + 1; uint64(len(got)) != want {
			t.Fatalf("oldest %d: %d samples, want %d", tc.oldest, len(got), want)
		}
		for i, s := range got {
			if s.Seq != tc.from+uint64(i) { // #nosec G115 -- a test's small count
				t.Fatalf("oldest %d: sample %d at %d, want %d", tc.oldest, s.Seq, i, tc.from+uint64(i)) // #nosec G115 -- a test's small count
			}
		}
	}
}

// An agent that restarted between /healthz and the ring numbers from 1 again
// and answers nothing: that is not a clean ring.
func TestDoctorHealthDoesNotCallAnEmptyRingClean(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"ok":true,"seq":160,"oldest_seq":101}`) })
	mux.HandleFunc("/snapshot", func(http.ResponseWriter, *http.Request) {})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	h, p, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	n, _ := strconv.Atoi(p)
	var buf bytes.Buffer
	doctorHealth(context.Background(), &buf, h, n, "")
	if !strings.Contains(buf.String(), "gave no sample") || strings.Contains(buf.String(), "no loop signature") {
		t.Errorf("an empty ring printed:\n%s", buf.String())
	}
}
