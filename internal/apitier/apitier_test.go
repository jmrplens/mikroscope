package apitier

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	rosapi "github.com/jmrplens/mikroscope/internal/rosapi"
	"github.com/jmrplens/mikroscope/internal/rosapi/proto"
)

// fakeClient answers by command word, the way the reference RB5009 did on
// 2026-09-11 (RouterOS 7.24.2): /system/resource/cpu returns per-core
// load/irq/disk, /interface/monitor-traffic one row of instantaneous rates,
// and /ip/firewall/connection/print count-only a single number.
type fakeClient struct {
	calls []string
	fail  string
}

func re(maps ...map[string]string) *rosapi.Reply {
	r := &rosapi.Reply{Done: &proto.Sentence{Word: "!done", Map: map[string]string{}}}
	for _, m := range maps {
		r.Re = append(r.Re, &proto.Sentence{Word: "!re", Map: m})
	}
	return r
}

// trap is a RouterOS !trap: the router answering a command with a refusal,
// on a connection that stays usable. A fake that answered an unknown command
// with a plain error would be reporting a transport failure, and the tier
// drops the connection on those.
func trap(msg string) error {
	return &rosapi.DeviceError{Sentence: &proto.Sentence{Word: "!trap", Map: map[string]string{"message": msg}}}
}

func (f *fakeClient) RunArgsContext(_ context.Context, words []string) (*rosapi.Reply, error) {
	f.calls = append(f.calls, strings.Join(words, " "))
	if f.fail != "" && strings.HasPrefix(words[0], f.fail) {
		return nil, trap("not enough permissions (9)")
	}
	switch words[0] {
	case "/system/resource/print":
		return re(map[string]string{"cpu-load": "4", "free-memory": "823000000", "total-memory": "1073741824", "free-hdd-space": "902000000", "uptime": "1d18h24m28s", "version": "7.24.2 (stable)"}), nil
	case "/system/resource/cpu/print":
		return re(map[string]string{"cpu": "cpu0", "load": "8", "irq": "0", "disk": "0"}, map[string]string{"cpu": "cpu1", "load": "1", "irq": "1", "disk": "0"}), nil
	case "/system/health/print":
		return re(map[string]string{"name": "cpu-temperature", "value": "43", "type": "C"}), nil
	case "/interface/ethernet/print":
		// The stats form: a mix of counters, names and non-numeric config, as
		// the RB5009 returns it (probed on the wire 2026-09-15).
		return re(map[string]string{
			".id": "*2", "name": "ether1", "comment": "TrueNAS", "mac-address": "00:00:5E:00:53:55",
			"running": "true", "advertise": "10M-baseT-half,1G-baseT-full", "bandwidth": "unlimited/unlimited",
			"rx-bytes": "211815136129", "mtu": "9000", "l2mtu": "9092", "max-l2mtu": "9570", "rx-overflow": "652364", "rx-fcs-error": "0", "driver-rx-byte": "27041265488", "tx-rx-64": "2200473",
		}), nil
	case "/interface/monitor-traffic":
		return re(map[string]string{"name": "bridge", "rx-bits-per-second": "6648272", "tx-bits-per-second": "12762808", "rx-packets-per-second": "1404", "tx-packets-per-second": "2130", "rx-drops-per-second": "0", "tx-queue-drops-per-second": "0"}), nil
	case "/interface/print":
		if len(words) > 1 && words[1] == "=stats-detail=" {
			return re(map[string]string{
				".id": "*2", "name": "ether1", "type": "ether", "last-link-down-time": "2026-09-10 00:31:37",
				"fp-rx-byte": "27041264782", "link-downs": "2", "rx-byte": "211815129604",
			},
				map[string]string{".id": "*9", "name": "bridge", "type": "bridge", "fp-rx-byte": "5", "link-downs": "0"}), nil
		}
		return re(map[string]string{"name": "bridge", "comment": "LAN core", "type": "bridge", "actual-mtu": "1500"},
			map[string]string{"name": "ether1", "default-name": "ether1", "comment": "TrueNAS", "type": "ether", "actual-mtu": "9000"},
			map[string]string{"name": "WAN-port", "default-name": "ether5", "type": "ether"},
			map[string]string{"name": "wg0", "type": "wg"}), nil
	case "/interface/list/member/print":
		return re(map[string]string{"list": "LAN", "interface": "bridge"},
			map[string]string{"list": "WAN", "interface": "WAN-port"},
			map[string]string{"list": "VPN", "interface": "wg0"},
			map[string]string{"list": "LAN", "interface": "wg0"}), nil
	case "/interface/bridge/port/print":
		// The last row names an interface list, as the reference router's
		// "VPN" bridge port does; it is not an interface to label.
		return re(map[string]string{"interface": "ether1", "bridge": "bridge"},
			map[string]string{"interface": "VPN", "bridge": "bridge"}), nil
	case "/ip/firewall/connection/print":
		r := re()
		r.Done.Map["ret"] = "6212"
		return r, nil
	}
	return nil, trap("no such command")
}

func TestReadCollectsEveryTierAndKeepsGoingOnErrors(t *testing.T) {
	c := &fakeClient{}
	r := &Reader{Client: c, Opts: Options{Interfaces: []string{"bridge"}, Health: true, ConntrackEvery: 1}, SkewNS: 5_000_000}
	s := r.Read(context.Background())
	assertSystemTier(t, &s)
	assertInterfaceTier(t, &s)
	if s.Conntrack == nil || *s.Conntrack != 6212 {
		t.Fatalf("conntrack: %v", s.Conntrack)
	}
	if len(s.Errors) != 0 || s.WallNS == 0 {
		t.Fatalf("sample: %+v", s)
	}
	// The inventory (three configuration reads) comes first in the round, so
	// every row after it is labeled; monitor-traffic is then call 6.
	if !strings.Contains(c.calls[0], "/interface/print") || len(s.Inventory) != 4 {
		t.Fatalf("inventory call %q, inventory %+v", c.calls[0], s.Inventory)
	}
	if !strings.Contains(c.calls[6], "=interface=bridge =once=") {
		t.Fatalf("monitor-traffic call: %q", c.calls[6])
	}
	// conntrack is rate-limited by ConntrackEvery and the inventory by its
	// own 5-minute default; a second read within both asks for neither, so it
	// makes exactly four calls (system, cpu, health, monitor-traffic).
	r.Opts.ConntrackEvery = 3600 * 1e9
	before := len(c.calls)
	s2 := r.Read(context.Background())
	if s2.Conntrack != nil || len(c.calls)-before != 4 || s2.Inventory != nil {
		t.Fatalf("conntrack/comment not rate-limited: %v calls=%d", s2.Conntrack, len(c.calls)-before)
	}
	if s2.Ifaces[0].Comment != "LAN core" {
		t.Fatalf("label lost between polls: %q", s2.Ifaces[0].Comment)
	}
	// A failing command is reported, the rest still comes back.
	fc := &fakeClient{fail: "/system/health"}
	s3 := (&Reader{Client: fc, Opts: Options{Health: true}, triedInv: true, lastInv: time.Now()}).Read(context.Background())
	if s3.System == nil || s3.Health != nil || len(s3.Errors) != 1 || !strings.HasPrefix(s3.Errors[0], "health: ") || !strings.Contains(s3.Errors[0], "not enough permissions") {
		t.Fatalf("partial read: %+v", s3)
	}
}

// assertSystemTier checks the resource, per-core and health values the fake
// client scripted.
func assertSystemTier(t *testing.T, s *Sample) {
	t.Helper()
	if s.System == nil || s.System.CPULoad != 4 || s.System.UptimeS != 1*86400+18*3600+24*60+28 || s.System.Version != "7.24.2 (stable)" {
		t.Fatalf("system: %+v", s.System)
	}
	if len(s.Cores) != 2 || s.Cores[0].Load != 8 || s.Cores[1].IRQ != 1 {
		t.Fatalf("cores: %+v", s.Cores)
	}
	if s.Health["cpu-temperature"] != 43 {
		t.Fatalf("health: %v", s.Health)
	}
}

// assertInterfaceTier checks the one monitored interface: its rates, only
// the loss keys the router returned, and its RouterOS comment as a label.
func assertInterfaceTier(t *testing.T, s *Sample) {
	t.Helper()
	if len(s.Ifaces) != 1 || s.Ifaces[0].Name != "bridge" || s.Ifaces[0].RxBps != 6648272 || s.Ifaces[0].TxPps != 2130 {
		t.Fatalf("ifaces: %+v", s.Ifaces)
	}
	// Only the loss keys the router returned are present (the fake returns
	// the two drop keys and, like the real RB5009, no error keys).
	if l := s.Ifaces[0].Losses; len(l) != 2 || l["rx-drops"] != 0 || l["tx-queue-drops"] != 0 {
		t.Fatalf("losses = %v, want exactly rx-drops and tx-queue-drops", l)
	}
	if _, fabricated := s.Ifaces[0].Losses["rx-errors"]; fabricated {
		t.Fatal("rx-errors present although the router never returned it")
	}
	// The interface's RouterOS comment and type come from the inventory.
	if s.Ifaces[0].Comment != "LAN core" || s.Ifaces[0].Type != "bridge" || s.Ifaces[0].Role != "LAN" {
		t.Fatalf("interface label: %q, want %q", s.Ifaces[0].Comment, "LAN core")
	}
}

func TestParseUptime(t *testing.T) {
	for in, want := range map[string]uint64{"1d18h24m28s": 152668, "5s": 5, "2w": 1209600, "3h": 10800, "": 0} {
		if got := parseUptime(in); got != want {
			t.Fatalf("parseUptime(%q) = %d, want %d", in, got, want)
		}
	}
}

// TestInterfaceLabelsRefreshAndFollowEdits covers the behavior the owner
// asked for (2026-09-15): a comment edited in RouterOS must reach the label
// within the re-poll interval, and a comment removed must disappear rather
// than linger. A short LabelsEvery makes the cadence observable in the test.
//
// A millisecond cadence with sleeps well past it, rather than a nanosecond
// cadence and a 2 ns sleep: on a coarse clock (Windows) a 2 ns sleep does not
// move time.Now() at all, so the refresh would never come due.
func TestInterfaceLabelsRefreshAndFollowEdits(t *testing.T) {
	fc := &labelClient{comment: "TrueNAS"}
	r := &Reader{Client: fc, Opts: Options{Interfaces: []string{"ether1"}, LabelsEvery: time.Millisecond}}

	if got := r.Read(context.Background()).Ifaces[0].Comment; got != "TrueNAS" {
		t.Fatalf("first label = %q, want TrueNAS", got)
	}
	// The operator renames the port.
	fc.comment = "TrueNAS - Storage"
	time.Sleep(50 * time.Millisecond)
	if got := r.Read(context.Background()).Ifaces[0].Comment; got != "TrueNAS - Storage" {
		t.Fatalf("label after edit = %q, want the new comment", got)
	}
	// The operator clears the comment entirely: the label must go, not stick.
	fc.comment = ""
	time.Sleep(50 * time.Millisecond)
	if got := r.Read(context.Background()).Ifaces[0].Comment; got != "" {
		t.Fatalf("label after removal = %q, want empty", got)
	}
}

// labelClient is a minimal client whose interface comment can be changed
// between reads.
type labelClient struct{ comment string }

func (l *labelClient) RunArgsContext(_ context.Context, words []string) (*rosapi.Reply, error) {
	switch words[0] {
	case "/interface/print":
		m := map[string]string{"name": "ether1"}
		if l.comment != "" {
			m["comment"] = l.comment
		}
		return re(m), nil
	case "/interface/monitor-traffic":
		return re(map[string]string{"name": "ether1", "rx-bits-per-second": "1000"}), nil
	}
	return nil, trap("no such command")
}
func (l *labelClient) Close() error { return nil }

// TestCountersKeepOnlyWhatTheRouterReturned is the structural fix for the
// defect that had mikroscope report "no errors" on a port with 650 526
// rx-overflow events: a counter the router did not return must be ABSENT,
// never 0, and the two commands must merge by interface.
func TestCountersKeepOnlyWhatTheRouterReturned(t *testing.T) {
	c := &fakeClient{}
	r := &Reader{Client: c, Opts: Options{CountersEvery: time.Nanosecond}}
	s := r.Read(context.Background())
	if len(s.IfaceCounters) != 2 {
		t.Fatalf("interfaces = %d, want ether1 and bridge: %+v", len(s.IfaceCounters), s.IfaceCounters)
	}
	eth := s.IfaceCounters[0]
	if eth.Name != "ether1" {
		t.Fatalf("first interface %q, want ether1", eth.Name)
	}
	// What the port is rides on its counter row.
	if eth.Type != "ether" || eth.Bridge != "bridge" || eth.Role != "LAN" || eth.Comment != "TrueNAS" {
		t.Errorf("counter row not categorized: %+v", eth)
	}
	// Merged from both commands.
	if eth.Counters["rx-overflow"] != 652364 || eth.Counters["link-downs"] != 2 || eth.Counters["fp-rx-byte"] != 27041264782 {
		t.Errorf("merge lost a counter: %v", eth.Counters)
	}
	// Non-numeric config never becomes a counter, and .id is not one either;
	// neither do the sizes that parse as numbers.
	for _, k := range []string{"mtu", "l2mtu", "actual-mtu", "max-l2mtu", "name", "comment", "mac-address", "running", "advertise", "bandwidth", "last-link-down-time", ".id", "type"} {
		if _, present := eth.Counters[k]; present {
			t.Errorf("%q is not a counter and must not be kept", k)
		}
	}
	// The bridge has no MAC counters; it must not gain zeroes for them.
	br := s.IfaceCounters[1]
	if _, present := br.Counters["rx-overflow"]; present {
		t.Errorf("bridge reported no rx-overflow; a fabricated 0 is the defect this exists to prevent: %v", br.Counters)
	}
	// Rate-limited like conntrack: a second read inside the interval does
	// not poll again and carries no counters.
	r.Opts.CountersEvery = time.Hour
	if s2 := r.Read(context.Background()); len(s2.IfaceCounters) != 0 {
		t.Errorf("counters re-polled inside CountersEvery")
	}
}

// TestInventoryCategorizesEveryInterface checks the three configuration reads
// combine the way RouterOS applies them: a bridge member in no list of its own
// takes its bridge's lists, an interface in two lists names both, a bridge
// port that is an interface list is not invented as an interface, and a
// renamed port is found by the default name the kernel log uses.
func TestInventoryCategorizesEveryInterface(t *testing.T) {
	r := &Reader{Client: &fakeClient{}}
	if err := r.LoadInventory(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := map[string]IfaceInfo{}
	for _, i := range r.InventoryList() {
		got[i.Name] = i
	}
	want := map[string]IfaceInfo{
		"bridge":   {Name: "bridge", Type: "bridge", Comment: "LAN core", Role: "LAN", MTU: 1500},
		"ether1":   {Name: "ether1", DefaultName: "ether1", Type: "ether", Comment: "TrueNAS", Role: "LAN", Bridge: "bridge", MTU: 9000},
		"WAN-port": {Name: "WAN-port", DefaultName: "ether5", Type: "ether", Role: "WAN"},
		"wg0":      {Name: "wg0", Type: "wg", Role: "LAN,VPN"},
	}
	if len(got) != len(want) {
		t.Fatalf("inventory = %+v", got)
	}
	for n, w := range want {
		if got[n] != w {
			t.Errorf("%s = %+v, want %+v", n, got[n], w)
		}
	}
	if p, ok := r.Port("ether5"); !ok || p.Name != "WAN-port" {
		t.Errorf("Port(ether5) = %+v, %v; want the renamed WAN-port", p, ok)
	}
	if _, ok := r.Port("eth4"); ok {
		t.Error("Port answered for a kernel name; it takes RouterOS default names only")
	}
}

// TestInventoryFailureKeepsWhatItHad: a transient API error must not blank
// every label the inventory already holds.
func TestInventoryFailureKeepsWhatItHad(t *testing.T) {
	c := &fakeClient{}
	r := &Reader{Client: c}
	if err := r.LoadInventory(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.fail = "/interface/print"
	if err := r.LoadInventory(context.Background()); err == nil {
		t.Fatal("a failed /interface read was not reported")
	}
	if len(r.InventoryList()) != 4 {
		t.Fatalf("inventory dropped on a failed re-read: %+v", r.InventoryList())
	}
}

// TestInventoryReadBeforeTheFirstRoundIsStillHandedOn: the forwarder reads
// the inventory before its first pull; the first Read must carry it to the
// sinks although no re-read is due yet, and only the first.
func TestInventoryReadBeforeTheFirstRoundIsStillHandedOn(t *testing.T) {
	r := &Reader{Client: &fakeClient{}}
	if err := r.LoadInventory(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s := r.Read(context.Background()); len(s.Inventory) != 4 {
		t.Fatalf("first round inventory = %+v", s.Inventory)
	}
	if s := r.Read(context.Background()); s.Inventory != nil {
		t.Fatalf("inventory repeated without a re-read: %+v", s.Inventory)
	}
}

// deadClient is a connection that has died: every command fails the way a
// socket does after the router at the other end rebooted. Close records that
// the reader let go of it.
type deadClient struct {
	err    error
	calls  int
	closed bool
}

func (d *deadClient) RunArgsContext(context.Context, []string) (*rosapi.Reply, error) {
	d.calls++
	return nil, d.err
}

func (d *deadClient) Close() error { d.closed = true; return nil }

// TestRedialAfterTransportFailure is the 2026-09-19 outage in miniature: the
// router rebooted, the tier's one connection died, and before this the reader
// wrote to that dead socket for seven and a half hours. It must reconnect and
// answer from the new connection instead.
func TestRedialAfterTransportFailure(t *testing.T) {
	dead := &deadClient{err: errors.New("write tcp 192.168.0.100:3062->192.168.0.1:8728: write: broken pipe")}
	live := &fakeClient{}
	dials := 0
	r := &Reader{
		Client: dead,
		Opts:   Options{Health: true, Interfaces: []string{"bridge"}},
		Redial: func(context.Context) (Client, error) { dials++; return live, nil },
	}
	s := r.Read(context.Background())
	if dials != 1 {
		t.Fatalf("dialed %d times, want exactly 1 (the attempts after it are spaced by RedialEvery)", dials)
	}
	if !dead.closed {
		t.Error("the dead connection was not closed; its socket leaks")
	}
	if r.Redials() != 1 {
		t.Errorf("Redials() = %d, want 1", r.Redials())
	}
	if s.System == nil {
		t.Fatal("no /system/resource after the reconnection: the retry did not run on the new client")
	}
	if len(s.Errors) != 0 {
		t.Errorf("the round still reported errors after reconnecting: %v", s.Errors)
	}
}

// TestNoRedialOnDeviceError: a !trap is the router answering on a healthy
// connection. Reconnecting there would throw away a good socket and ask the
// same refused question again.
func TestNoRedialOnDeviceError(t *testing.T) {
	trap := &deadClient{err: &rosapi.DeviceError{Sentence: &proto.Sentence{Word: "!trap", Map: map[string]string{"message": "not enough permissions (9)"}}}}
	dials := 0
	r := &Reader{
		Client: trap,
		Opts:   Options{Health: true},
		Redial: func(context.Context) (Client, error) { dials++; return &fakeClient{}, nil },
	}
	s := r.Read(context.Background())
	if dials != 0 {
		t.Errorf("dialed %d times on a !trap, want 0", dials)
	}
	if len(s.Errors) == 0 {
		t.Error("a !trap must still be reported as an error on the sample")
	}
}

// TestRedialOnFatal: !fatal is the word RouterOS sends as it closes the
// session, so unlike every other DeviceError the socket is finished.
func TestRedialOnFatal(t *testing.T) {
	fatal := &deadClient{err: &rosapi.DeviceError{Sentence: &proto.Sentence{Word: "!fatal", Map: map[string]string{"message": "session closed"}}}}
	dials := 0
	r := &Reader{
		Client: fatal,
		Opts:   Options{},
		Redial: func(context.Context) (Client, error) { dials++; return &fakeClient{}, nil },
	}
	r.Read(context.Background())
	if dials != 1 {
		t.Errorf("dialed %d times on !fatal, want 1", dials)
	}
}

// TestRedialIsSpaced: Read issues four or five commands a round at 1 Hz. A
// router that is down must not be dialed once per command — each dial
// carries a login.
func TestRedialIsSpaced(t *testing.T) {
	dead := &deadClient{err: errors.New("dial tcp 192.168.0.1:8728: connect: connection refused")}
	dials := 0
	r := &Reader{
		Client:      dead,
		Opts:        Options{Health: true, Interfaces: []string{"bridge"}, ConntrackEvery: time.Nanosecond, CountersEvery: time.Nanosecond},
		RedialEvery: time.Hour,
		Redial:      func(context.Context) (Client, error) { dials++; return nil, errors.New("still down") },
	}
	r.Read(context.Background())
	r.Read(context.Background())
	if dials != 1 {
		t.Errorf("dialed %d times across two rounds of a down router, want 1 (RedialEvery is an hour)", dials)
	}
	if r.Redials() != 0 {
		t.Errorf("Redials() = %d, want 0: no attempt succeeded", r.Redials())
	}
}

// TestRedialRereadsInventory: a reconnection usually follows a reboot or an
// upgrade, and an upgrade is when an interface can change its name, type or
// bridge. Keeping the labels from before would tag fresh rates with stale
// configuration.
func TestRedialRereadsInventory(t *testing.T) {
	live := &fakeClient{}
	r := &Reader{Client: live, Opts: Options{Interfaces: []string{"bridge"}}}
	if err := r.LoadInventory(context.Background()); err != nil {
		t.Fatalf("LoadInventory: %v", err)
	}
	if len(r.InventoryList()) == 0 {
		t.Fatal("no inventory read to begin with")
	}
	r.Client = &deadClient{err: errors.New("EOF")}
	r.Redial = func(context.Context) (Client, error) { return &fakeClient{}, nil }
	r.Read(context.Background())
	if r.inv != nil {
		t.Error("the inventory survived the reconnection; it must be re-read")
	}
	if r.inventoryDue() != true {
		t.Error("the inventory is not due after a reconnection")
	}
}

// TestNoClientConnectsOnFirstRound: the collector may start while the router
// is rebooting. That must cost the first rounds, not the whole process.
func TestNoClientConnectsOnFirstRound(t *testing.T) {
	r := &Reader{Opts: Options{Health: true}}
	if s := r.Read(context.Background()); len(s.Errors) == 0 {
		t.Error("a reader with no client and no Redial must report errors")
	}
	r.Redial = func(context.Context) (Client, error) { return &fakeClient{}, nil }
	s := r.Read(context.Background())
	if s.System == nil {
		t.Fatalf("still no system read after a Redial became available: %v", s.Errors)
	}
}

// TestBootLogReadsTheMemoryBufferForTheBootLines: one command, the memory
// buffer only, and only the lines that say why the router came up — the
// forms the lab's reboots, script and power cut produced — once each. A
// configuration change that quotes a reboot script is not one of them.
func TestBootLogReadsTheMemoryBufferForTheBootLines(t *testing.T) {
	t.Parallel()
	c := &bootLogClient{rows: []map[string]string{
		{"topics": "interface,info", "message": "lo link up"},
		{"topics": "system,info", "message": "router rebooted by ssh-cmd:admin@192.168.88.10/script:rb/reboot"},
		{"topics": "system,error,critical", "message": "router was rebooted without proper shutdown"},
		{"topics": "system,info", "message": "router rebooted by ssh-cmd:admin@192.168.88.10/script:rb/reboot"},
		{"topics": "system,info", "message": "script rb added by ssh-cmd:admin@192.168.88.10 (source=/system/reboot)"},
		{"topics": "system,error,critical", "message": "login failure for user x from 198.51.100.7 via ssh"},
		{"topics": "dhcp,info", "message": "router rebooted is not a dhcp line"},
	}}
	r := &Reader{Client: c}
	got, err := r.BootLog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"router rebooted by ssh-cmd:admin@192.168.88.10/script:rb/reboot", "router was rebooted without proper shutdown"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("BootLog = %q, want %q", got, want)
	}
	if len(c.calls) != 1 || c.calls[0] != "/log/print =.proplist=topics,message ?buffer=memory" {
		t.Errorf("calls = %q, want the one memory-buffer read", c.calls)
	}
	c.rows = nil
	if got, err = r.BootLog(context.Background()); err != nil || len(got) != 0 {
		t.Errorf("an empty buffer is an answer, not an error: %q %v", got, err)
	}
	c.fail = true
	if _, err = r.BootLog(context.Background()); err == nil {
		t.Error("a failed read returned no error")
	}
}

type bootLogClient struct {
	rows  []map[string]string
	calls []string
	fail  bool
}

func (c *bootLogClient) RunArgsContext(_ context.Context, words []string) (*rosapi.Reply, error) {
	c.calls = append(c.calls, strings.Join(words, " "))
	if c.fail {
		return nil, trap("not enough permissions (9)")
	}
	return re(c.rows...), nil
}

// noSensors is a router that answers /system/health with no row, as a CHR does.
type noSensors struct {
	fakeClient
	asked int
}

func (n *noSensors) RunArgsContext(ctx context.Context, words []string) (*rosapi.Reply, error) {
	if words[0] == "/system/health/print" {
		n.asked++
		return re(), nil
	}
	return n.fakeClient.RunArgsContext(ctx, words)
}

func TestARouterWithNoSensorIsNotAFailedRound(t *testing.T) {
	t.Parallel()
	c := &noSensors{}
	s := (&Reader{Client: c, Opts: Options{Health: true}, triedInv: true, lastInv: time.Now()}).Read(context.Background())
	if c.asked != 1 || len(s.Errors) != 0 || len(s.Health) != 0 || s.System == nil {
		t.Fatalf("asked %d time(s), errors %v, health %v", c.asked, s.Errors, s.Health)
	}
}

// goneIface is a router whose monitor-traffic refuses the whole command when
// one name on the list does not exist, as RouterOS does, and that has no
// VLAN_DIGI.
type goneIface struct{ fakeClient }

func (g *goneIface) RunArgsContext(ctx context.Context, words []string) (*rosapi.Reply, error) {
	if words[0] == "/interface/monitor-traffic" && strings.Contains(words[1], "VLAN_DIGI") {
		g.calls = append(g.calls, strings.Join(words, " "))
		return nil, trap("input does not match any value of interface")
	}
	return g.fakeClient.RunArgsContext(ctx, words)
}

// TestADeletedInterfaceDoesNotBlankTheOthers: monitor-traffic refuses the
// whole list over one name the router no longer has. On the reference
// collector two retired interfaces blanked the rates of fourteen others for
// three days (2026-12-14..17). Once the inventory says which names exist, the
// rest are monitored and the missing ones are reported.
func TestADeletedInterfaceDoesNotBlankTheOthers(t *testing.T) {
	g := &goneIface{}
	r := &Reader{Client: g, Opts: Options{Interfaces: []string{"bridge", "VLAN_DIGI"}}}
	s := r.Read(context.Background())
	if len(s.Errors) != 0 {
		t.Fatalf("errors: %v", s.Errors)
	}
	if len(s.Ifaces) != 1 || s.Ifaces[0].Name != "bridge" {
		t.Fatalf("ifaces = %+v, want bridge's rates", s.Ifaces)
	}
	if got := r.MissingInterfaces(); len(got) != 1 || got[0] != "VLAN_DIGI" {
		t.Errorf("MissingInterfaces() = %v, want [VLAN_DIGI]", got)
	}
	for _, c := range g.calls {
		if strings.HasPrefix(c, "/interface/monitor-traffic") && strings.Contains(c, "VLAN_DIGI") {
			t.Errorf("asked monitor-traffic for a name the inventory does not list: %q", c)
		}
	}
}

// TestBeforeTheInventoryTheWholeListIsAsked: with no inventory there is
// nothing to judge the names by, so the list goes as configured and a
// missing name is the router's error to report.
func TestBeforeTheInventoryTheWholeListIsAsked(t *testing.T) {
	r := &Reader{Client: &goneIface{}, Opts: Options{Interfaces: []string{"bridge", "VLAN_DIGI"}}, triedInv: true, lastInv: time.Now()}
	s := r.Read(context.Background())
	if len(s.Errors) != 1 || !strings.HasPrefix(s.Errors[0], "monitor-traffic: ") {
		t.Fatalf("errors = %v, want the router's refusal", s.Errors)
	}
	if r.MissingInterfaces() != nil {
		t.Errorf("MissingInterfaces() = %v before any inventory", r.MissingInterfaces())
	}
}

// foreignReplies answers every command with another command's reply: what a
// desynchronised stream hands the tier. Nothing decoded from it may reach a
// sample as a measurement.
type foreignReplies struct{}

func (foreignReplies) RunArgsContext(context.Context, []string) (*rosapi.Reply, error) {
	return re(map[string]string{"name": "cpu-temperature", "value": "43"}), nil
}

func TestAForeignReplyIsNotDecodedAsAMeasurement(t *testing.T) {
	r := &Reader{Client: foreignReplies{}, Opts: Options{Interfaces: []string{"bridge"}}, triedInv: true, lastInv: time.Now()}
	s := r.Read(context.Background())
	if s.System != nil {
		t.Errorf("a reply with no uptime was decoded as /system/resource: %+v", s.System)
	}
	if len(s.Ifaces) != 0 {
		t.Errorf("rows for an interface not on the list were kept: %+v", s.Ifaces)
	}
}

// TestAReconnectionKeepsTheMissingNamesOut: a reconnection drops the
// inventory, and the round it happens in must still leave out the names the
// last inventory did not list — otherwise monitor-traffic refuses the whole
// list again for that round, and every interface loses its rates.
func TestAReconnectionKeepsTheMissingNamesOut(t *testing.T) {
	g := &goneIface{}
	r := &Reader{
		Client: g, Opts: Options{Interfaces: []string{"bridge", "VLAN_DIGI"}},
		Redial: func(context.Context) (Client, error) { return g, nil }, RedialEvery: -1,
	}
	_ = r.Read(context.Background())
	if !r.redial(context.Background()) {
		t.Fatal("redial failed")
	}
	if r.inv != nil {
		t.Fatal("the reconnection should drop the inventory")
	}
	g.calls = nil
	s := r.ifacesForTest(context.Background())
	if len(s.Errors) != 0 || len(s.Ifaces) != 1 || s.Ifaces[0].Name != "bridge" {
		t.Fatalf("after a reconnection: errors %v, ifaces %+v", s.Errors, s.Ifaces)
	}
}

// ifacesForTest runs only the monitor-traffic step of a round.
func (r *Reader) ifacesForTest(ctx context.Context) Sample {
	var s Sample
	ifs, err := r.ifaces(ctx)
	if err != nil {
		s.Errors = append(s.Errors, "monitor-traffic: "+err.Error())
	}
	s.Ifaces = ifs
	return s
}

// returningIface is a router on which VLAN_DIGI is missing until back is set.
type returningIface struct {
	fakeClient
	back bool
}

func (g *returningIface) RunArgsContext(ctx context.Context, words []string) (*rosapi.Reply, error) {
	if words[0] == "/interface/print" && len(words) > 1 && words[1] != "=stats-detail=" || words[0] == "/interface/print" && len(words) == 1 {
		g.calls = append(g.calls, strings.Join(words, " "))
		rows := []map[string]string{{"name": "bridge", "type": "bridge"}}
		if g.back {
			rows = append(rows, map[string]string{"name": "VLAN_DIGI", "type": "vlan"})
		}
		return re(rows...), nil
	}
	if words[0] == "/interface/monitor-traffic" {
		g.calls = append(g.calls, strings.Join(words, " "))
		var rows []map[string]string
		for name := range strings.SplitSeq(strings.TrimPrefix(words[1], "=interface="), ",") {
			rows = append(rows, map[string]string{"name": name, "rx-bits-per-second": "1"})
		}
		return re(rows...), nil
	}
	return g.fakeClient.RunArgsContext(ctx, words)
}

// TestAMissingInterfaceThatComesBackIsMonitoredSoon: a name missing at an
// inventory read — a PPPoE binding redialling, an LTE modem not yet
// enumerated — is asked about again within missingRecheck, not only at the
// next inventory read, many minutes away.
func TestAMissingInterfaceThatComesBackIsMonitoredSoon(t *testing.T) {
	g := &returningIface{}
	r := &Reader{Client: g, Opts: Options{Interfaces: []string{"bridge", "VLAN_DIGI"}, LabelsEvery: time.Hour}}
	s := r.Read(context.Background())
	if len(s.Ifaces) != 1 || len(r.MissingInterfaces()) != 1 {
		t.Fatalf("first round: ifaces %+v, missing %v", s.Ifaces, r.MissingInterfaces())
	}
	g.back = true
	s = r.Read(context.Background())
	if len(s.Ifaces) != 1 {
		t.Fatalf("the re-check ran before missingRecheck elapsed: %+v", s.Ifaces)
	}
	r.lastMissingCheck = time.Now().Add(-missingRecheck)
	s = r.Read(context.Background())
	if len(s.Ifaces) != 2 || len(r.MissingInterfaces()) != 0 {
		t.Fatalf("after the re-check: ifaces %+v, missing %v", s.Ifaces, r.MissingInterfaces())
	}
}

// failingRecheck is a router whose interface-name read fails while broke is
// set.
type failingRecheck struct {
	returningIface
	broke bool
}

func (g *failingRecheck) RunArgsContext(ctx context.Context, words []string) (*rosapi.Reply, error) {
	if g.broke && words[0] == cmdInterfacePrint && len(words) > 1 && words[1] == "=.proplist=name" {
		return nil, trap("not enough permissions (9)")
	}
	return g.returningIface.RunArgsContext(ctx, words)
}

// TestAFailedRecheckIsReported: when every listed name is missing, the
// re-check is the round's only interface command, and its failure must reach
// the sample — otherwise the round reads as healthy and its cause is lost.
func TestAFailedRecheckIsReported(t *testing.T) {
	g := &failingRecheck{}
	r := &Reader{Client: g, Opts: Options{Interfaces: []string{"VLAN_DIGI"}, LabelsEvery: time.Hour}}
	_ = r.Read(context.Background())
	g.broke = true
	r.lastMissingCheck = time.Now().Add(-missingRecheck)
	s := r.Read(context.Background())
	found := false
	for _, e := range s.Errors {
		found = found || strings.HasPrefix(e, "interface names: ")
	}
	if !found {
		t.Fatalf("the re-check's failure is not in the round's errors: %v", s.Errors)
	}
	if got := r.MissingInterfaces(); len(got) != 1 {
		t.Errorf("a failed re-check changed what is missing: %v", got)
	}
}
