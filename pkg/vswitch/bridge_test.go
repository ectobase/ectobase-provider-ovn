// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package vswitch_test

import (
	"context"
	"errors"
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
