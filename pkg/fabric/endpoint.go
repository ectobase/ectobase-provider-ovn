// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
)

// errInUse is the answer to who wants a network interface that another VM may still have on
// the network.
var errInUse = errors.New("the network interface is still in use by another VM")

// endpoint reads an Endpoint from the store; nil if there is none.
func (b *Backend) endpoint(ctx context.Context, nic types.UID) (*dataplanev1alpha1.Endpoint, error) {
	ep := &dataplanev1alpha1.Endpoint{}
	err := b.cfg.Live.Get(ctx, client.ObjectKey{Name: string(nic)}, ep)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return ep, err
}

// take makes name the holder of a network interface (HandOver in the model). Between two
// Machines the epochs say nothing, so this one write on the version read decides, once every
// run of the holder before is away. The Endpoint is read before the runs of its holder: a run
// that gets a place meanwhile changes it, and then the write fails. network is only needed for
// one without an Endpoint.
func (b *Backend) take(ctx context.Context, name string, nic types.UID, network *ovncontext.Context) error {
	var err error
	for range writes {
		var ep *dataplanev1alpha1.Endpoint
		if ep, err = b.endpoint(ctx, nic); err != nil {
			return err
		}
		switch {
		case ep == nil && network == nil:
			return fmt.Errorf("network interface %s has no Endpoint", nic)
		case ep == nil:
			groups := network.Groups
			if b.cfg.Groups != nil {
				if groups, err = b.cfg.Groups(ctx, *network); err != nil {
					return err
				}
			}
			err = b.cfg.Client.Create(ctx, &dataplanev1alpha1.Endpoint{ObjectMeta: metav1.ObjectMeta{Name: string(nic)}, Spec: dataplanev1alpha1.EndpointSpec{
				VPC: network.VPC.UID, Subnet: network.Subnet.UID, Number: network.Interface.Number, Addresses: network.IPs(), Groups: groups, Holder: name}})
		case ep.Spec.Holder == name:
			return nil
		default:
			if err := b.letGo(ctx, ep.Spec.Holder, nic); err != nil {
				return err
			}
			if ep.Spec.Place != nil {
				ep.Spec.Place = nil // of a run that is over; the holder goes with the next write
			} else {
				ep.Spec.Holder = name
			}
			err = b.cfg.Client.Update(ctx, ep)
			if err == nil && ep.Spec.Holder != name {
				continue
			}
		}
		if err == nil || !apierrors.IsConflict(err) && !apierrors.IsAlreadyExists(err) && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return errors.Join(errors.New("the Endpoint kept changing"), err)
}

// letGo is errInUse while a run of holder may have nic on the network.
func (b *Backend) letGo(ctx context.Context, holder string, nic types.UID) error {
	e, err := b.read(ctx, holder)
	if err != nil {
		return err
	}
	for _, r := range e.runs {
		if r.NetworkInterface != nic || r.State == recordv1alpha1.RunTarget {
			continue // the port of a target is closed, and it needs the holder again to be placed
		}
		away, err := false, error(nil)
		if r.State == recordv1alpha1.RunClosing {
			away, err = b.away(ctx, r)
		}
		if err != nil {
			return err
		}
		if !away {
			return fmt.Errorf("%w: run %s of %s on host %s", errInUse, r.Attachment, holder, r.Host)
		}
	}
	return nil
}

// tend makes the Endpoint of nic what the record of its holder name says: the place of the run
// that is placed, or none. It goes with the last run. Runs that are done count as gone already.
//
// A place that is written late, by who read the record before a Fence, does no harm: the order
// to close is there until the run is gone from the record, the event of that write brings tend
// here again, and before the run goes the Endpoint was written or deleted, so that a write on a
// version from before fails.
func (b *Backend) tend(ctx context.Context, name string, nic types.UID, network *ovncontext.Context, done ...string) error {
	var err error
	for range writes {
		var ep *dataplanev1alpha1.Endpoint
		if ep, err = b.endpoint(ctx, nic); err != nil {
			return err
		}
		e, err2 := b.read(ctx, name)
		if err2 != nil {
			return err2
		}
		used, place := e.uses(nic, done...)
		switch {
		case ep == nil && !used, ep != nil && ep.Spec.Holder != name && place == nil:
			return nil
		case ep == nil && place == nil && network == nil:
			return nil // the next Commit makes it again
		case ep == nil, ep.Spec.Holder != name:
			if err := b.take(ctx, name, nic, network); err != nil {
				return err
			}
			continue
		case !used:
			uid, version := ep.UID, ep.ResourceVersion
			err = b.cfg.Client.Delete(ctx, ep, client.Preconditions{UID: &uid, ResourceVersion: &version})
		case reflect.DeepEqual(ep.Spec.Place, place):
			return nil
		default:
			ep.Spec.Place = place
			err = b.cfg.Client.Update(ctx, ep)
		}
		if err == nil || !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return errors.Join(errors.New("the Endpoint kept changing"), err)
}

// ReconcileInterface finishes what a call left half done: the Endpoints of a Machine's
// interface are what its record says.
func (b *Backend) ReconcileInterface(ctx context.Context, name string) error {
	if err := b.leading(); err != nil {
		return err
	}
	e, err := b.read(ctx, name)
	b.mu.Lock()
	if delete(b.unreadable, name); errors.Is(err, errUndecodable) {
		b.unreadable[name] = true
	}
	b.mu.Unlock()
	if err != nil {
		return err
	}
	nics := sets.New[types.UID]()
	for _, r := range e.runs {
		nics.Insert(r.NetworkInterface)
	}
	eps := &dataplanev1alpha1.EndpointList{}
	if err := b.cfg.Client.List(ctx, eps, client.MatchingFields{byHolder: name}); err != nil {
		return err
	}
	for _, ep := range eps.Items {
		nics.Insert(types.UID(ep.Name))
	}
	var errs []error
	for nic := range nics {
		if err := b.tend(ctx, name, nic, nil); err != nil && !errors.Is(err, errInUse) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
