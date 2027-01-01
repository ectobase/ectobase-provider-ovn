// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"math"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/forward"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

func TestProbes(t *testing.T) {
	if err := DefaultProbes.Check(); err != nil {
		t.Error(err)
	}
	for flag, change := range map[string]func(p *Probes){
		"--probe-period=0s":                             func(p *Probes) { p.Period = 0 },
		"--probe-period=3h0m0s":                         func(p *Probes) { p.Period = 3 * time.Hour },
		"--probe-failure-threshold=9223372036854775807": func(p *Probes) { p.Failures = math.MaxInt },
		"--probe-success-threshold=9223372036854775807": func(p *Probes) { p.Successes = math.MaxInt },
		"--probe-timeout=500ms":                         func(p *Probes) { p.Timeout = p.Period },
		"--probe-timeout=99ms":                          func(p *Probes) { p.Timeout = 99 * time.Millisecond },
		"--probe-timeout=-1s":                           func(p *Probes) { p.Timeout = -time.Second },
		"--probe-retry-interval=49ms":                   func(p *Probes) { p.Retry = 49 * time.Millisecond },
		"--probe-retry-interval=401ms":                  func(p *Probes) { p.Retry = 401 * time.Millisecond },
		"--probe-failure-threshold=0":                   func(p *Probes) { p.Failures = 0 },
		"--probe-failure-threshold=20":                  func(p *Probes) { p.Failures = 20 }, // 10.4 s
		"--probe-success-threshold=0":                   func(p *Probes) { p.Successes = 0 },
		"--probe-success-threshold=121":                 func(p *Probes) { p.Successes = 121 }, // 60.5 s
	} {
		p := DefaultProbes
		change(&p)
		if err := p.Check(); err == nil || !strings.Contains(err.Error(), flag) {
			t.Errorf("%s: it says %v", flag, err)
		}
	}
	for _, p := range []Probes{
		{101 * time.Millisecond, 100 * time.Millisecond, 50 * time.Millisecond, 1, 1},
		{500 * time.Millisecond, 400 * time.Millisecond, 400 * time.Millisecond, 19, 120},
		{5 * time.Second, 4 * time.Second, time.Second, 1, 12},
	} {
		if err := p.Check(); err != nil {
			t.Errorf("%+v: %v", p, err)
		}
	}
}

// probed are the values for the tests of both agents, with what follows from them if somebody stops to answer right after a look, and when
// it counts again after it answers.
var probed = map[string]struct {
	p          Probes
	away, back time.Duration
}{
	"the defaults":    {DefaultProbes, 1900 * time.Millisecond, 5 * time.Second},
	"one bad look":    {Probes{500 * time.Millisecond, 400 * time.Millisecond, 100 * time.Millisecond, 1, 10}, 900 * time.Millisecond, 5 * time.Second},
	"five bad looks":  {Probes{500 * time.Millisecond, 400 * time.Millisecond, 200 * time.Millisecond, 5, 2}, 2900 * time.Millisecond, time.Second},
	"another rhythm":  {Probes{2 * time.Second, time.Second, 300 * time.Millisecond, 2, 3}, 5 * time.Second, 6 * time.Second},
	"a short timeout": {Probes{500 * time.Millisecond, 100 * time.Millisecond, 50 * time.Millisecond, 3, 10}, 1600 * time.Millisecond, 5 * time.Second},
}

// probedWorld is somebody who answers or not, in the time of synctest.
type probedWorld struct {
	sync.Mutex
	fakeEdge
	there   bool
	retries []time.Duration
	changed []time.Time // when the agent took the other way
	ready   bool
}

func (w *probedWorld) ask(ctx context.Context, retry time.Duration) bool {
	w.Lock()
	there := w.there
	w.retries = append(w.retries, retry)
	w.Unlock()
	if !there {
		<-ctx.Done()
	}
	return there
}

func (w *probedWorld) is(ready bool) {
	w.Lock()
	defer w.Unlock()
	if ready != w.ready {
		w.ready, w.changed = ready, append(w.changed, time.Now())
	}
}

func (w *probedWorld) set(there bool) time.Time {
	w.Lock()
	defer w.Unlock()
	w.there, w.changed = there, nil
	return time.Now()
}

func (w *probedWorld) Hosts(ctx context.Context, _ []int32, retry time.Duration) (int32, error) {
	if !w.ask(ctx, retry) {
		return 0, errors.New("nobody answers")
	}
	return 2, nil
}
func (*probedWorld) Routers() (map[bool][]forward.Hop, error) {
	return map[bool][]forward.Hop{true: {{Link: 1}}}, nil
}
func (w *probedWorld) Router(ctx context.Context, _ forward.Hop, retry time.Duration) error {
	if !w.ask(ctx, retry) {
		return errors.New("it does not answer")
	}
	return nil
}
func (*probedWorld) There(context.Context) (bool, error) { return true, nil }
func (*probedWorld) Needs(map[bool][]forward.Hop, map[bool]bool) (missing, better []string) {
	return nil, nil
}
func (w *probedWorld) Announce(_ context.Context, ready bool, _ []netip.Prefix) error {
	w.is(ready)
	return nil
}

// goes has it answer, stop and answer again, and says how long the agent needed each time.
func (w *probedWorld) goes(t *testing.T, p Probes, away, back time.Duration) {
	t.Helper()
	took := func(what string, since time.Time, want time.Duration) {
		t.Helper()
		time.Sleep(want + 2*p.Period)
		w.Lock()
		defer w.Unlock()
		if len(w.changed) != 1 || w.changed[0].Sub(since) != want {
			t.Errorf("%s: it took %v from %v, not %s", what, w.changed, since, want)
		}
	}
	time.Sleep(time.Duration(p.Successes+2) * p.Period)
	synctest.Wait() // it is between two looks now, right after one
	took("it is gone", w.set(false), away)
	time.Sleep(time.Until(time.Now().Truncate(p.Period).Add(p.Period)))
	synctest.Wait()
	took("it is back", w.set(true), back)
	w.Lock()
	defer w.Unlock()
	if slices.ContainsFunc(w.retries, func(d time.Duration) bool { return d != p.Retry }) {
		t.Errorf("it asks again after %v, not %s", w.retries, p.Retry)
	}
}

// A forwarder goes by the values when its next router is away.
func TestProbesOfAForwarder(t *testing.T) {
	for name, c := range probed {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := &probedWorld{there: true}
				f := &ForwarderAgent{cfg: ForwarderConfig{Edge: w, Probes: c.p, Repair: time.Hour, Patience: time.Minute, Log: logr.Discard()}, news: make(bell, 1), work: make(bell, 1),
					k: known{life: "one", object: true, table: "one"}, local: noOVN{}, numbers: []int32{2}, public: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}, began: time.Now()}
				ctx, stop := context.WithCancel(t.Context())
				go f.lookAlways(ctx)
				w.goes(t, c.p, c.away, c.back)
				stop()
				synctest.Wait()
			})
		})
	}
}

// And so does a host, when a forwarder is away.
func TestProbesOfAHost(t *testing.T) {
	for name, c := range probed {
		t.Run(name, func(t *testing.T) {
			h := dedicatedHost(t)
			h.hosts["other"] = v1alpha1.TunnelHostSpec{Forwarder: "other", ForwarderNumber: 301}
			w := &probedWorld{there: true, ready: true}
			h.cfg.Probes = c.p
			h.cfg.Look = func(ctx context.Context, all []int32, retry time.Duration) ([]int32, error) {
				if !w.ask(ctx, retry) {
					return []int32{301}, nil
				}
				return all, nil
			}
			h.restart()
			h.pass()
			h.heard = func(s nat.State) {
				w.is(slices.ContainsFunc(s.Public.Forwarders, func(f nat.Forwarder) bool { return f.Address == dataplane.PublicAddress(300) }))
			}
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := context.WithCancel(t.Context())
				go h.lookAlways(ctx)
				w.goes(t, c.p, c.away, c.back)
				stop()
				synctest.Wait()
			})
		})
	}
}
