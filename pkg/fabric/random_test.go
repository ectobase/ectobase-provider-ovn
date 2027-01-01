// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

var (
	seed  = flag.Uint64("fabric.seed", 0, "the seed of the random run; 0: one of its own")
	steps = flag.Int("fabric.steps", 1500, "the steps of the random run")
)

// flaky is a store that fails: a write is lost, or it is made and the answer is lost. So every
// call may end after any of its writes, as if the process had died there.
type flaky struct {
	client.Client
	on  *bool
	rnd *rand.Rand
}

var errLost = errors.New("connection lost")

func (f flaky) write(fn func() error) error {
	if !*f.on {
		return fn()
	}
	switch f.rnd.IntN(16) {
	case 0:
		return errLost
	case 1:
		if err := fn(); err != nil {
			return err
		}
		return errLost
	}
	return fn()
}

func (f flaky) Create(ctx context.Context, o client.Object, opts ...client.CreateOption) error {
	return f.write(func() error { return f.Client.Create(ctx, o, opts...) })
}

func (f flaky) Update(ctx context.Context, o client.Object, opts ...client.UpdateOption) error {
	return f.write(func() error { return f.Client.Update(ctx, o, opts...) })
}

func (f flaky) Delete(ctx context.Context, o client.Object, opts ...client.DeleteOption) error {
	return f.write(func() error { return f.Client.Delete(ctx, o, opts...) })
}

func (f flaky) Patch(ctx context.Context, o client.Object, p client.Patch, opts ...client.PatchOption) error {
	return f.write(func() error { return f.Client.Patch(ctx, o, p, opts...) })
}

// run is an attachment as the test knows it.
type run struct {
	v     vm
	epoch int64
	host  string
	over  bool            // a Fence or a Withdraw of it was OK
	quiet map[string]bool // the hosts that took nothing from it since
}

// TestRandomRun does what can happen in any order, and checks the properties of
// models/tla/CutOff.tla after each step. In the end everything has to be over by itself.
func TestRandomRun(t *testing.T) {
	s := *seed
	if s == 0 {
		s = rand.Uint64()
	}
	t.Logf("go test ./pkg/fabric -run TestRandomRun -fabric.seed=%d -fabric.steps=%d", s, *steps)
	rnd := rand.New(rand.NewPCG(s, 1))
	names := []string{"h1", "h2", "h3"}
	w := newWorld(t, names...)
	w.machines["y"] = true
	on := true
	lead := func() {
		w.lead()
		w.b.cfg.Client = flaky{w.b.cfg.Client, &on, rnd}
	}
	vms := []vm{w.vm("v", "n"), w.vm("x", "n"), w.vm("y", "m")}
	lead()
	next, runs := map[string]int64{"v": 2, "x": 2, "y": 2}, map[string]*run{}
	var log []string
	fail := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("%s\nthe last steps:\n%s", fmt.Sprintf(format, args...), strings.Join(log[max(0, len(log)-40):], "\n"))
	}
	// in are the hosts that take part, by what is on record.
	in := func() map[string]bool {
		l, all := &dataplanev1alpha1.TunnelHostList{}, map[string]bool{}
		must(t, w.c.List(t.Context(), l))
		for _, th := range l.Items {
			all[th.Name] = len(th.Spec.DroppedFor) == 0
			for _, a := range th.Spec.DroppedFor { // DropHasReason
				r, known := runs[a]
				if known && w.record(r.v.name).st.FencedUpTo < r.epoch {
					fail("%s is dropped for %s, which was not fenced", th.Name, a)
				}
			}
		}
		return all
	}
	ended := func(r *run) {
		if r.over {
			return
		}
		// AnswerHolds
		if w.hosts[r.host].port[r.v.id(r.epoch)] == "open" && in()["c."+r.host] {
			fail("the end of %s was answered, and its port is open on a host that takes part", r.v.id(r.epoch))
		}
		r.over, r.quiet = true, map[string]bool{}
	}
	check := func() {
		open, part := map[string]string{}, in()
		for id, r := range runs {
			if w.hosts[r.host].port[id] != "open" {
				continue
			}
			takes := part["c."+r.host]
			if r.over && takes {
				fail("NoOldPortBack: %s is over, and its port is open on a host that takes part", id)
			}
			if other := open[r.v.nic]; takes && other != "" && other != r.v.name {
				fail("OneMachine: the interface %s is on the network for %s and %s", r.v.nic, other, r.v.name)
			}
			if takes {
				open[r.v.nic] = r.v.name
			}
		}
		for id, r := range runs { // StaysSilent
			for q, a := range w.hosts {
				if !r.over || q == r.host {
					continue
				}
				if takes := a.in["c."+r.host] && w.hosts[r.host].port[id] == "open"; !takes {
					r.quiet[q] = true
				} else if r.quiet[q] {
					fail("StaysSilent: %s takes packets of %s again", q, id)
				}
			}
		}
	}
	pick := func() (vm, *run) {
		v := vms[rnd.IntN(len(vms))]
		var own []*run
		for e := next[v.name] - 1; e > 1 && len(own) < 3; e-- {
			if r := runs[v.id(e)]; r != nil {
				own = append(own, r)
			}
		}
		if len(own) == 0 {
			return v, nil
		}
		return v, own[rnd.IntN(len(own))]
	}
	answers, commits, moves, drops, passed, restores := 0, 0, 0, 0, 0, 0
	holder, dropped := map[string]string{}, map[string]bool{}
	// again deletes a host, and it joins as a new one, with the ports that it has.
	again := func(h string) error {
		a := w.hosts[h]
		if err := w.b.ForgetHost(t.Context(), "c."+h); err != nil {
			return err
		}
		w.join(h, a.address)
		w.hosts[h].port = a.port
		return nil
	}
	// little says that the run has no word on something yet. By chance that is so after some of the runs
	// of the usual length, and those go on.
	little := func() bool {
		return *steps >= 1000 && min(commits/10, moves, answers/10, drops, passed, restores) == 0
	}
	for i := 0; i < *steps || little() && i < 4**steps; i++ {
		h := names[rnd.IntN(len(names))]
		a, what := w.hosts[h], ""
		v, r := pick()
		switch n := rnd.IntN(100); {
		case n < 12:
			mode := active
			if rnd.IntN(3) == 0 {
				mode = target
			}
			if !a.silent {
				e := next[v.name]
				next[v.name]++
				runs[v.id(e)] = &run{v: v, epoch: e, host: h}
				err := v.commit(e, h, mode)
				if err == nil {
					commits++
					if o := holder[v.nic]; o != "" && o != v.name {
						passed++
					}
					holder[v.nic] = v.name
				}
				what = fmt.Sprintf("commit %s on %s as %v: %v", v.id(e), h, mode, err)
			}
		case n < 18 && r != nil:
			if !r.over { // no cell does it otherwise, and after a restore the backend may not know any more
				what = fmt.Sprintf("commit %s again: %v", v.id(r.epoch), v.commit(r.epoch, r.host, active))
			}
		case n < 24 && r != nil:
			err := v.promote(r.epoch)
			if what = fmt.Sprintf("promote %s: %v", v.id(r.epoch), err); err == nil {
				moves++
			}
		case n < 30 && r != nil:
			err := v.withdraw(r.epoch)
			if what = fmt.Sprintf("withdraw %s: %v", v.id(r.epoch), err); err == nil {
				answers++
				ended(r)
			}
		case n < 40 && r != nil:
			// Half of them for one that is open on a host that is dropped already, which comes back
			// just then. By chance alone that is too rare.
			back := false
			if rnd.IntN(2) == 0 {
				part := in()
				for _, id := range slices.Sorted(maps.Keys(runs)) {
					if o := runs[id]; !part["c."+o.host] && w.hosts[o.host].port[id] == "open" && (!back || !o.over) {
						v, r, back = o.v, o, true
					}
				}
			}
			if back {
				a = w.hosts[r.host]
				if a.silent = false; rnd.IntN(2) == 0 {
					a.close()
				}
				a.apply()
				a.say()
			}
			err := v.fence(r.epoch)
			if back {
				_, _ = w.b.ReconcileHost(t.Context(), "c."+r.host)
			}
			if what = fmt.Sprintf("fence %s: %v", v.id(r.epoch), err); err == nil {
				answers++
				for _, o := range runs {
					if o.v.name == v.name && o.epoch <= r.epoch {
						ended(o)
					}
				}
			}
		case n < 44:
			a.silent = !a.silent
			what = fmt.Sprintf("%s silent: %v", h, a.silent)
		case n < 46:
			a.stuck = !a.stuck && rnd.IntN(2) == 0
			what = fmt.Sprintf("%s stuck: %v", h, a.stuck)
		case n < 50:
			d := time.Duration(rnd.IntN(8)) * time.Second
			w.clock.Step(d)
			what = fmt.Sprintf("%s passes", d)
		case n < 54:
			a.close()
			what = h + " closes"
		case n < 58:
			a.apply()
			what = h + " applies"
		case n < 62:
			a.say()
			what = h + " says"
		case n < 82:
			// Most of the time a host works, and does all, or leaves a step for later.
			for range 2 + rnd.IntN(3) {
				_, _ = w.b.ReconcileHost(t.Context(), "c."+h)
				for _, step := range []func(){a.close, a.apply, a.say} {
					if rnd.IntN(4) > 0 {
						step()
					}
				}
			}
			what = h + " works"
		case n < 92:
			_, err := w.b.ReconcileHost(t.Context(), "c."+h)
			what = fmt.Sprintf("reconcile %s: %v", h, err)
		case n < 95:
			what = fmt.Sprintf("reconcile %s: %v", v.name, w.b.ReconcileInterface(t.Context(), v.name+".eth0"))
		case n < 97:
			lead()
			what = "another leader"
		case n < 99:
			what = fmt.Sprintf("%s is deleted: %v", h, again(h))
		default:
			// A restore. The cells still know what they ended, and repeat only the Commits of the others:
			// before the hosts get anything, or later.
			on = false
			w.restored()
			for _, v := range vms {
				must(t, v.right(1))
			}
			lead()
			restores++
			for _, id := range slices.Sorted(maps.Keys(runs)) {
				if r := runs[id]; !r.over && rnd.IntN(3) > 0 {
					_ = r.v.commit(r.epoch, r.host, active)
				}
			}
			w.serve()
			what, on = "a restore", true
		}
		if what != "" {
			log = append(log, fmt.Sprintf("%d %s", i, what))
		}
		check()
		for name, part := range in() {
			if dropped[name] == part {
				if dropped[name] = !part; !part {
					drops++
					continue
				}
				for id, r := range runs { // BackUpToDate
					if q := strings.TrimPrefix(name, "c."); r.over && r.host != q && w.hosts[q].in["c."+r.host] && w.hosts[r.host].port[id] == "open" {
						fail("BackUpToDate: %s is back, and takes packets of %s", name, id)
					}
				}
			}
		}
	}
	t.Logf("%d commits, %d moves, %d ends, %d drops, %d times an interface passed on, %d restores", commits, moves, answers, drops, passed, restores)
	if little() {
		t.Error("too little happened for this run to say anything")
	}

	// Nothing waits for ever: FenceEnds, HostComesBack, NewHostGetsIn, and the records are empty.
	on = false
	for h, a := range w.hosts {
		if a.state().Name == "" { // its deletion got no answer, so the controller does it again
			must(t, again(h))
		}
		w.hosts[h].silent, w.hosts[h].stuck = false, false
	}
	for _, v := range vms {
		_ = v.fence(next[v.name])
	}
	for range 4 {
		w.settle()
		w.clock.Step(time.Second)
		check()
	}
	for _, v := range vms {
		must(t, v.fence(next[v.name]))
		must(t, w.b.ReconcileInterface(t.Context(), v.name+".eth0"))
	}
	for _, v := range vms {
		if e := w.record(v.name); len(e.runs) > 0 {
			fail("%s still has %v", v.name, e.runs)
		}
		if ep := (&dataplanev1alpha1.Endpoint{}); w.c.Get(t.Context(), client.ObjectKey{Name: v.nic}, ep) == nil {
			fail("the Endpoint stays: %+v", ep.Spec)
		}
	}
	for h, part := range in() {
		if hs := w.hosts[strings.TrimPrefix(h, "c.")].state(); !part || len(hs.Spec.Close) > 0 {
			fail("%s takes part: %v, and has to close %v", h, part, hs.Spec.Close)
		}
	}
	for id, r := range runs {
		if w.hosts[r.host].port[id] == "open" {
			fail("%s has an open port", id)
		}
	}
	all := &recordv1alpha1.InterfaceRecordList{}
	must(t, w.c.List(t.Context(), all))
	if i := slices.IndexFunc(all.Items, func(o recordv1alpha1.InterfaceRecord) bool { return len(o.Spec.Subject.Raw) > 1000 }); i >= 0 {
		fail("a record has %d bytes: %s", len(all.Items[i].Spec.Subject.Raw), all.Items[i].Spec.Subject.Raw)
	}
}
