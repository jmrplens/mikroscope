package routeros

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/jmrplens/mikroscope/internal/rosapi/proto"
)

// TestTimedOutReplyIsNeverReadByTheNextCommand pins the fix for the reply
// desync: a reply that arrives after its command timed out must not be
// returned to the next command. The client has no tags to tell replies
// apart, so the only safe thing is to stop using the stream — which is what
// the second command finding ErrConnectionBroken proves.
func TestTimedOutReplyIsNeverReadByTheNextCommand(t *testing.T) {
	c, server := newNetPair(t)
	t.Cleanup(func() { _ = server.Close() })
	c.SetCommandTimeout(150 * time.Millisecond)

	// The server answers the first command late (as a stalled link would
	// deliver it) and every later one at once, each with a reply that names
	// the command it answers.
	go func() {
		r, w := proto.NewReader(server), proto.NewWriter(server)
		first := true
		for {
			sen, err := r.ReadSentence()
			if err != nil {
				return
			}
			if first {
				first = false
				time.Sleep(300 * time.Millisecond)
			}
			w.BeginSentence()
			w.WriteWord("!re")
			w.WriteWord("=answers=" + sen.Word)
			if w.EndSentence() != nil {
				return
			}
			w.BeginSentence()
			w.WriteWord("!done")
			if w.EndSentence() != nil {
				return
			}
		}
	}()

	_, err := c.RunArgs([]string{"/interface/monitor-traffic"})
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)

	time.Sleep(250 * time.Millisecond) // the late reply has arrived by now
	reply, err := c.RunArgs([]string{"/system/resource/print"})
	require.ErrorIs(t, err, ErrConnectionBroken)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded, "the broken error names the failure that broke the stream")
	require.Nil(t, reply, "no reply, and above all not monitor-traffic's")
}

// TestTrapKeepsTheStream pins the other half: a !trap is the router
// answering, the reader consumed its reply to the !done, and the next command
// on the same connection is answered normally.
func TestTrapKeepsTheStream(t *testing.T) {
	c, s := newPair(t)
	defer deferCloser(t, c)

	go func() {
		defer deferCloser(t, s)
		s.readSentence(t, "/interface/monitor-traffic @ [{`interface` `VLAN_DIGI`}]")
		s.writeSentence(t, "!trap", "=message=input does not match any value of interface")
		s.writeSentence(t, "!done")
		s.readSentence(t, "/system/resource/print @ []")
		s.writeSentence(t, "!re", "=uptime=1d")
		s.writeSentence(t, "!done")
	}()

	_, err := c.Run("/interface/monitor-traffic", "=interface=VLAN_DIGI")
	var devErr *DeviceError
	require.ErrorAs(t, err, &devErr)
	require.NotErrorIs(t, err, ErrConnectionBroken)

	reply, err := c.Run("/system/resource/print")
	require.NoError(t, err)
	require.Equal(t, "1d", reply.Re[0].Map["uptime"])
}

// TestFatalAndUnknownReplyBreakTheStream: after !fatal RouterOS has closed
// the session, and after a word this client does not know the position in
// the stream is unknown. Neither connection is used again.
func TestFatalAndUnknownReplyBreakTheStream(t *testing.T) {
	for _, word := range []string{fatalSentence, "!xxx"} {
		t.Run(word, func(t *testing.T) {
			c, s := newPair(t)
			defer deferCloser(t, c)

			go func() {
				defer deferCloser(t, s)
				s.readSentence(t, "/ip/address @ []")
				s.writeSentence(t, word, "=message=gone")
			}()

			_, err := c.Run("/ip/address")
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrConnectionBroken, "the first error is the failure itself")

			_, err = c.Run("/ip/address")
			require.ErrorIs(t, err, ErrConnectionBroken)
			require.False(t, errors.Is(err, os.ErrDeadlineExceeded))
		})
	}
}

// TestLoginIsBoundedByTheDialContext: a router that accepts the TCP
// connection and never answers /login must not hold the dial past the
// context's deadline. The API tier and the relay reconnect from inside their
// poll loop, so a hung login would stop the collector.
func TestLoginIsBoundedByTheDialContext(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() }) // accepted, read, never answered
		}
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = DialContext(ctx, ln.Addr().String(), "u", "p")
	require.Error(t, err)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.Less(t, time.Since(start), 2*time.Second, "the login should give up near 300 ms")
}
