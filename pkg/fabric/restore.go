// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"context"
	"reflect"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase/eri/eristatus"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
)

// Restore puts on record who has a right to a Machine's interface after a restore, by what central
// says (Restore in the model). valid are the delegations, the first one as active and each other as
// prepared beside it. Without one, the record says that nobody has a right to it (nobodys).
//
// No run is on record then, and no host takes part. So the runs come back only with their Commits,
// and nobody has to know of those that are over. A record that is there already is from the same
// restore, and stays: a call may have changed it since.
//
// What is wrong with the delegations is logged, and holds nobody else.
func (b *Backend) Restore(ctx context.Context, machine, iface string, valid []*corev1alpha1.Delegation) error {
	name := dataplane.HolderName(machine, iface)
	_, err := b.change(ctx, name, func(e *entry) error {
		if e.st != nil {
			return nil
		}
		nobody := &subject.SubjectState{Version: 1}
		if len(valid) == 0 {
			e.st = nobody
			return nil
		}
		rec, err := subject.LoadRecord(name, nobody)
		if err != nil {
			return status.Error(codes.Internal, err.Error())
		}
		for _, d := range valid {
			if err := rec.Delegate(d); err != nil {
				return err
			}
		}
		e.st = rec.State()
		return nil
	})
	if _, wrong := status.FromError(err); err != nil && wrong {
		b.cfg.Log.Error("after a restore an interface gets no network, by what central says of it", "interface", name, "error", err)
		return nil
	}
	return err
}

// nobodys reports whether a restore left it so that nobody has a right to the interface, and nobody
// got one since. The end of a run is an end then, as none is on the network, and the cell can clean
// up. NOT_DELEGATED would have it wait for a delegation that may never come.
func (e *entry) nobodys(err error) error {
	if eristatus.Reason(err) == eristatus.ReasonNotDelegated && e.st != nil && reflect.DeepEqual(*e.st, subject.SubjectState{Version: e.st.Version}) {
		return eristatus.DelegationEnded("after a restore nobody has a right to interface %s", e.name())
	}
	return err
}
