package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/mikroscope/internal/health"
	"github.com/jmrplens/mikroscope/internal/router"
	"github.com/jmrplens/mikroscope/internal/sample"
	"github.com/jmrplens/mikroscope/internal/transport"
	"github.com/jmrplens/mikroscope/internal/version"
)

// healthTimeout bounds the whole agent half of doctor. Doctor is what an
// operator runs when something is wrong, and an agent that is not installed,
// or not reachable from this host, must cost a few seconds, not a hang.
const healthTimeout = 3 * time.Second

// ringMax is the most samples one snapshot request may ask the agent for.
const ringMax = 10000

// doctorHealth reads the agent's ring and prints what it shows. It never
// fails doctor: prerequisites decide the exit status, and what the running
// agent sees is advice. An agent this host cannot reach is said so, once.
func doctorHealth(ctx context.Context, w io.Writer, host string, port int, token string) {
	ctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	fmt.Fprintln(w, "health (what the running agent's ring shows now):")
	h, _, err := router.Probe(ctx, host, port, healthTimeout)
	if err != nil {
		fmt.Fprintf(w, "  skipped: no agent answered at %s from this host (%v)\n", net.JoinHostPort(host, strconv.Itoa(port)), err)
		return
	}
	printAgent(w, h)
	since := healthSince(h.Seq, h.OldestSeq)
	// Plain HTTP by design, as for every verb that talks to the agent: it
	// answers on a /30 veth inside the router, or on a LAN dst-nat guarded by
	// its bearer token, and a scratch container has no certificate to offer.
	base := (&url.URL{Scheme: "http", Host: net.JoinHostPort(host, strconv.Itoa(port))}).String()
	samples, partial, err := newestFirst(ctx, transport.NewDirect(base, token), since, h.Seq)
	if errors.Is(err, transport.ErrToken) {
		fmt.Fprintln(w, "  skipped: the agent asks for a token this command did not send, or sent wrong; pass --token (MIKROSCOPE_TOKEN)")
		return
	}
	if err != nil {
		fmt.Fprintf(w, "  skipped: the agent answered /healthz but its ring could not be read (%v)\n", err)
		return
	}
	// The agent restarted between the two reads, so its numbering did too, or
	// it has only just started. No sample is not a clean bill of health.
	if len(samples) == 0 {
		fmt.Fprintln(w, "  skipped: the ring gave no sample; the agent has just started or restarted, so run doctor again in a minute")
		return
	}
	if partial {
		fmt.Fprintf(w, "  note  the link is too slow to read the whole ring in %s: what follows is its newest part\n", healthTimeout)
	}
	printHealth(w, health.Analyze(h.Board, samples))
}

// firstChunk is small so that a slow link still finishes one read before the
// deadline, and the chunks double so that a fast one needs few requests.
const firstChunk = 10

// newestFirst reads the samples after since up to seq, newest chunk first, and
// returns them oldest first. A link too slow to carry the whole ring within
// the context gives the newest part of it and partial, rather than nothing.
func newestFirst(ctx context.Context, p transport.Puller, since, seq uint64) (samples []sample.Sample, partial bool, err error) {
	chunk := uint64(firstChunk)
	for to := seq; to > since; chunk *= 2 {
		n := min(chunk, to-since)
		lines, _, pullErr := p.Pull(ctx, to-n, int(n)) // #nosec G115 -- at most ringMax
		if pullErr != nil {
			if len(samples) > 0 && ctx.Err() != nil {
				return samples, true, nil //nolint:nilerr // the deadline: what was read before it is the answer, and partial says so
			}
			return nil, false, pullErr
		}
		samples = append(ringSamples(lines, to), samples...)
		to -= n
	}
	return samples, false, nil
}

// ringSamples decodes a chunk's samples up to number to. The agent drops old
// samples while the chunks are read, and then answers an old chunk from its
// new oldest sample on: into samples a newer chunk already gave.
func ringSamples(lines [][]byte, to uint64) []sample.Sample {
	out := make([]sample.Sample, 0, len(lines))
	for _, l := range lines {
		if bytes.HasPrefix(l, []byte(`{"trigger":`)) {
			continue // a capture marker, not a sample
		}
		var s sample.Sample
		if json.Unmarshal(l, &s) == nil && s.Seq <= to {
			out = append(out, s)
		}
	}
	return out
}

// slippedWarn is the share of late ticks, one in a hundred, above which the
// agent is not keeping the rate it was given.
const slippedWarn = 100

// printAgent comes before the ring is read, so a ring that cannot be read still
// leaves what /healthz already answered.
func printAgent(w io.Writer, h router.Health) {
	agent, _, _ := strings.Cut(h.Version, " ")
	if agent == version.Version {
		fmt.Fprintf(w, "  ok    agent %s, the same version as this command\n", agent)
	} else {
		fmt.Fprintf(w, "  note  agent %s, this command %s: `mikroscope upgrade`, with the install's own sizing flags, replaces the agent with this version\n", quoteUnknown(agent), version.Version)
	}
	if h.Slipped*slippedWarn > h.Seq {
		fmt.Fprintf(w, "  WARN  late-ticks: %d of the %d samples since the agent started finished after the next was due\n", h.Slipped, h.Seq)
		fmt.Fprintln(w, "        fix: the agent cannot keep its rate on this router; lower it with `mikroscope upgrade --rate <hz>`, passing the install's other sizing flags too")
	}
}

func quoteUnknown(v string) string {
	if v == "" {
		return "of an unknown version"
	}
	return v
}

// healthSince is the sequence to pull after so that doctor reads the NEWEST
// ringMax samples: from just before the oldest one when the ring holds no more
// than ringMax, otherwise ringMax back from the newest. The agent answers
// since=N&max=M with up to M samples after N, oldest first, so pulling from the
// oldest end of a longer ring (BUFFER_S=3600 at 10 Hz holds 36 000) would read
// an hour-old window and call it "now".
func healthSince(seq, oldest uint64) uint64 {
	since := uint64(0)
	if oldest > 0 {
		since = oldest - 1
	}
	if seq > ringMax && seq-ringMax > since {
		since = seq - ringMax
	}
	return since
}

func printHealth(w io.Writer, rep health.Report) {
	fmt.Fprintf(w, "  read %d samples covering %.0f s\n", rep.Samples, rep.Seconds)
	if len(rep.Findings) == 0 {
		fmt.Fprintln(w, "  ok    no loop signature, STP churn, link flap, softnet drop or agent short of memory in the window")
		return
	}
	for _, f := range rep.Findings {
		fmt.Fprintf(w, "  WARN  %s: %s\n", f.Check, f.Detail)
		fmt.Fprintf(w, "        fix: %s\n", f.Fix)
	}
}
