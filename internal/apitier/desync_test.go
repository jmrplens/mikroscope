package apitier

// A wire-level fake RouterOS API: real proto framing over real TCP, and the
// real rosapi client with a command timeout. The fakeClient in
// apitier_test.go cannot express the reply desync, because it pairs each
// command with its reply by construction; only a stream can hold a reply
// that arrives after its command gave up.

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	rosapi "github.com/jmrplens/mikroscope/internal/rosapi"
	"github.com/jmrplens/mikroscope/internal/rosapi/proto"
)

type wireFake struct {
	ln net.Listener
	// stall, when > 0, delays the reply to the next command by that long,
	// once: a link that drops for that long holds the reply back, and every
	// later command queues behind it in the socket.
	stall atomic.Int64
	conns atomic.Int64
}

func newWireFake(t *testing.T) *wireFake {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &wireFake{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go f.serve()
	return f
}

func (f *wireFake) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.conns.Add(1)
		go func(c net.Conn) {
			defer func() { _ = c.Close() }()
			r, w := proto.NewReader(c), proto.NewWriter(c)
			for {
				sen, readErr := r.ReadSentence()
				if readErr != nil {
					return
				}
				if d := f.stall.Swap(0); d > 0 {
					time.Sleep(time.Duration(d))
				}
				if wireReply(w, sen) != nil {
					return
				}
			}
		}(c)
	}
}

func writeSentence(w proto.Writer, words ...string) error {
	w.BeginSentence()
	for _, x := range words {
		w.WriteWord(x)
	}
	return w.EndSentence()
}

// wireReply writes what RouterOS 7.x writes for each command the tier sends,
// including the !trap + !done it answers monitor-traffic with when the list
// names an interface that no longer exists.
func wireReply(w proto.Writer, sen *proto.Sentence) error {
	var rows [][]string
	switch sen.Word {
	case "/login":
	case "/system/resource/print":
		rows = [][]string{{"=cpu-load=4", "=free-memory=823000000", "=total-memory=1073741824", "=free-hdd-space=902000000", "=uptime=1d18h24m28s", "=version=7.25.3 (stable)"}}
	case "/system/resource/cpu/print":
		rows = [][]string{{"=cpu=cpu0", "=load=8", "=irq=0", "=disk=0"}}
	case "/system/health/print":
		rows = [][]string{{"=name=cpu-temperature", "=value=43"}}
	case "/interface/monitor-traffic":
		if strings.Contains(sen.Map["interface"], "VLAN_DIGI") {
			if err := writeSentence(w, "!trap", "=message=input does not match any value of interface"); err != nil {
				return err
			}
			break
		}
		rows = [][]string{{"=name=bridge", "=rx-bits-per-second=6648272", "=tx-bits-per-second=12762808", "=rx-packets-per-second=1404", "=tx-packets-per-second=2130"}}
	case "/interface/ethernet/print":
		rows = [][]string{{"=name=ether1", "=rx-bytes=211815136129", "=rx-overflow=652364"}}
	case "/interface/print":
		if _, ok := sen.Map["stats-detail"]; ok {
			rows = [][]string{{"=name=ether1", "=type=ether", "=rx-packet=123456"}}
			break
		}
		rows = [][]string{{"=name=bridge", "=type=bridge", "=comment=LAN core"}, {"=name=ether1", "=default-name=ether1", "=type=ether"}}
	case "/interface/list/member/print", "/interface/bridge/port/print":
	case "/ip/firewall/connection/print":
		return writeSentence(w, "!done", "=ret=6212")
	default:
		if err := writeSentence(w, "!trap", "=message=no such command"); err != nil {
			return err
		}
	}
	for _, row := range rows {
		if err := writeSentence(w, append([]string{"!re"}, row...)...); err != nil {
			return err
		}
	}
	return writeSentence(w, "!done")
}

func (f *wireFake) dial(ctx context.Context) (*rosapi.Client, error) {
	c, err := rosapi.DialContext(ctx, f.ln.Addr().String(), "u", "p")
	if err != nil {
		return nil, err
	}
	c.SetCommandTimeout(200 * time.Millisecond)
	return c, nil
}

// TestTimedOutReplyIsNeverReadByTheNextCommand is the 2026-12-16 incident on
// the reference collector, in miniature. The monitor-traffic list names an
// interface the router no longer has, so every round already carries that
// one !trap. Then one reply stalls past its command's deadline — the
// collector's own link dropped — and the reconnection fails, because the
// network is unreachable for a while longer.
//
// Before the fix the old socket was kept: the late reply was read by the next
// command, /system/resource returned monitor-traffic's error, uptime read 0,
// the port counters stopped, and nothing reconnected until a restart. After
// it, the timed-out connection is closed, the rounds say "not connected"
// until a dial succeeds, and no command ever reads another's reply.
func TestTimedOutReplyIsNeverReadByTheNextCommand(t *testing.T) {
	f := newWireFake(t)
	first, err := f.dial(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var reachable atomic.Bool
	ifaces := []string{"bridge", "VLAN_DIGI"}
	r := &Reader{
		Client:      first,
		Opts:        Options{Interfaces: ifaces, Health: true, CountersEvery: time.Hour, ConntrackEvery: time.Hour},
		RedialEvery: time.Nanosecond,
		Redial: func(ctx context.Context) (Client, error) {
			if !reachable.Load() {
				return nil, errors.New("dial tcp 192.168.0.1:8728: connect: network is unreachable")
			}
			return f.dial(ctx)
		},
	}
	t.Cleanup(func() {
		if c, ok := r.Client.(*rosapi.Client); ok {
			_ = c.Close()
		}
	})

	s := r.Read(context.Background())
	checkAligned(t, "healthy round", &s)
	if s.System == nil {
		t.Fatalf("healthy round: no /system/resource: %v", s.Errors)
	}

	// The link drops: the next reply (resource) misses its 200 ms deadline,
	// and the redial right after it fails.
	f.stall.Store(int64(300 * time.Millisecond))
	for i := range 6 {
		if i == 3 {
			r.lastCounters, r.lastConntrack = time.Time{}, time.Time{} // their cadence comes round
		}
		s = r.Read(context.Background())
		checkAligned(t, "outage round "+string(rune('1'+i)), &s)
		time.Sleep(50 * time.Millisecond) // the late reply lands during these rounds
	}
	if r.Redials() != 0 {
		t.Fatalf("redialed %d times while the network was unreachable", r.Redials())
	}

	// The network is back: the next round dials a fresh connection and the
	// tier is whole again, the counters included.
	reachable.Store(true)
	r.lastCounters = time.Time{}
	s = r.Read(context.Background())
	checkAligned(t, "after the outage", &s)
	if r.Redials() != 1 {
		t.Fatalf("Redials() = %d after the network came back, want 1", r.Redials())
	}
	if s.System == nil || s.System.UptimeS != 152668 {
		t.Fatalf("no correct /system/resource after reconnecting: %+v %v", s.System, s.Errors)
	}
	if len(s.IfaceCounters) == 0 || s.IfaceCounters[0].Counters["rx-packet"] != 123456 {
		t.Fatalf("port counters did not come back: %+v %v", s.IfaceCounters, s.Errors)
	}
	if got := f.conns.Load(); got != 2 {
		t.Errorf("the fake saw %d connections, want 2: the original and one redial", got)
	}
}

// checkAligned fails the test when a round holds anything decoded from
// another command's reply.
func checkAligned(t *testing.T, label string, s *Sample) {
	t.Helper()
	for _, e := range s.Errors {
		if strings.Contains(e, "does not match any value of interface") && !strings.HasPrefix(e, "monitor-traffic: ") {
			t.Fatalf("%s: another command read monitor-traffic's reply: %q", label, s.Errors)
		}
	}
	if s.System != nil && s.System.UptimeS == 0 {
		t.Fatalf("%s: /system/resource decoded a reply without uptime: %+v", label, s.System)
	}
	for _, i := range s.Ifaces {
		if i.Name != "bridge" {
			t.Fatalf("%s: monitor-traffic returned a row for %q, which is not on the list", label, i.Name)
		}
	}
	for _, c := range s.IfaceCounters {
		if c.Name != "ether1" {
			t.Fatalf("%s: counters for %q", label, c.Name)
		}
	}
}
