// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/duration"
)

// column is one of kubectl get, between the name and Ready.
type column struct{ name, description, value string }

// table is one object for kubectl get.
func table(obj runtime.Object, m *metav1.ObjectMeta, conditions []metav1.Condition, columns ...column) (*metav1.Table, error) {
	ready, reason := string(metav1.ConditionUnknown), ""
	if c := meta.FindStatusCondition(conditions, "Ready"); c != nil {
		if ready = string(c.Status); c.Status != metav1.ConditionTrue {
			reason = c.Reason
		}
	}
	age := "<unknown>"
	if !m.CreationTimestamp.IsZero() {
		age = duration.HumanDuration(time.Since(m.CreationTimestamp.Time))
	}
	columns = append(append([]column{{"Name", "The name of the object.", m.Name}}, columns...),
		column{"Ready", "Whether it can be used.", ready}, column{"Reason", "Why it is not ready.", reason},
		column{"Age", "The time since it was made.", age})
	t := &metav1.Table{Rows: []metav1.TableRow{{Object: runtime.RawExtension{Object: obj}}}}
	for i, c := range columns {
		d := metav1.TableColumnDefinition{Name: c.name, Type: "string", Description: c.description}
		if i == 0 {
			d.Format = "name"
		}
		t.ColumnDefinitions = append(t.ColumnDefinitions, d)
		t.Rows[0].Cells = append(t.Rows[0].Cells, c.value)
	}
	return t, nil
}

const usedBy = "Who has it. Nobody else gets it, and it stays so long if it is deleted."

// ConvertToTable is what kubectl get shows.
func (o *VPC) ConvertToTable(context.Context, runtime.Object) (*metav1.Table, error) {
	return table(o, &o.ObjectMeta, o.Status.Conditions)
}

// ConvertToTable is what kubectl get shows.
func (o *Subnet) ConvertToTable(context.Context, runtime.Object) (*metav1.Table, error) {
	return table(o, &o.ObjectMeta, o.Status.Conditions, column{"VPC", "The VPC that it is in.", o.Spec.VPCRef.Name},
		column{"IPv4", "Its range of IPv4 addresses.", o.Spec.IPv4}, column{"IPv6", "Its range of IPv6 addresses.", o.Spec.IPv6})
}

// ConvertToTable is what kubectl get shows.
func (o *IPAddress) ConvertToTable(context.Context, runtime.Object) (*metav1.Table, error) {
	user := ""
	if u := o.Status.UsedBy; u != nil {
		user = u.Kind + "/" + u.Name
	}
	return table(o, &o.ObjectMeta, o.Status.Conditions, column{"Address", "The address.", o.Status.Address},
		column{"Subnet", "The Subnet that it is of.", o.Spec.SubnetRef.Name}, column{"Pool", "Or the AddressPool.", o.Spec.PoolRef.Name}, column{"Used by", usedBy, user})
}

// ConvertToTable is what kubectl get shows.
func (o *NetworkInterface) ConvertToTable(context.Context, runtime.Object) (*metav1.Table, error) {
	user := ""
	if u := o.Status.UsedBy; u != nil {
		user = u.Kind + "/" + u.Name
	}
	return table(o, &o.ObjectMeta, o.Status.Conditions, column{"Addresses", "Its addresses.", strings.Join(o.Status.Addresses, ",")},
		column{"Subnet", "The Subnet that it is in.", o.Spec.SubnetRef.Name}, column{"Used by", usedBy, user})
}

// ConvertToTable is what kubectl get shows.
func (o *SecurityGroup) ConvertToTable(context.Context, runtime.Object) (*metav1.Table, error) {
	return table(o, &o.ObjectMeta, o.Status.Conditions, column{"VPC", "The VPC that it is of.", o.Spec.VPCRef.Name})
}

// ConvertToTable is what kubectl get shows.
func (o *NATGateway) ConvertToTable(context.Context, runtime.Object) (*metav1.Table, error) {
	return table(o, &o.ObjectMeta, o.Status.Conditions, column{"VPC", "The VPC that it is of.", o.Spec.VPCRef.Name}, column{"Type", "By which address its VMs get out.", string(o.Spec.Type)},
		column{"Addresses", "Its own public addresses, by name.", strings.Join(o.Spec.Addresses, ",")})
}

// ConvertToTable is what kubectl get shows.
func (o *Forwarder) ConvertToTable(context.Context, runtime.Object) (*metav1.Table, error) {
	return table(o, &o.ObjectMeta, o.Status.Conditions, column{"Address", "Where it gets the tunnels.", o.Spec.Address}, column{"Host", "Or the host that it is on.", o.Spec.Host})
}

// ConvertToTable is what kubectl get shows.
func (o *LoadBalancer) ConvertToTable(context.Context, runtime.Object) (*metav1.Table, error) {
	ports := make([]string, 0, len(o.Spec.Ports))
	for _, p := range o.Spec.Ports {
		ports = append(ports, fmt.Sprintf("%d/%s", p.Port, p.Protocol))
	}
	n := int(o.Status.Targets)
	return table(o, &o.ObjectMeta, o.Status.Conditions, column{"Addresses", "Its addresses.", strings.Join(o.Status.Addresses, ",")},
		column{"Ports", "The ports that it takes connections at.", strings.Join(ports, ",")},
		column{"Healthy", "How many of its targets passed every check.", fmt.Sprintf("%d/%d", n-len(o.Status.Unhealthy), n)})
}

// ConvertToTable is what kubectl get shows.
func (o *AddressPool) ConvertToTable(context.Context, runtime.Object) (*metav1.Table, error) {
	of := func(u *AddressPoolUsage) string {
		if u == nil {
			return ""
		}
		return fmt.Sprintf("%d/%s", u.InUse, u.Total)
	}
	const what = "How many of its %s addresses are in use, and how many there are."
	return table(o, &o.ObjectMeta, o.Status.Conditions, column{"Ranges", "Its ranges.", strings.Join(o.Spec.Ranges, ",")},
		column{"IPv4", fmt.Sprintf(what, IPv4), of(o.Status.IPv4)}, column{"IPv6", fmt.Sprintf(what, IPv6), of(o.Status.IPv6)})
}
