// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	runtimev1alpha1 "github.com/ectobase/ectobase/api/runtime/v1alpha1"

	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
)

// blocked is how soon a lost object that cannot be made again is tried once more.
const blocked = time.Minute

// makeAgain makes the objects again that a VM uses and that are not there: a restore lost them, as
// their finalizer keeps them otherwise. All of it is in the context of its grant in central. They
// come in the order in which they name each other, and each only below the one with the right ID,
// so that two networks are never mixed.
//
// An interface gets the groups that it had when the VM got it. Their rules are not in the context: a group that is lost
// as well allows nothing, and the interface says so.
//
// None of it is ephemeral, also what the controller had made: a user may have chosen since to keep
// it. It is left when the VM goes, and the user can delete it.
//
// It is a comparison like any other, and not a step of the restore: whatever fails, fails for the
// VMs of one object, which keep their network.
func (n *network) makeAgain(ctx context.Context, key client.ObjectKey) (time.Duration, error) {
	g := n.grants.get(key)
	if g == nil || g.network == nil || g.leaving {
		return 0, nil
	}
	c := g.network
	in := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: c.Namespace, Name: name, Annotations: map[string]string{ovnv1alpha1.AnnotationMadeAgain: time.Now().UTC().Format(time.RFC3339)}}
	}
	type lost struct {
		o  client.Object
		is func() (has, want string)
	}
	v := &ovnv1alpha1.VPC{ObjectMeta: in(c.VPC.Name)}
	s := &ovnv1alpha1.Subnet{ObjectMeta: in(c.Subnet.Name), Spec: ovnv1alpha1.SubnetSpec{VPCRef: ovnv1alpha1.LocalReference{Name: c.VPC.Name}, IPv4: c.Subnet.IPv4, IPv6: c.Subnet.IPv6}}
	subnet := ovnv1alpha1.LocalReference{Name: c.Subnet.Name}
	i := &ovnv1alpha1.NetworkInterface{ObjectMeta: in(c.Interface.Name), Spec: ovnv1alpha1.NetworkInterfaceSpec{SubnetRef: subnet, SecurityGroups: c.Groups}}
	id := func(has *types.UID, want types.UID) func() (string, string) {
		return func() (string, string) { return string(*has), string(want) }
	}
	all := []lost{{v, id(&v.Status.ID, c.VPC.UID)}, {s, id(&s.Status.ID, c.Subnet.UID)}}
	for _, x := range c.Addresses {
		a := &ovnv1alpha1.IPAddress{ObjectMeta: in(x.Name), Spec: ovnv1alpha1.IPAddressSpec{SubnetRef: subnet, Address: x.Address}}
		all = append(all, lost{a, func() (string, string) { return a.Status.Address, x.Address }})
		i.Spec.Addresses = append(i.Spec.Addresses, x.Name)
	}
	all = append(all, lost{i, id(&i.Status.ID, c.Interface.UID)})
	for _, l := range all {
		made := l.o.DeepCopyObject().(client.Object)
		err := n.c.Get(ctx, client.ObjectKeyFromObject(l.o), l.o)
		if apierrors.IsNotFound(err) {
			err = n.live.Get(ctx, client.ObjectKeyFromObject(l.o), l.o)
		}
		if apierrors.IsNotFound(err) {
			// The grant is read after it was seen that the object is not there. Its finalizer goes
			// only after the last grant, so a grant that is there now says that nobody deleted it.
			if there, err := n.grantThere(ctx, g); err != nil || !there {
				return 0, err
			}
			if err := n.c.Create(ctx, made); apierrors.IsAlreadyExists(err) {
				return look, nil // another VM has it too
			} else if err != nil {
				n.log.Error("a lost object that a VM uses cannot be made again; the VM keeps its network", "object", fmt.Sprintf("%T", made), "namespace", c.Namespace, "name", made.GetName(), "machine", g.user.Name, "error", err)
				return blocked, nil
			}
			n.log.Warn("made again what a restore lost and a VM uses", "object", fmt.Sprintf("%T", made), "namespace", c.Namespace, "name", made.GetName(), "machine", g.user.Name)
			return look, nil
		} else if err != nil {
			return 0, err
		}
		switch has, want := l.is(); has {
		case want:
			if gone(l.o) && (l.o == v || l.o == s) {
				return 0, nil // nothing new joins it; it goes with its last VM, and what is below with it
			}
		case "":
			return again, nil // its controller gives it the ID, or says in Ready why not
		default:
			n.log.Warn("a restore lost an object that a VM uses, and another one has its name (condition NameTaken)", "object", fmt.Sprintf("%T", l.o), "namespace", c.Namespace, "name", l.o.GetName(), "machine", g.user.Name, "lost", want)
			return blocked, nil
		}
	}
	return 0, nil
}

func (n *network) grantThere(ctx context.Context, g *grant) (bool, error) {
	na, there, err := get(ctx, n.central, g.Namespace, g.Name, &runtimev1alpha1.NetworkAttachment{})
	return there && na.UID == g.uid && !gone(na), err
}
