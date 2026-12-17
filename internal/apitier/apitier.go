// Package apitier samples what the container cannot see, over one persistent
// RouterOS API connection at 1 Hz: per-core load as RouterOS reports it,
// memory, health, interface rates, and, opt-in at its own cadence, the
// conntrack count. 1 Hz is RouterOS's own internal update cadence — on the
// reference RB5009 cpu-load is refreshed once per second, so sampling it at
// 100 ms returns runs of about ten identical values and buys nothing.
//
// No command here calls `/tool profile`: the `test` policy the RouterOS user
// needs is for the relay transport's `/tool fetch` alone, so `read,api` is
// enough for every API-tier mode.
package apitier

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	rosapi "github.com/jmrplens/mikroscope/internal/rosapi"
)

// Client is the slice of the API client the tier uses; tests fake it.
type Client interface {
	// RunArgsContext runs one sentence and returns its reply.
	RunArgsContext(ctx context.Context, sentences []string) (*rosapi.Reply, error)
}

// Sample is one 1 Hz read of the API tier. Field presence follows what the
// device answered; a failed command leaves its part nil.
type Sample struct {
	WallNS int64              `json:"wall_ns"` // agent clock (host clock + skew)
	System *System            `json:"system,omitempty"`
	Cores  []Core             `json:"cores,omitempty"`
	Health map[string]float64 `json:"health,omitempty"`
	Ifaces []Iface            `json:"ifaces,omitempty"`
	// IfaceCounters is the router's own per-port counter set, on its own slow
	// cadence (Options.CountersEvery). Present only on the rounds that polled
	// it. See IfaceCounters for why it exists beside Ifaces.
	IfaceCounters []IfaceCounters `json:"iface_counters,omitempty"`
	Conntrack     *uint64         `json:"conntrack,omitempty"`
	// Inventory is every interface's configuration as the router holds it —
	// type, role, bridge, comment — present only on the rounds that read it:
	// the first round and then every Options.LabelsEvery. See IfaceInfo.
	Inventory []IfaceInfo `json:"inventory,omitempty"`
	Errors    []string    `json:"errors,omitempty"`
}

// IfaceInfo is what one interface IS, as opposed to what it carries: the
// configuration that decides how its numbers may be read, from three reads
// that return configuration only (`/interface/print` restricted to
// name, default-name, type, comment and actual-mtu; `/interface/list/member`;
// `/interface/bridge/port`).
//
// It exists because the counters alone do not say which of them can be
// compared. On the reference RB5009 (RouterOS 7.24.2, 2026-09-16) `bridge` is
// the bridge's CPU-side port and `ether1` is a wire whose traffic the switch
// chip mostly forwards without the CPU: ether1 received 255.8 GB on the wire
// and 29.7 GB of it reached the CPU. Drawn side by side without their type
// they read as peers, and summed they double-count. The type and the bridge
// membership are what a panel needs to keep them apart.
//
// It is configuration, so it is read once at start and then on the slow
// labels cadence, never per poll: the API reads it costs are three short
// replies every five minutes.
type IfaceInfo struct {
	Name string `json:"name"`
	// DefaultName is the factory name of a physical port ("ether5") when the
	// operator renamed it, and equal to Name otherwise. The kernel log names
	// ports by the board's default names (procfs.RouterOSName), so this is
	// what lines a kernel record up with the current name. Empty for an
	// interface that has no default name (a bridge, a VLAN, a tunnel).
	DefaultName string `json:"default_name,omitempty"`
	// Type is RouterOS's own: ether, bridge, vlan, pppoe-out, wg, veth, ….
	// An ether that is a bridge member counts wire traffic, including frames
	// the switch chip forwarded in hardware; a bridge counts its CPU side.
	Type    string `json:"type,omitempty"`
	Comment string `json:"comment,omitempty"`
	// Role is the interface lists the interface belongs to, sorted and
	// comma-joined ("WAN", "LAN,VPN"). A bridge member that is in no list of
	// its own takes its bridge's lists, because that is how RouterOS
	// firewall rules match it. Empty when no list names it.
	Role string `json:"role,omitempty"`
	// Bridge is the bridge the interface is a port of, empty when none.
	Bridge string `json:"bridge,omitempty"`
	MTU    uint64 `json:"mtu,omitempty"` // actual-mtu; 0 when not reported
}

// System is /system/resource: RouterOS's 1 s cpu-load and memory view.
type System struct {
	CPULoad     uint64 `json:"cpu_load"`
	FreeMemory  uint64 `json:"free_memory"`
	TotalMemory uint64 `json:"total_memory"`
	FreeHDD     uint64 `json:"free_hdd"`
	UptimeS     uint64 `json:"uptime_s"`
	Version     string `json:"version"`
}

// Core is one row of /system/resource/cpu: percentages, as RouterOS sees
// them — a cross-check against the kernel tier, not a replacement.
type Core struct {
	Load, IRQ, Disk uint64
}

// Iface is one interface's instantaneous rates from monitor-traffic.
//
// The four traffic rates are always returned. The loss rates are not: on the
// reference RB5009 (RouterOS 7.24.2, 2026-09-15) monitor-traffic returns
// rx-drops, tx-drops and tx-queue-drops per second and NO error keys at all,
// and until that day this struct carried RxErrors/TxErrors fields that read a
// fabricated 0 for every port — a panel that said "no errors" on a port with
// 650 526 rx-overflow events. Losses holds exactly the loss keys the router
// returned, keyed by RouterOS's own
// name with the "-per-second" suffix dropped ("rx-drops", "tx-queue-drops");
// a key the router did not return is absent, never 0.
type Iface struct {
	Name                       string `json:"name"`
	RxBps, TxBps, RxPps, TxPps uint64
	Losses                     map[string]uint64 `json:"losses,omitempty"`
	// Comment is the interface's RouterOS comment ("TrueNAS - High Performance
	// Storage"), the human label an operator gave the port. It turns a
	// per-interface panel from "ether1" into what is actually plugged in. It
	// is CONFIG, not telemetry: read with the inventory and carried on every sample, so
	// the sinks can tag the row without a second lookup. Empty when the port
	// has no comment or comments were not fetched.
	Comment string `json:"comment,omitempty"`
	// Type, Role and Bridge are the interface's IfaceInfo fields, carried on
	// the row for the same reason as Comment. Empty until the inventory has
	// been read, and for an interface it does not list.
	Type   string `json:"type,omitempty"`
	Role   string `json:"role,omitempty"`
	Bridge string `json:"bridge,omitempty"`
}

// IfaceCounters is one interface's cumulative counters as RouterOS keeps
// them, keyed by RouterOS's own field name ("rx-overflow", "fp-rx-byte",
// "link-downs"). Two commands feed it, merged per interface:
// `/interface/ethernet print stats` (the MAC's typed error taxonomy, the
// collision family, the frame-size buckets, the driver counters) and
// `/interface print stats-detail` (the fast-path fp-* counters, link-downs,
// tx-queue-drop, the kernel-side byte/packet totals).
//
// WHY A MAP AND NOT A STRUCT. On 2026-09-15 the reference router's ether1 had
// 652 364 rx-overflow events, growing, and mikroscope reported "no errors" on
// it — because Iface.RxErrors is read from monitor-traffic, which does not
// return an error key for that port at all, and num() turns an absent key
// into a measured 0. A struct of 45 uint64 fields would repeat that shape for
// every counter this board or the next one happens not to report. A map holds
// exactly the keys the router returned: absent stays absent, and a board that
// has no collision counters (an SFP cage) produces no collision entries rather
// than a row of zeroes that reads as "no collisions".
//
// Only numeric fields that count something are kept (numericField). Names,
// MACs, timestamps and sizes such as mtu are dropped; what the interface is
// travels in the fields below, from the inventory.
//
// These are CUMULATIVE COUNTERS since boot or since the port's last reset,
// unlike Ifaces' instantaneous rates, so a consumer differences them — and
// they are polled slowly because a counter's information is in its change,
// not in reading it forty times a second. The single most useful derivation
// they enable, measured on ether1 (2.5 GbE to a NAS): rx-bytes 211.8 GB on
// the wire, driver-rx-byte 27.0 GB delivered to the CPU, fp-rx-byte 27.0 GB of
// that through the fast path — i.e. 87 % of that port's traffic was switched
// in hardware and never touched the CPU, and nearly all of the rest bypassed
// the slow path. No other source in this project can say that.
type IfaceCounters struct {
	Name     string            `json:"name"`
	Counters map[string]uint64 `json:"counters"`
	Comment  string            `json:"comment,omitempty"`
	Type     string            `json:"type,omitempty"`
	Role     string            `json:"role,omitempty"`
	Bridge   string            `json:"bridge,omitempty"`
}

// Options configure the tier.
type Options struct {
	Interfaces     []string      // for monitor-traffic; empty = none
	ConntrackEvery time.Duration // 0 = never
	LabelsEvery    time.Duration // inventory (labels, type, role, bridge) re-read cadence; 0 = default 5 min
	CountersEvery  time.Duration // per-port cumulative counters cadence; 0 = never
	Health         bool
}

// Reader runs the commands. Skew is added to the host clock so samples are
// stamped in the agent's time.
type Reader struct {
	Client Client
	Opts   Options
	SkewNS int64
	// Redial reopens the connection after the current one dies. The tier
	// holds ONE persistent TCP connection, so a router that reboots — or an
	// operator who restarts the API service — leaves every later command
	// writing to a dead socket, forever, with no path back. On the reference
	// RB5009 a RouterOS upgrade on 2026-09-19 did exactly that: the kernel
	// tier resynced two minutes after the reboot and carried on, while the
	// API tier failed every command for the next seven and a half hours,
	// until the collector was restarted by hand. Every panel fed by the API
	// — interface throughput, per-port counters, RouterOS cpu-load, and the
	// reboot count itself — was blank for that window.
	//
	// nil keeps the old behavior: no reconnection.
	Redial func(context.Context) (Client, error)
	// RedialEvery spaces the attempts. 0 means defaultRedialEvery; a negative
	// value, for tests, does not space them at all (a clock as coarse as
	// Windows' can read two calls a moment apart as the same instant). It matters
	// because Read issues four or five commands per round at 1 Hz: unspaced,
	// a router that is down would be dialed several times a second, and a
	// dial carries a login.
	RedialEvery time.Duration

	lastRedial time.Time
	redials    uint64
	// missing is the part of Options.Interfaces the last inventory did not
	// list, and known every name that inventory did; see monitored. known
	// survives a reconnection, which drops inv, so the round that reconnects
	// still leaves the missing names out. lastMissingCheck spaces the cheap
	// re-check of whether a missing name has come back.
	missing          []string
	known            map[string]bool
	lastMissingCheck time.Time
	lastConntrack    time.Time
	// inv maps interface name to its configuration. It is re-read on a slow
	// cadence (LabelsEvery, default 5 min) rather than every poll — but it IS
	// re-read, because an operator can edit a comment or move a port between
	// lists and the dashboard should follow within minutes, not only at the
	// next collector restart. nil until the first successful read.
	inv          map[string]IfaceInfo
	byDefault    map[string]string // default name -> current name
	lastInv      time.Time
	triedInv     bool // set once the first read has been attempted
	invUnsent    bool // a successful read not yet carried on a Sample
	lastCounters time.Time
}

// Read performs one round. It never fails as a whole: each command's error
// is recorded in Sample.Errors and the rest is still returned.
func (r *Reader) Read(ctx context.Context) Sample {
	s := Sample{WallNS: time.Now().UnixNano() + r.SkewNS}
	r.inventory(ctx, &s)
	if sys, err := r.system(ctx); err != nil {
		s.Errors = append(s.Errors, "resource: "+err.Error())
	} else {
		s.System = sys
	}
	if cores, err := r.cores(ctx); err != nil {
		s.Errors = append(s.Errors, "resource/cpu: "+err.Error())
	} else {
		s.Cores = cores
	}
	if r.Opts.Health {
		if h, err := r.health(ctx); err != nil {
			s.Errors = append(s.Errors, "health: "+err.Error())
		} else {
			s.Health = h
		}
	}
	if len(r.Opts.Interfaces) > 0 {
		if err := r.recheckMissing(ctx); err != nil {
			s.Errors = append(s.Errors, "interface names: "+err.Error())
		}
		if ifs, err := r.ifaces(ctx); err != nil {
			s.Errors = append(s.Errors, "monitor-traffic: "+err.Error())
		} else {
			s.Ifaces = ifs
		}
	}
	if r.Opts.CountersEvery > 0 && time.Since(r.lastCounters) >= r.Opts.CountersEvery {
		r.lastCounters = time.Now()
		if c, err := r.counters(ctx); err != nil {
			s.Errors = append(s.Errors, "counters: "+err.Error())
		} else {
			s.IfaceCounters = c
		}
	}
	if r.Opts.ConntrackEvery > 0 && time.Since(r.lastConntrack) >= r.Opts.ConntrackEvery {
		r.lastConntrack = time.Now()
		if n, err := r.conntrack(ctx); err != nil {
			s.Errors = append(s.Errors, "conntrack: "+err.Error())
		} else {
			s.Conntrack = &n
		}
	}
	return s
}

// inventory re-reads the configuration when it is due and hands it on once
// per successful read — including one the forwarder made before the first
// round, so the sinks hold it from the start.
func (r *Reader) inventory(ctx context.Context, s *Sample) {
	if r.inventoryDue() {
		if err := r.LoadInventory(ctx); err != nil {
			s.Errors = append(s.Errors, "inventory: "+err.Error())
		}
	}
	if r.invUnsent {
		r.invUnsent = false
		s.Inventory = r.InventoryList()
	}
}

func (r *Reader) run(ctx context.Context, words ...string) (*rosapi.Reply, error) {
	reply, err := r.exec(ctx, words)
	if err != nil {
		return nil, err
	}
	if reply == nil || len(reply.Re) == 0 {
		return nil, errors.New("empty reply")
	}
	return reply, nil
}

// ErrNotConnected is what every command returns while the tier has no
// connection: the collector started before the router was reachable, or the
// last reconnection attempt has not come round yet.
var ErrNotConnected = errors.New("not connected")

// defaultRedialEvery is the minimum spacing between reconnection attempts.
// Five seconds is short enough that a reboot costs a handful of samples and
// long enough that a router which is down is not dialed once per command.
const defaultRedialEvery = 5 * time.Second

// exec runs one sentence and, when the failure came from the transport
// rather than from the router, drops the connection, reopens it and runs the
// sentence once more. A command the router ANSWERED is never repeated: a
// !trap is a live device refusing a question, and asking it twice only spends
// the router's CPU.
//
// The connection is dropped WHETHER OR NOT the reconnection succeeds. A
// transport failure — a command timeout above all — can leave the router's
// reply still on its way, and the client has no tags to tell one reply from
// another: kept, the socket hands that late reply to the next command, and
// every command after it reads the reply of the one before. The reference
// collector did exactly that for ten hours on 2026-12-16, after a six-second
// link drop on its own host made a command time out while the network was
// unreachable, so the redial failed and the old socket was kept. With no
// client the rounds return ErrNotConnected until a dial succeeds.
func (r *Reader) exec(ctx context.Context, words []string) (*rosapi.Reply, error) {
	// No client at all is the collector having started while the router was
	// down — a reboot plus systemd's Restart=always is enough to arrange it —
	// or a connection exec dropped. The tier is not disabled for the life of
	// the process for that: it connects on the first round the router answers.
	if r.Client == nil {
		if !r.redial(ctx) {
			return nil, ErrNotConnected
		}
	}
	reply, err := r.Client.RunArgsContext(ctx, words)
	if err == nil || !transportFailure(err) {
		return reply, err
	}
	r.drop()
	if !r.redial(ctx) {
		return nil, err
	}
	reply, err = r.Client.RunArgsContext(ctx, words)
	if err != nil && transportFailure(err) {
		r.drop()
	}
	return reply, err
}

// transportFailure separates a connection that can no longer be trusted from
// a live router's refusal. A *DeviceError is the router answering, so the
// connection is healthy and the command was wrong — except for !fatal, which
// is the word RouterOS sends as it closes the session, and after which the
// socket is finished. Everything else (EOF, broken pipe, connection reset, a
// command timeout, a reply word the client does not know) reached us from the
// transport or left the stream at an unknown position.
func transportFailure(err error) bool {
	if dev, ok := errors.AsType[*rosapi.DeviceError](err); ok {
		return dev.Sentence == nil || dev.Sentence.Word == "!fatal"
	}
	return true
}

// drop closes the current connection and forgets it.
func (r *Reader) drop() {
	if closer, ok := r.Client.(io.Closer); ok {
		_ = closer.Close()
	}
	r.Client = nil
}

// redial reopens the connection, at most once per RedialEvery. It reports
// whether the caller now holds a usable client.
func (r *Reader) redial(ctx context.Context) bool {
	// Checked before the spacing clock is touched: a reader with no Redial
	// must not consume the window a reader that gains one would need.
	if r.Redial == nil {
		return false
	}
	every := r.RedialEvery
	if every == 0 {
		every = defaultRedialEvery
	}
	if every > 0 && !r.lastRedial.IsZero() && time.Since(r.lastRedial) < every {
		return false
	}
	r.lastRedial = time.Now()
	c, err := r.Redial(ctx)
	if err != nil {
		return false
	}
	r.drop()
	r.Client = c
	r.redials++
	// The inventory is dropped rather than kept, so the next round re-reads
	// it: a reconnection usually follows a reboot or an upgrade, and an
	// upgrade is exactly when an interface can change its name, type or
	// bridge. Stale labels on fresh rates would be worse than a moment's gap.
	r.inv, r.byDefault = nil, nil
	r.lastInv, r.triedInv = time.Time{}, false
	return true
}

// BootLog reads what RouterOS wrote about the boot it is in: the lines of
// its memory log that say why the router came up. The collector calls it
// once, when the agent's kernel boot id changed, so it is one command per
// reboot and never a poll.
//
// The memory buffer is the one to read because RouterOS empties it at every
// boot: on a router that also logs to disk, `/log/print` returns the earlier
// boots' lines as well, and `?buffer=memory` keeps this boot's alone.
// Measured in the virtual lab (CHR x86_64, RouterOS 7.24.4, 2026-10-05): the
// line is `router rebooted by ssh-cmd:admin@192.168.88.10/reboot` (topics
// system,info) after a /system/reboot, `router rebooted by
// ssh-cmd:…/script:rb/reboot` when a script ran it, `router rebooted by
// ssh-cmd:…/shutdown` after a shutdown and a power-on, and `router was
// rebooted without proper shutdown` (system,error,critical) after the power
// was pulled; with a disk action on the system topic, the plain read also
// returned the previous boot's lines and the memory read did not.
//
// An empty result with a nil error is an answer: the memory log holds no
// such line, because the buffer wrapped or no logging rule sends the system
// topic to memory.
func (r *Reader) BootLog(ctx context.Context) ([]string, error) {
	reply, err := r.exec(ctx, []string{"/log/print", "=.proplist=topics,message", "?buffer=memory"})
	if err != nil {
		return nil, err
	}
	return bootLines(reply), nil
}

// bootLines keeps the system-topic lines that say why the router came up:
// the two forms the lab produced, `router rebooted …` and `router was
// rebooted …`, and any line about the previous boot. Nothing else in the
// buffer is matched on a word alone, because a configuration change can
// quote a script whose source says reboot.
func bootLines(reply *rosapi.Reply) []string {
	var out []string
	for _, sen := range reply.Re {
		msg := strings.TrimSpace(sen.Map["message"])
		if !hasSystemTopic(sen.Map["topics"]) || slices.Contains(out, msg) {
			continue
		}
		if strings.HasPrefix(msg, "router rebooted") || strings.HasPrefix(msg, "router was rebooted") || strings.Contains(msg, "previous boot") {
			out = append(out, msg)
		}
	}
	return out
}

func hasSystemTopic(topics string) bool {
	return slices.Contains(strings.Split(topics, ","), "system")
}

// Redials is how many times the connection has been reopened. The collector
// reports it, because a tier that silently reconnects every minute is a
// different fault from one that has reconnected once after a reboot.
func (r *Reader) Redials() uint64 { return r.redials }

// LossKeys are the monitor-traffic per-second loss keys a router MAY return,
// in the order the sinks render them. Read through numPresent, never num:
// which of them a RouterOS version returns is the router's statement to make.
var LossKeys = [...]string{"rx-drops", "tx-drops", "tx-queue-drops", "rx-errors", "tx-errors"}

// num reads a key the command ALWAYS returns; an absent key reads 0. It is
// used only for /system/resource, /system/resource/cpu and the four
// monitor-traffic traffic rates, each of which every RouterOS version returns
// on every row. Any key a router may omit goes through numPresent instead:
// reporting "no errors" on a port with 650 526 rx-overflow events was
// exactly a num() on such a key.
func num(m map[string]string, key string) uint64 {
	v := strings.TrimSpace(m[key])
	v = strings.TrimSuffix(v, "%")
	n, _ := strconv.ParseUint(v, 10, 64)
	return n
}

// numPresent reads a key that may be absent, and says so.
func numPresent(m map[string]string, key string) (uint64, bool) {
	v, ok := m[key]
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(v), "%"), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

func (r *Reader) system(ctx context.Context) (*System, error) {
	reply, err := r.run(ctx, "/system/resource/print", "=.proplist=cpu-load,free-memory,total-memory,free-hdd-space,uptime,version")
	if err != nil {
		return nil, err
	}
	m := reply.Re[0].Map
	// Every /system/resource row carries uptime. One without it is not this
	// command's reply, and decoding it would write a fabricated uptime of 0,
	// which the dashboards' reboot count reads as uptime going backwards.
	if _, ok := m["uptime"]; !ok {
		return nil, errors.New("reply has no uptime: not a /system/resource reply")
	}
	return &System{
		CPULoad: num(m, "cpu-load"), FreeMemory: num(m, "free-memory"), TotalMemory: num(m, "total-memory"),
		FreeHDD: num(m, "free-hdd-space"), UptimeS: parseUptime(m["uptime"]), Version: m["version"],
	}, nil
}

func (r *Reader) cores(ctx context.Context) ([]Core, error) {
	reply, err := r.run(ctx, "/system/resource/cpu/print", "=.proplist=cpu,load,irq,disk")
	if err != nil {
		return nil, err
	}
	out := make([]Core, 0, len(reply.Re))
	for _, sen := range reply.Re {
		out = append(out, Core{Load: num(sen.Map, "load"), IRQ: num(sen.Map, "irq"), Disk: num(sen.Map, "disk")})
	}
	return out, nil
}

func (r *Reader) health(ctx context.Context) (map[string]float64, error) {
	reply, err := r.exec(ctx, []string{"/system/health/print", "=.proplist=name,value"})
	if err != nil {
		return nil, err
	}
	// A CHR, and any board with no sensor, answers with no row: that is its
	// reading, not a failed round.
	out := map[string]float64{}
	if reply == nil {
		return out, nil
	}
	for _, sen := range reply.Re {
		if v, convErr := strconv.ParseFloat(strings.TrimSpace(sen.Map["value"]), 64); convErr == nil && sen.Map["name"] != "" {
			out[sen.Map["name"]] = v
		}
	}
	return out, nil
}

// monitored is the part of Options.Interfaces the router has, as the last
// inventory read lists it; before the first read it is the whole list.
//
// monitor-traffic refuses the WHOLE command when one name in its list does
// not exist ("input does not match any value of interface"), so a single
// interface deleted on the router — a VLAN retired, a tunnel removed — used to
// blank the rates of every other interface on the list until someone edited
// the collector's configuration. On the reference collector that was two
// names and three days (2026-12-14..17). The names left out are kept in
// r.missing for the collector to say once (MissingInterfaces).
func (r *Reader) monitored() []string {
	if r.known == nil {
		return r.Opts.Interfaces
	}
	out := make([]string, 0, len(r.Opts.Interfaces))
	var missing []string
	for _, name := range r.Opts.Interfaces {
		if r.known[name] {
			out = append(out, name)
		} else {
			missing = append(missing, name)
		}
	}
	r.missing = missing
	return out
}

// missingRecheck is how often, while a name on the list is missing, the tier
// asks whether it has come back. It is one short reply of names, so an
// interface that reappears — a PPPoE binding redialled, an LTE modem
// enumerated after a reboot, a VLAN re-created — has its rates back within
// half a minute instead of at the next inventory read, which can be many
// minutes away.
const missingRecheck = 30 * time.Second

// cmdInterfacePrint lists the interfaces: their names for the re-check, their
// configuration for the inventory, their counters with stats-detail.
const cmdInterfacePrint = "/interface/print"

// recheckMissing reads the interface names, at most every missingRecheck,
// while some name on the list is missing, and re-reads the whole inventory
// when one has come back. A failed read keeps the last inventory, and its
// error is the round's to report: a timeout here is as much a diagnosis as
// one anywhere else.
func (r *Reader) recheckMissing(ctx context.Context) error {
	if len(r.missing) == 0 || time.Since(r.lastMissingCheck) < missingRecheck {
		return nil
	}
	r.lastMissingCheck = time.Now()
	reply, err := r.exec(ctx, []string{cmdInterfacePrint, "=.proplist=name"})
	if err != nil {
		return err
	}
	if reply == nil {
		return nil
	}
	for _, sen := range reply.Re {
		if slices.Contains(r.missing, sen.Map["name"]) {
			return r.LoadInventory(ctx)
		}
	}
	return nil
}

// MissingInterfaces is the part of Options.Interfaces that the router's last
// inventory did not list, so monitor-traffic is not asked for it. Empty when
// every name exists, and before the first inventory read.
func (r *Reader) MissingInterfaces() []string { return slices.Clone(r.missing) }

func (r *Reader) ifaces(ctx context.Context) ([]Iface, error) {
	list := r.monitored()
	if len(list) == 0 {
		return nil, nil
	}
	reply, err := r.run(ctx, "/interface/monitor-traffic", "=interface="+strings.Join(list, ","), "=once=")
	if err != nil {
		return nil, err
	}
	out := make([]Iface, 0, len(reply.Re))
	for _, sen := range reply.Re {
		m := sen.Map
		// A row for a name that was not asked for is not this command's
		// reply. It cannot happen on an aligned stream; it is the cheapest
		// guard there is against labeling another command's rows as rates.
		if !slices.Contains(list, m["name"]) {
			continue
		}
		f := Iface{
			Name: m["name"], RxBps: num(m, "rx-bits-per-second"), TxBps: num(m, "tx-bits-per-second"),
			RxPps: num(m, "rx-packets-per-second"), TxPps: num(m, "tx-packets-per-second"),
		}
		info := r.inv[f.Name]
		f.Comment, f.Type, f.Role, f.Bridge = info.Comment, info.Type, info.Role, info.Bridge
		for _, k := range LossKeys {
			if v, ok := numPresent(m, k+"-per-second"); ok {
				if f.Losses == nil {
					f.Losses = make(map[string]uint64, len(LossKeys))
				}
				f.Losses[k] = v
			}
		}
		out = append(out, f)
	}
	return out, nil
}

func (r *Reader) inventoryDue() bool {
	every := r.Opts.LabelsEvery
	if every <= 0 {
		every = 5 * time.Minute
	}
	return !r.triedInv || time.Since(r.lastInv) >= every
}

// LoadInventory reads what every interface is: name, default name, type,
// comment and MTU from `/interface`, the interface-list memberships, and the
// bridge ports. The forwarder calls it once before the first kernel pull, so
// kernel-log records are labeled from the start; Read then repeats it every
// LabelsEvery.
//
// It reads `/interface` and not `/interface/ethernet` on purpose: a bridge, a
// VLAN or a PPPoE link has a type and a comment too. Every read names its
// properties, and none of them can carry a secret, so what it holds is
// configuration and nothing else.
//
// A failed `/interface` read keeps the inventory already held rather than
// dropping it — a transient API error should not blank every panel's label —
// and is returned. The list and bridge reads are best effort: without them
// the inventory still has names, types and comments.
func (r *Reader) LoadInventory(ctx context.Context) error {
	r.triedInv = true
	r.lastInv = time.Now()
	reply, err := r.exec(ctx, []string{cmdInterfacePrint, "=.proplist=name,default-name,type,comment,actual-mtu"})
	if err != nil {
		return err
	}
	if reply == nil {
		return errors.New("empty reply")
	}
	inv, byDefault := parseInterfaces(reply)
	r.readBridgePorts(ctx, inv)
	lists := r.readListMembers(ctx)
	for name, info := range inv {
		roles := lists[name]
		if len(roles) == 0 && info.Bridge != "" {
			roles = lists[info.Bridge]
		}
		info.Role = joinSorted(roles)
		inv[name] = info
	}
	// Replace wholesale: a comment REMOVED in RouterOS must disappear here
	// too, which a merge would not do.
	r.inv, r.byDefault = inv, byDefault
	r.lastMissingCheck = time.Now() // a full read is itself a check
	r.known = make(map[string]bool, len(inv))
	for name := range inv {
		r.known[name] = true
	}
	r.invUnsent = true
	return nil
}

// parseInterfaces turns the /interface reply into the inventory's own shape,
// with the map from default name to current name beside it.
func parseInterfaces(reply *rosapi.Reply) (inv map[string]IfaceInfo, byDefault map[string]string) {
	inv = map[string]IfaceInfo{}
	byDefault = map[string]string{}
	for _, sen := range reply.Re {
		name := sen.Map["name"]
		if name == "" {
			continue
		}
		info := IfaceInfo{Name: name, DefaultName: sen.Map["default-name"], Type: sen.Map["type"], Comment: strings.TrimSpace(sen.Map["comment"])}
		info.MTU, _ = numPresent(sen.Map, "actual-mtu")
		if info.DefaultName != "" {
			byDefault[info.DefaultName] = name
		}
		inv[name] = info
	}
	return inv, byDefault
}

// readListMembers maps interface name to the interface lists that name it.
// Best effort: without it the inventory still has names, types and comments.
func (r *Reader) readListMembers(ctx context.Context) map[string][]string {
	lists := map[string][]string{}
	lr, err := r.exec(ctx, []string{"/interface/list/member/print", "=.proplist=list,interface"})
	if err != nil || lr == nil {
		return lists
	}
	for _, sen := range lr.Re {
		if i, l := sen.Map["interface"], sen.Map["list"]; i != "" && l != "" {
			lists[i] = append(lists[i], l)
		}
	}
	return lists
}

// readBridgePorts fills in each interface's bridge. A bridge port can name an
// interface LIST instead of an interface; that is not a port to label.
func (r *Reader) readBridgePorts(ctx context.Context, inv map[string]IfaceInfo) {
	br, err := r.exec(ctx, []string{"/interface/bridge/port/print", "=.proplist=interface,bridge"})
	if err != nil || br == nil {
		return
	}
	for _, sen := range br.Re {
		if info, ok := inv[sen.Map["interface"]]; ok {
			info.Bridge = sen.Map["bridge"]
			inv[info.Name] = info
		}
	}
}

func joinSorted(v []string) string {
	if len(v) == 0 {
		return ""
	}
	c := slices.Clone(v)
	slices.Sort(c)
	return strings.Join(slices.Compact(c), ",")
}

// InventoryList returns the inventory sorted by name; nil before the first
// successful read.
func (r *Reader) InventoryList() []IfaceInfo {
	if r.inv == nil {
		return nil
	}
	out := make([]IfaceInfo, 0, len(r.inv))
	for _, info := range r.inv {
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b IfaceInfo) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Port looks an interface up by the board's default name, which is how the
// kernel log names it (procfs.RouterOSName), and returns its current
// configuration. False before the first read, or when no interface has that
// default name.
func (r *Reader) Port(defaultName string) (IfaceInfo, bool) {
	name, ok := r.byDefault[defaultName]
	if !ok {
		return IfaceInfo{}, false
	}
	info, ok := r.inv[name]
	return info, ok
}

// counters runs the two per-port counter commands and merges them by
// interface name. Every interface the router lists is included — not only
// Options.Interfaces — because the counters are the inventory the rate view
// deliberately narrows: the port a fault lives on is often one nobody thought
// to monitor (the layer-2 loop of 2026-09-12 was on a port absent from the
// monitor-traffic list). Both replies are one round trip each.
func (r *Reader) counters(ctx context.Context) ([]IfaceCounters, error) {
	byName := map[string]map[string]uint64{}
	var order []string
	merge := func(reply *rosapi.Reply) {
		for _, sen := range reply.Re {
			name := sen.Map["name"]
			if name == "" {
				continue
			}
			m, ok := byName[name]
			if !ok {
				m = map[string]uint64{}
				byName[name] = m
				order = append(order, name)
			}
			for k, v := range sen.Map {
				if n, isNum := numericField(k, v); isNum {
					m[k] = n
				}
			}
		}
	}
	eth, err := r.run(ctx, "/interface/ethernet/print", "=stats=")
	if err != nil {
		return nil, fmt.Errorf("ethernet stats: %w", err)
	}
	merge(eth)
	all, err := r.run(ctx, cmdInterfacePrint, "=stats-detail=")
	if err != nil {
		return nil, fmt.Errorf("stats-detail: %w", err)
	}
	merge(all)
	out := make([]IfaceCounters, 0, len(order))
	for _, name := range order {
		info := r.inv[name]
		out = append(out, IfaceCounters{Name: name, Counters: byName[name], Comment: info.Comment, Type: info.Type, Role: info.Role, Bridge: info.Bridge})
	}
	return out, nil
}

// notCounters are the plain integers the two counter commands return that
// count nothing: sizes and a configured temperature. They parse as numbers,
// and every sink renders this map as a counter family (a Prometheus
// `_total`, an increase() over a bin), so they are dropped here rather than
// left for each consumer to know about. The MTU that matters travels as
// IfaceInfo.MTU.
var notCounters = map[string]bool{
	"mtu": true, "actual-mtu": true, "l2mtu": true, "max-l2mtu": true,
	"sfp-shutdown-temperature": true,
}

// numericField keeps a RouterOS field only when it is a plain unsigned
// integer counter. ".id", names, MACs, "true"/"false", timestamps and
// "unlimited/unlimited" are all rejected by the parse, and the sizes in
// notCounters by name; any other value that parses is a count.
func numericField(key, value string) (uint64, bool) {
	if key == "" || key[0] == '.' || notCounters[key] {
		return 0, false
	}
	n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

func (r *Reader) conntrack(ctx context.Context) (uint64, error) {
	reply, err := r.exec(ctx, []string{"/ip/firewall/connection/print", "=count-only="})
	if err != nil {
		return 0, err
	}
	if reply != nil && reply.Done != nil {
		if v, ok := reply.Done.Map["ret"]; ok {
			return strconv.ParseUint(v, 10, 64)
		}
	}
	for _, sen := range reply.Re {
		if v, ok := sen.Map["ret"]; ok {
			return strconv.ParseUint(v, 10, 64)
		}
	}
	return 0, errors.New("count-only returned no ret")
}

// parseUptime turns RouterOS "1w2d3h4m5s" into seconds.
func parseUptime(s string) uint64 {
	var total, n uint64
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
			n = n*10 + uint64(c-'0')
		case c == 'w':
			total, n = total+n*7*86400, 0
		case c == 'd':
			total, n = total+n*86400, 0
		case c == 'h':
			total, n = total+n*3600, 0
		case c == 'm':
			total, n = total+n*60, 0
		case c == 's':
			total, n = total+n, 0
		default:
			n = 0
		}
	}
	return total
}

// Dial opens the persistent connection with the command timeout the tier
// needs: one command in flight at a time, bounded.
func Dial(ctx context.Context, addr, user, password string) (*rosapi.Client, error) {
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c, err := rosapi.DialContext(dialCtx, addr, user, password)
	if err != nil {
		return nil, fmt.Errorf("api %s: %w", addr, err)
	}
	c.SetCommandTimeout(5 * time.Second)
	return c, nil
}
