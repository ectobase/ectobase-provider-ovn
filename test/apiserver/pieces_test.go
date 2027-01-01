// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package apiserver_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// fakeNAT is a nat.Translator without a kernel.
type fakeNAT struct {
	mu    sync.Mutex
	want  nat.State
	fails error
	busy  int // how many ports each needs for one destination
}

func (f *fakeNAT) Host(context.Context) (nat.Host, error) {
	return nat.Host{Forwards6: true, ByPort: true}, nil
}

func (f *fakeNAT) Found(context.Context) ([]nat.Block, bool, error) { return nil, false, nil }

func (f *fakeNAT) Apply(_ context.Context, want nat.State) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fails == nil {
		f.want = want
	}
	return f.fails
}

func (f *fakeNAT) Busy(context.Context) (all []nat.From, err error) {
	for _, m := range f.state().Mappings {
		all = append(all, m.From())
	}
	return all, nil
}

func (f *fakeNAT) Use(context.Context, []nat.From) (nat.Use, error) {
	u := nat.Use{Most: map[nat.From]int{}, Open: map[nat.Block]int{}, Full: map[nat.Block]int{}}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.want.Mappings {
		u.Most[m.From()] = f.busy
	}
	return u, nil
}

func (f *fakeNAT) Remove(ctx context.Context) error { return f.Apply(ctx, nat.State{}) }

func (f *fakeNAT) state() nat.State {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.want
}

func (f *fakeNAT) set(fails error, busy int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fails, f.busy = fails, busy
}

// A host goes by its HostPorts, says there what is closed and who needs more, and is up to no version while it has none, or has not closed what it
// has to.
func TestNodeFollowsPorts(t *testing.T) {
	c := env.controller(t)
	v := vpcState("np", 1000650)
	v.Spec.NAT = dataplanev1alpha1.NATDedicated
	create(t, v)
	a := newAgent(t, "a.np", "np")
	ways := &fakeNAT{}
	a.kill()
	a.cfg.NAT, a.cfg.Translator = nat.DefaultConfig, ways // as without --nat-interface
	r := &reads{WithWatch: a.cfg.API, kind: fmt.Sprintf("%T", &dataplanev1alpha1.EndpointList{})}
	a.cfg.API = r
	// The HostPorts is not there at first.
	ports := &dataplanev1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: a.name}}
	if err := c.Delete(t.Context(), ports); err != nil {
		t.Fatal(err)
	}
	a.tell(func(hs *dataplanev1alpha1.HostState) {})
	hs := a.says("something", func(dataplanev1alpha1.HostState) bool { return true })
	hs.Status = dataplanev1alpha1.HostStateStatus{}
	if err := c.Status().Update(t.Context(), &hs); err != nil {
		t.Fatal(err)
	}
	a.start()
	if err := a.attach("np-1", "np", 1000650); err != nil {
		t.Fatal(err)
	}
	e := placed("np-one", "np", "10.0.1.5", "a.np", "np-1")
	create(t, e)
	poll(t, "the port opens without a HostPorts", func() error {
		if !a.ovn.wasOpen("np-1") {
			return errors.New("it did not")
		}
		return nil
	})
	time.Sleep(time.Second)
	if hs := a.says("that it is ready", ready); hs.Status.Applied != nil {
		t.Errorf("without a HostPorts it is up to %+v", hs.Status.Applied)
	}

	piece := func(first int32, giving int64, state dataplanev1alpha1.PieceState) dataplanev1alpha1.HostPiece {
		return dataplanev1alpha1.HostPiece{Address: "198.51.100.1", First: first, Ports: 64, Giving: giving, Endpoint: "np-one", State: state}
	}
	tell := func(all ...dataplanev1alpha1.HostPiece) string {
		t.Helper()
		change(t, ports, func(p *dataplanev1alpha1.HostPorts) { p.Spec.Pieces = all })
		return ports.ResourceVersion
	}
	translated := func(all ...uint16) {
		t.Helper()
		poll(t, fmt.Sprintf("%v are translated", all), func() error {
			var has []uint16
			for _, m := range ways.state().Mappings {
				has = append(has, m.First)
			}
			if slices.Sort(has); !slices.Equal(has, all) {
				return fmt.Errorf("these are: %v", has)
			}
			return nil
		})
	}
	status := func(what string, right func(dataplanev1alpha1.HostPortsStatus) bool) {
		t.Helper()
		poll(t, "the HostPorts says "+what, func() error {
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(ports), ports); err != nil {
				return err
			}
			if !right(ports.Status) {
				return fmt.Errorf("it says %+v", ports.Status)
			}
			return nil
		})
	}
	// Who comes late has nothing of before: a host is told of its HostPorts before it has a VM.
	told := &dataplanev1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: a.name}}
	create(t, told)
	a.applies(told.ResourceVersion) // which takes a minute, and now and then more
	tell(piece(1024, 1, dataplanev1alpha1.PieceOpen), piece(2048, 2, dataplanev1alpha1.PieceOpen))
	translated(1024, 2048)
	// At once, and not with the version, which comes up to a minute later.
	inEffect := func(hs dataplanev1alpha1.HostState) bool { return hs.Status.Ports == ports.Generation }
	a.says("that they are in effect", inEffect)
	// The interfaces of a VPC that it did not read yet may have some of them. It mostly reads one in less than 0.1 seconds, so the answer is held up here.
	held := make(chan struct{})
	r.hold(held)
	a.tell(func(hs *dataplanev1alpha1.HostState) { hs.Spec.VPCs = []types.UID{"np", "np-late"} })
	a.says("nothing of them", func(hs dataplanev1alpha1.HostState) bool { return hs.Status.Ports == 0 })
	r.hold(nil)
	close(held)
	a.says("that they are in effect again", inEffect)
	a.tell(func(hs *dataplanev1alpha1.HostState) { hs.Spec.VPCs = []types.UID{"np"} })

	tell(piece(1024, 1, dataplanev1alpha1.PieceClosing), piece(2048, 2, dataplanev1alpha1.PieceOpen))
	translated(2048)
	gone := []dataplanev1alpha1.ClosedPiece{{Address: "198.51.100.1", First: 1024, Giving: 1}}
	status("that it is closed", func(s dataplanev1alpha1.HostPortsStatus) bool { return slices.Equal(s.Closed, gone) })
	// Its own word of that changes nothing for it, and it does not say it again and again.
	version := ports.ResourceVersion
	time.Sleep(3 * a.cfg.Renew)
	status("nothing else", func(s dataplanev1alpha1.HostPortsStatus) bool { return ports.ResourceVersion == version })
	tell(piece(2048, 2, dataplanev1alpha1.PieceOpen))
	status("nothing more of it", func(s dataplanev1alpha1.HostPortsStatus) bool { return len(s.Closed) == 0 })

	ways.set(nil, 32)
	status("that it needs more", func(s dataplanev1alpha1.HostPortsStatus) bool {
		return slices.Equal(s.Needs, []dataplanev1alpha1.PortsNeed{{Endpoint: "np-one", Family: "IPv4", Has: 64}})
	})
	tell(piece(2048, 2, dataplanev1alpha1.PieceOpen), piece(4096, 3, dataplanev1alpha1.PieceOpen))
	status("that it has enough", func(s dataplanev1alpha1.HostPortsStatus) bool { return len(s.Needs) == 0 })

	// What cannot be closed keeps it from being up to date, and not from being ready.
	ways.set(errors.New("the kernel is ill"), 0)
	late := tell(piece(2048, 2, dataplanev1alpha1.PieceOpen))
	time.Sleep(2 * time.Second)
	if hs := a.says("that it is ready", ready); hs.Status.Applied == nil || !older(t, hs.Status.Applied.ResourceVersion, late) {
		t.Errorf("a piece is open that the provider took, and the host is up to %+v, which is not before %s", hs.Status.Applied, late)
	} else if inEffect(hs) {
		t.Error("a piece is open that the provider took, and the host says that it is not")
	}
	ways.set(nil, 0)
	a.applies(late)
	translated(2048)

	// Another HostPorts begins anew: what was said of the last one is said again if it is still so.
	tell(piece(2048, 2, dataplanev1alpha1.PieceClosing))
	status("that the other one is closed", func(s dataplanev1alpha1.HostPortsStatus) bool { return len(s.Closed) == 1 })
	if err := c.Delete(t.Context(), ports); err != nil {
		t.Fatal(err)
	}
	ports = &dataplanev1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: a.name}, Spec: dataplanev1alpha1.HostPortsSpec{Pieces: []dataplanev1alpha1.HostPiece{piece(2048, 2, dataplanev1alpha1.PieceOpen)}}}
	create(t, ports)
	status("it to the new one", func(s dataplanev1alpha1.HostPortsStatus) bool { return len(s.Closed) == 1 })
	translated()
}

func older(t *testing.T, a, b string) bool {
	t.Helper()
	n, err := resourceversion.CompareResourceVersion(a, b)
	if err != nil {
		t.Fatal(err)
	}
	return n < 0
}
