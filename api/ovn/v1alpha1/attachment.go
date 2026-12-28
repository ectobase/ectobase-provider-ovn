// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"bytes"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ValidateAttachment checks what an interface of a Machine says in attachment: the group and
// kind of ref, and parameters. The Machine's API knows neither, so a mistake shows in the
// Machine's status. All that there is to say about an interface has a field in
// NetworkInterface, so parameters stay empty.
func ValidateAttachment(group, kind string, parameters []byte) error {
	if group != GroupName || (kind != KindNetworkInterface && kind != KindSubnet) {
		return fmt.Errorf("attachment.ref is a %s of %q: it has to be a %s or a %s of %q", kind, group, KindNetworkInterface, KindSubnet, GroupName)
	}
	switch string(bytes.TrimSpace(parameters)) {
	case "", "null", "{}":
		return nil
	}
	return fmt.Errorf("attachment.parameters has to be empty: make a %s with what you need, and name it in attachment.ref", KindNetworkInterface)
}

// NewInterface is the NetworkInterface for a Machine that names a Subnet. Its name is made of
// the UID of the Machine and the name of the interface: nobody has the same by chance, and a
// controller that starts again finds the one that it made.
func NewInterface(namespace, subnet string, user InterfaceUser) *NetworkInterface {
	return &NetworkInterface{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: string(user.UID) + "." + user.Interface},
		Spec:       NetworkInterfaceSpec{SubnetRef: LocalReference{Name: subnet}, Ephemeral: true},
	}
}

// IsFor says whether o, found under the name of NewInterface, is that one. If somebody else
// made another one with that name, it is not taken over: the Machine waits, and its status
// says so.
func (o *NetworkInterface) IsFor(subnet string, user InterfaceUser) bool {
	if o.Spec.SubnetRef.Name != subnet {
		return false
	}
	if u := o.Status.UsedBy; u != nil {
		return *u == user
	}
	return o.Spec.Ephemeral && len(o.Spec.Addresses) == 0
}
