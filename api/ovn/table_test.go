// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"go.opendefense.cloud/kit/apiserver/rest"
)

func TestTable(t *testing.T) {
	meta := metav1.ObjectMeta{Name: "web", CreationTimestamp: metav1.NewTime(time.Now().Add(-2 * time.Hour))}
	ready := []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ready"}}
	full := []metav1.Condition{{Type: "Other", Status: metav1.ConditionTrue}, {Type: "Ready", Status: metav1.ConditionFalse, Reason: "SubnetFull"}}
	for _, c := range []struct {
		obj           rest.TableConverter
		columns, want string
	}{
		{&VPC{ObjectMeta: meta, Status: VPCStatus{Conditions: ready}}, "Name Ready Reason Age", "web|True||120m"},
		{&VPC{ObjectMeta: meta}, "Name Ready Reason Age", "web|Unknown||120m"},
		{&Subnet{ObjectMeta: meta, Spec: SubnetSpec{VPCRef: LocalReference{Name: "shop"}, IPv4: "10.0.1.0/24"}, Status: SubnetStatus{Conditions: ready}},
			"Name VPC IPv4 IPv6 Ready Reason Age", "web|shop|10.0.1.0/24||True||120m"},
		{&IPAddress{ObjectMeta: meta, Spec: IPAddressSpec{SubnetRef: LocalReference{Name: "web"}}, Status: IPAddressStatus{
			Address: "10.0.1.5", UsedBy: &AddressUser{Kind: "NetworkInterface", Name: "web-1"}, Conditions: ready}},
			"Name Address Subnet Pool Used by Ready Reason Age", "web|10.0.1.5|web||NetworkInterface/web-1|True||120m"},
		{&IPAddress{ObjectMeta: meta, Spec: IPAddressSpec{PoolRef: LocalReference{Name: "internet"}}, Status: IPAddressStatus{Address: "198.51.100.7", Conditions: ready}},
			"Name Address Subnet Pool Used by Ready Reason Age", "web|198.51.100.7||internet||True||120m"},
		{&AddressPool{ObjectMeta: meta, Spec: AddressPoolSpec{Ranges: []string{"198.51.100.0/24", "2001:db8:a::/64"}},
			Status: AddressPoolStatus{IPv4: &AddressPoolUsage{InUse: 7, Total: "256"}, IPv6: &AddressPoolUsage{Total: "18446744073709551616"}, Conditions: ready}},
			"Name Ranges IPv4 IPv6 Ready Reason Age", "web|198.51.100.0/24,2001:db8:a::/64|7/256|0/18446744073709551616|True||120m"},
		{&NetworkInterface{ObjectMeta: meta, Spec: NetworkInterfaceSpec{SubnetRef: LocalReference{Name: "web"}}, Status: NetworkInterfaceStatus{
			Addresses: []string{"10.0.1.5", "fd00::5"}, UsedBy: &InterfaceUser{Kind: "Machine", Name: "web-1"}, Conditions: full}},
			"Name Addresses Subnet Used by Ready Reason Age", "web|10.0.1.5,fd00::5|web|Machine/web-1|False|SubnetFull|120m"},
		{&SecurityGroup{ObjectMeta: meta, Spec: SecurityGroupSpec{VPCRef: LocalReference{Name: "shop"}}, Status: SecurityGroupStatus{Conditions: ready}}, "Name VPC Ready Reason Age", "web|shop|True||120m"},
		{&NATGateway{ObjectMeta: meta, Spec: NATGatewaySpec{VPCRef: LocalReference{Name: "shop"}, Type: NATGatewayShared}, Status: NATGatewayStatus{Conditions: ready}}, "Name VPC Type Addresses Ready Reason Age", "web|shop|Shared||True||120m"},
		{&NATGateway{ObjectMeta: meta, Spec: NATGatewaySpec{VPCRef: LocalReference{Name: "shop"}, Type: NATGatewayDedicated, Addresses: []string{"out-1", "out-2"}}}, "Name VPC Type Addresses Ready Reason Age", "web|shop|Dedicated|out-1,out-2|Unknown||120m"},
		{&Forwarder{ObjectMeta: meta, Spec: ForwarderSpec{Address: "192.0.2.1"}, Status: ForwarderStatus{Conditions: ready}}, "Name Address Host Ready Reason Age", "web|192.0.2.1||True||120m"},
		{&Forwarder{ObjectMeta: meta, Spec: ForwarderSpec{Host: "cell-1.a"}}, "Name Address Host Ready Reason Age", "web||cell-1.a|Unknown||120m"},
		{&LoadBalancer{ObjectMeta: meta, Spec: LoadBalancerSpec{Ports: []LoadBalancerPort{{Protocol: "TCP", Port: 443}, {Protocol: "UDP", Port: 53}}},
			Status: LoadBalancerStatus{Addresses: []string{"10.0.1.5"}, Targets: 3, Unhealthy: []string{"web-2"}, Conditions: ready}},
			"Name Addresses Ports Healthy Ready Reason Age", "web|10.0.1.5|443/TCP,53/UDP|2/3|True||120m"},
	} {
		table, err := c.obj.ConvertToTable(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var columns, cells []string
		for _, d := range table.ColumnDefinitions {
			columns = append(columns, d.Name)
			if d.Description == "" {
				t.Errorf("%s has no description", d.Name)
			}
		}
		for _, cell := range table.Rows[0].Cells {
			cells = append(cells, fmt.Sprint(cell))
		}
		if got := strings.Join(columns, " "); got != c.columns {
			t.Errorf("columns %q, want %q", got, c.columns)
		}
		if got := strings.Join(cells, "|"); got != c.want {
			t.Errorf("%T: %q, want %q", c.obj, got, c.want)
		}
		if any(table.Rows[0].Object.Object) != any(c.obj) {
			t.Errorf("%T: the row has no object", c.obj)
		}
	}
}
