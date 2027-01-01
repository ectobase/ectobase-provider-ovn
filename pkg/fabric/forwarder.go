// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

// SetForwarder makes the TunnelHost at name that of a forwarder. address is that of a machine that is no host, and then name is that of
// the Forwarder. A host has its TunnelHost already, and is a forwarder too from then on. False: that host has none yet.
//
// leads says whether this process still leads: else its Forwarder may be one that was deleted and made anew somewhere else. It is asked after the
// TunnelHost was read, and the write is on that version, so what the next leader writes stays.
func (b *Backend) SetForwarder(ctx context.Context, name, forwarder, address string, number, mtu int32, leads func(context.Context) error) (there bool, err error) {
	b.addresses.Lock()
	defer b.addresses.Unlock()
	th := &dataplanev1alpha1.TunnelHost{}
	err = b.cfg.Live.Get(ctx, client.ObjectKey{Name: name}, th)
	missing := apierrors.IsNotFound(err)
	switch {
	case err != nil && !missing:
		return false, err
	case missing && address == "":
		return false, nil
	}
	if err := leads(ctx); err != nil {
		return !missing, err
	}
	switch {
	case missing:
		if err := b.addressFree(ctx, name, address); err != nil {
			return false, err
		}
		return true, b.cfg.Client.Create(ctx, &dataplanev1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: dataplanev1alpha1.TunnelHostSpec{Address: address, Forwarder: forwarder, ForwarderNumber: number, ForwarderMTU: mtu}})
	case th.Spec.Forwarder != "" && th.Spec.Forwarder != forwarder:
		return true, fmt.Errorf("%s is the forwarder %s already, and cannot be %s too", name, th.Spec.Forwarder, forwarder)
	}
	was := th.Spec.DeepCopy()
	th.Spec.Forwarder, th.Spec.ForwarderNumber, th.Spec.ForwarderMTU = forwarder, number, mtu
	if address != "" && address != th.Spec.Address {
		if err := b.addressFree(ctx, name, address); err != nil {
			return true, err
		}
		th.Spec.Address = address
	}
	if was.Address == th.Spec.Address && was.Forwarder == forwarder && was.ForwarderNumber == number && was.ForwarderMTU == mtu {
		return true, nil
	}
	return true, b.cfg.Client.Update(ctx, th)
}

// EndForwarder takes a forwarder out: its TunnelHost goes, or that of a host is only a host again. leads is that of SetForwarder.
func (b *Backend) EndForwarder(ctx context.Context, name, forwarder string, leads func(context.Context) error) error {
	th := &dataplanev1alpha1.TunnelHost{}
	if err := b.cfg.Live.Get(ctx, client.ObjectKey{Name: name}, th); err != nil {
		return client.IgnoreNotFound(err)
	}
	if th.Spec.Forwarder != forwarder {
		return nil
	}
	if err := leads(ctx); err != nil {
		return err
	}
	if _, _, host := dataplane.SplitHostName(name); !host {
		return b.remove(ctx, th)
	}
	th.Spec.Forwarder, th.Spec.ForwarderNumber, th.Spec.ForwarderMTU = "", 0, 0
	return b.cfg.Client.Update(ctx, th)
}
