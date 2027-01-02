// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package vswitch_test

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"github.com/ectobase/ectobase-provider-ovn/pkg/vswitch"
	"github.com/ectobase/ectobase-provider-ovn/pkg/vswitch/vswitchtest"
)

const bridge = "br-test"

func flow(port uint32) vswitch.Flow {
	return vswitch.NewFlow(0, 10, 1, uint64(port), []vswitch.Field{vswitch.InPort(port)}, vswitch.Output(port+1))
}

func rules(ports ...uint32) func() vswitch.Rules {
	return func() vswitch.Rules {
		return vswitch.Rules{Meters: []vswitch.Meter{{ID: 1, Rate: 9}}, Flows: func(yield func(vswitch.Flow) bool) {
			for _, p := range ports {
				if !yield(flow(p)) {
					return
				}
			}
		}}
	}
}

func open(t *testing.T) (*vswitchtest.Switch, *vswitch.Bridge, context.Context) {
	s := vswitchtest.New(t, bridge)
	b := vswitch.Open(s.Dir, bridge, nil, logr.Discard())
	t.Cleanup(b.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return s, b, ctx
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !is(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not in 5 s: " + what)
		}
	}
}

func TestCached(t *testing.T) {
	s, _, ctx := open(t)
	c, err := vswitch.Cached(ctx, s.Dir)
	if want := (vswitch.Cache{Flows: 6, Limit: 200000, Missed: 7, Lost: 2}); err != nil || c != want {
		t.Errorf("it is %+v, %v", c, err)
	}
}

// A list that is not complete is an error, and never a shorter list: an agent would take away what it does not see.
func TestListIsWholeOrAnError(t *testing.T) {
	part := func(more byte) []byte { return []byte{0, 1, 0, more, 0, 0, 0, 0, 1, 2, 3, 4} }
	for name, c := range map[string]struct {
		says []byte // the kind of each message. 19 with another 19 behind it says that there is more
		fine bool
	}{
		"all parts":                     {[]byte{19, 19, 19}, true},
		"it ends after the first parts": {[]byte{19, 19, 0}, false},
		"an error between":              {[]byte{19, 1, 19}, false},
		"something else between":        {[]byte{19, 21, 19}, false},
	} {
		t.Run(name, func(t *testing.T) {
			at := filepath.Join(t.TempDir(), "s")
			l, err := net.Listen("unix", at)
			must(t, err)
			defer func() { _ = l.Close() }()
			go func() {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()
				head := make([]byte, 8)
				for head[1] != 18 { // after its hello
					if _, err := io.ReadFull(conn, head); err != nil {
						return
					}
					if _, err := io.CopyN(io.Discard, conn, int64(binary.BigEndian.Uint16(head[2:]))-8); err != nil {
						return
					}
				}
				for i, kind := range c.says {
					if kind == 0 {
						return
					}
					more := byte(1)
					if i == len(c.says)-1 {
						more = 0
					}
					b := part(more)
					_, _ = conn.Write(append(append([]byte{6, kind, 0, byte(8 + len(b))}, head[4:]...), b...))
				}
				_, _ = io.Copy(io.Discard, conn)
			}()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			conn, err := vswitch.Dial(ctx, at)
			must(t, err)
			defer conn.Close()
			is, err := conn.HasFlowTo(ctx, net.HardwareAddr{2, 0, 0, 0, 0, 1})
			if (err == nil) != c.fine || err == nil && !is {
				t.Errorf("it says %v, %v", is, err)
			}
			if ctx.Err() != nil {
				t.Error("it waited until the end of its time")
			}
		})
	}
}

// The first Write is everything, and the next ones only what changes.
func TestWrite(t *testing.T) {
	s, b, ctx := open(t)
	if b.There() || b.Settled(ctx) == nil {
		t.Error("nothing was written, and it says that all is there")
	}
	must(t, b.Write(ctx, rules(1, 2), nil))
	must(t, b.Write(ctx, rules(2, 3), &vswitch.Change{Gone: slices.Values([]vswitch.Flow{flow(1)}), Added: slices.Values([]vswitch.Flow{flow(3)}), Meters: rules()().Meters}))
	if got := s.Bundles(); !slices.Equal(got, []int{3, 2}) {
		t.Errorf("the bundles have %v changes", got)
	}
	must(t, b.Write(ctx, rules(2, 3), nil))
	if got := s.Bundles(); !slices.Equal(got, []int{3, 2, 3}) {
		t.Errorf("it does not know the last Write, and the bundles have %v changes", got)
	}
	was := s.Flows()
	s.Restart()
	eventually(t, "it writes all anew", func() bool { return len(s.Bundles()) == 4 && b.There() })
	if got := s.Flows(); !slices.Equal(got, was) || len(got) != 3 {
		t.Errorf("before the restart %v, and now %v", was, got)
	}
}

// What was closed is said only once Open vSwitch has all flows, and nothing in the datapath is from before.
func TestSettledAndRestarts(t *testing.T) {
	t.Run("a restart, and the flows are on their way", func(t *testing.T) {
		s, b, ctx := open(t)
		must(t, b.Write(ctx, rules(1, 2), nil))
		must(t, b.Settled(ctx))
		asked, go_ := make(chan bool, 1), make(chan bool)
		s.Do(func() { s.Commit = func() { asked <- true; <-go_ } })
		s.Restart()
		<-asked
		if b.There() {
			t.Error("the flows are not in, and it says that they are there")
		}
		if b.Settled(ctx) == nil {
			t.Error("the flows are not in, and it says that all packets go by them")
		}
		close(go_)
		eventually(t, "the flows are in again", b.There)
		must(t, b.Settled(ctx))
	})
	t.Run("a restart while it waits", func(t *testing.T) {
		s, b, ctx := open(t)
		must(t, b.Write(ctx, rules(1, 2), nil))
		rounds := 0
		s.Do(func() {
			s.Round = func() {
				if rounds++; rounds == 2 {
					s.Restart()
					eventually(t, "the flows are in again", func() bool { return len(s.Bundles()) == 2 && b.There() })
				}
			}
		})
		if b.Settled(ctx) == nil {
			t.Error("the rounds were of two lives of Open vSwitch, and it says that all is in effect")
		}
	})
	t.Run("a Write that did not get through", func(t *testing.T) {
		s, b, ctx := open(t)
		must(t, b.Write(ctx, rules(1, 2), nil))
		hold := make(chan bool)
		s.Do(func() { s.Commit = func() { <-hold } })
		short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		if err := b.Write(short, rules(1), &vswitch.Change{Gone: slices.Values([]vswitch.Flow{flow(2)})}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("nobody answered, and it says %v", err)
		}
		if b.There() || b.Settled(ctx) == nil {
			t.Error("nobody knows which flows are in, and it says that all is in effect")
		}
		close(hold)
		eventually(t, "it connects again and writes all", b.There)
		if got := s.Flows(); len(got) != 2 { // and its meter
			t.Errorf("it has %v", got)
		}
	})
}

// The time of a Write ends while it waits for the answer to its first message. The next ones have to get through.
func TestWriteAfterOneThatOpenedNothing(t *testing.T) {
	s, b, ctx := open(t)
	must(t, b.Write(ctx, rules(1), nil))
	hold := make(chan bool)
	s.Do(func() { s.Open = func() { <-hold } })
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := b.Write(short, rules(2), nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("nobody answered, and it says %v", err)
	}
	s.Do(func() { s.Open = nil })
	close(hold)
	eventually(t, "it writes all", b.There)
	must(t, b.Write(ctx, rules(3), nil))
	if got := s.Flows(); len(got) != 2 { // and its meter
		t.Errorf("it has %v", got)
	}
}

// Open vSwitch refuses one flow of many. The bridge stays as it was, and is not without that one.
func TestWriteOfARefusedFlow(t *testing.T) {
	s, b, ctx := open(t)
	must(t, b.Write(ctx, rules(1), nil))
	was := s.Flows()
	s.Do(func() { s.Refuse = func(_ byte, cookie uint64) bool { return cookie>>8 == 3 } })
	if err := b.Write(ctx, rules(2, 3, 4), nil); err == nil {
		t.Error("it refused a flow, and nobody says so")
	}
	if got := s.Flows(); !slices.Equal(got, was) {
		t.Errorf("it had %v, and after the refusal %v", was, got)
	}
	if b.There() || !b.Passes() {
		t.Errorf("the bridge has the flows of the Write before: %v, %v", b.There(), b.Passes())
	}
	s.Do(func() { s.Refuse = nil })
	must(t, b.Write(ctx, rules(2, 3, 4), nil))
	if got := s.Flows(); len(got) != 4 {
		t.Errorf("it has %v", got)
	}
}

// It is the same if it refuses a group.
func TestWriteOfARefusedGroup(t *testing.T) {
	s, b, ctx := open(t)
	to := func(port uint32, ids ...uint32) func() vswitch.Rules {
		return func() vswitch.Rules {
			var flows []vswitch.Flow
			var groups []vswitch.Group
			for _, id := range ids {
				flows = append(flows, vswitch.NewFlow(0, 1, 1, 0, []vswitch.Field{vswitch.InPort(id)}, vswitch.ToGroup(id)))
				groups = append(groups, vswitch.Group{ID: id, Buckets: []vswitch.Bucket{{Weight: 1, Do: []vswitch.Action{vswitch.Output(port)}}}})
			}
			return vswitch.Rules{Flows: slices.Values(flows), Groups: slices.Values(groups)}
		}
	}
	must(t, b.Write(ctx, to(7, 1, 2), nil))
	was := s.Flows()
	s.Do(func() { s.Refuse = func(kind byte, which uint64) bool { return kind == 15 && which == 2 } })
	if err := b.Write(ctx, to(8, 1, 2, 3), nil); err == nil {
		t.Error("it refused a group, and nobody says so")
	}
	if got := s.Flows(); !slices.Equal(got, was) {
		t.Errorf("it had %v, and after the refusal %v", was, got)
	}
	if b.There() || !b.Passes() {
		t.Errorf("the bridge has what it had before: %v, %v", b.There(), b.Passes())
	}
	s.Do(func() { s.Refuse = nil })
	must(t, b.Write(ctx, to(8, 1, 2, 3), nil))
	if got := s.Flows(); len(got) != 6 {
		t.Errorf("it has %v", got)
	}
}

// Open vSwitch is away. Who writes hears that soon, and the bridge gets the flows of that Write and no older ones once it is back.
func TestWriteWhileItIsAway(t *testing.T) {
	s, b, ctx := open(t)
	must(t, b.Write(ctx, rules(1, 2), nil))
	back := s.Away()
	eventually(t, "it hears that", func() bool { return !b.Passes() })
	began := time.Now()
	if err := b.Write(ctx, rules(3), nil); !errors.Is(err, vswitch.ErrAway) {
		t.Errorf("it is away, and a Write says %v", err)
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Errorf("that took %s", took)
	}
	back()
	eventually(t, "it writes all", b.There)
	if got := s.Bundles(); !slices.Equal(got, []int{3, 2}) {
		t.Errorf("the bundles have %v changes", got)
	}
}
