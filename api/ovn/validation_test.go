// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// wants fails unless errs is empty (want ""), or one of them has want in it.
func wants(t *testing.T, errs field.ErrorList, want string) {
	t.Helper()
	switch {
	case want == "" && len(errs) > 0:
		t.Errorf("refused: %v", errs)
	case want != "" && !strings.Contains(errs.ToAggregate().Error(), want):
		t.Errorf("want %q, got %v", want, errs)
	}
}

func TestDNSServers(t *testing.T) {
	for name, c := range map[string]struct {
		servers []string
		want    string
	}{
		"none":              {nil, ""},
		"both":              {[]string{"10.0.1.53", "fd00::53"}, ""},
		"public":            {[]string{"198.51.100.53", "2001:db8::53"}, ""},
		"through NAT64":     {[]string{"64:ff9b::808:808"}, ""},
		"as many as can be": {[]string{"10.0.1.1", "10.0.1.2", "10.0.1.3", "10.0.1.4", "10.0.1.5", "10.0.1.6", "10.0.1.7", "10.0.1.8"}, ""},
		"one more": {[]string{"10.0.1.1", "10.0.1.2", "10.0.1.3", "10.0.1.4", "fd00::1", "fd00::2", "fd00::3", "fd00::4", "fd00::5"},
			"spec.dnsServers: Too many: 9"},
		"twice":              {[]string{"10.0.1.53", "fd00::53", "10.0.1.53"}, "spec.dnsServers[2]: Duplicate"},
		"a name":             {[]string{"10.0.1.53", "dns.example.org"}, "spec.dnsServers[1]: Invalid"},
		"nothing":            {[]string{""}, "not an address"},
		"a range":            {[]string{"10.0.1.0/24"}, "not an address"},
		"with a port":        {[]string{"10.0.1.53:53"}, "not an address"},
		"not the shortest":   {[]string{"fd00:0::53"}, "did you mean fd00::53"},
		"IPv4 in IPv6":       {[]string{"::ffff:10.0.1.53"}, "not an address"},
		"any":                {[]string{"0.0.0.0"}, "no server can have"},
		"any IPv6":           {[]string{"::"}, "no server can have"},
		"the VM itself":      {[]string{"127.0.0.53"}, "no server can have"},
		"the VM itself, v6":  {[]string{"::1"}, "no server can have"},
		"link local":         {[]string{"169.254.169.254"}, "no server can have"},
		"link local, v6":     {[]string{"fe80::53"}, "no server can have"},
		"with its interface": {[]string{"fe80::53%eth0"}, "not an address"},
		"multicast":          {[]string{"224.0.0.251"}, "no server can have"},
		"multicast, v6":      {[]string{"ff02::fb"}, "no server can have"},
		"broadcast":          {[]string{"255.255.255.255"}, "no server can have"},
	} {
		t.Run(name, func(t *testing.T) {
			v := &VPC{Spec: VPCSpec{DNSServers: c.servers}}
			wants(t, v.Validate(context.Background()), c.want)
			wants(t, v.ValidateUpdate(context.Background(), &VPC{}), c.want)
			wants(t, (&VPC{}).ValidateUpdate(context.Background(), v), "")
		})
	}
	was := &VPC{Status: VPCStatus{ID: "a"}}
	wants(t, (&VPC{Status: VPCStatus{ID: "b"}}).ValidateUpdate(context.Background(), was), "status.id")
	now := was.DeepCopy()
	if now.SpecChanged(was) {
		t.Error("a new generation for nothing")
	}
	if now.Spec.DNSServers = []string{"10.0.1.53"}; !now.SpecChanged(was) {
		t.Error("no new generation")
	}
}

func TestSubnet(t *testing.T) {
	for name, c := range map[string]struct{ vpc, v4, v6, want string }{
		"IPv4":                    {"blue", "10.0.1.0/24", "", ""},
		"IPv6":                    {"blue", "", "fd12:3456:789a:1::/64", ""},
		"both":                    {"blue", "192.168.0.0/16", "fd00::/64", ""},
		"the smallest":            {"blue", "10.0.0.8/29", "", ""},
		"the largest":             {"blue", "10.0.0.0/8", "", ""},
		"an address of the world": {"blue", "203.0.113.0/24", "", ""},
		"no range":                {"blue", "", "", "spec: Required"},
		"no VPC":                  {"", "10.0.1.0/24", "", "spec.vpcRef.name: Required"},
		"a bad VPC":               {"Blue", "10.0.1.0/24", "", "spec.vpcRef.name"},
		"no prefix":               {"blue", "10.0.1.0", "", "spec.ipv4"},
		"not the first address":   {"blue", "10.0.1.5/24", "", "did you mean 10.0.1.0/24"},
		"too small":               {"blue", "10.0.1.0/30", "", "from /8 to /29"},
		"too large":               {"blue", "10.0.0.0/7", "", "from /8 to /29"},
		"IPv6 as IPv4":            {"blue", "fd00::/64", "", "not a range of IPv4"},
		"IPv4 as IPv6":            {"blue", "", "10.0.1.0/24", "not a range of IPv6"},
		"IPv4 in IPv6":            {"blue", "", "::ffff:10.0.1.0/120", "not a range of IPv6"},
		"loopback":                {"blue", "127.0.0.0/24", "", "cannot be used"},
		"link local":              {"blue", "169.254.0.0/16", "", "cannot be used"},
		"multicast":               {"blue", "224.0.0.0/8", "", "cannot be used"},
		"this network":            {"blue", "0.0.0.0/8", "", "cannot be used"},
		"class E":                 {"blue", "240.0.0.0/8", "", "cannot be used"},
		"public IPv6":             {"blue", "", "2001:db8::/64", "in fd00::/8"},
		"fc00":                    {"blue", "", "fc00::/64", "in fd00::/8"},
		"not a /64":               {"blue", "", "fd00::/48", "a /64"},
		"IPv6 not shortest":       {"blue", "", "fd00:0::/64", "did you mean fd00::/64"},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Subnet{Spec: SubnetSpec{VPCRef: LocalReference{Name: c.vpc}, IPv4: c.v4, IPv6: c.v6}}
			wants(t, s.Validate(context.Background()), c.want)
		})
	}
}

func TestSubnetNeverChanges(t *testing.T) {
	old := &Subnet{Spec: SubnetSpec{VPCRef: LocalReference{Name: "blue"}, IPv4: "10.0.1.0/24"}}
	for name, change := range map[string]func(*Subnet){
		"the VPC":  func(s *Subnet) { s.Spec.VPCRef.Name = "red" },
		"IPv4":     func(s *Subnet) { s.Spec.IPv4 = "10.0.2.0/24" },
		"new IPv6": func(s *Subnet) { s.Spec.IPv6 = "fd00::/64" },
	} {
		t.Run(name, func(t *testing.T) {
			s := old.DeepCopy()
			change(s)
			wants(t, s.ValidateUpdate(context.Background(), old), "immutable")
		})
	}
	s := old.DeepCopy()
	s.Labels = map[string]string{"a": "b"}
	s.Status.Conditions = []metav1.Condition{{Type: ConditionReady}}
	wants(t, s.ValidateUpdate(context.Background(), old), "")
}

func TestOverlap(t *testing.T) {
	for name, c := range map[string]struct {
		a, b SubnetSpec
		want bool
	}{
		"apart":            {SubnetSpec{IPv4: "10.0.1.0/24"}, SubnetSpec{IPv4: "10.0.2.0/24"}, false},
		"the same":         {SubnetSpec{IPv4: "10.0.1.0/24"}, SubnetSpec{IPv4: "10.0.1.0/24"}, true},
		"one in the other": {SubnetSpec{IPv4: "10.0.0.0/16"}, SubnetSpec{IPv4: "10.0.1.0/24"}, true},
		"IPv6 only":        {SubnetSpec{IPv4: "10.0.1.0/24", IPv6: "fd00::/64"}, SubnetSpec{IPv4: "10.0.2.0/24", IPv6: "fd00::/64"}, true},
		"two families":     {SubnetSpec{IPv4: "10.0.1.0/24"}, SubnetSpec{IPv6: "fd00::/64"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Overlap(c.a, c.b); got != c.want {
				t.Errorf("Overlap = %v", got)
			}
			if got := Overlap(c.b, c.a); got != c.want {
				t.Errorf("the other way round = %v", got)
			}
		})
	}
}

func TestGateway(t *testing.T) {
	for r, want := range map[string]string{"10.0.1.0/24": "10.0.1.1", "10.0.0.8/29": "10.0.0.9", "fd00:0:0:1::/64": "fd00:0:0:1::1"} {
		if got := Gateway(netip.MustParsePrefix(r)); got.String() != want {
			t.Errorf("Gateway(%s) = %s, want %s", r, got, want)
		}
	}
}

func TestIPAddress(t *testing.T) {
	for name, c := range map[string]struct {
		subnet string
		family IPFamily
		addr   string
		want   string
	}{
		"any IPv4":       {"web", IPv4, "", ""},
		"any IPv6":       {"web", IPv6, "", ""},
		"a chosen one":   {"web", IPv4, "10.0.1.5", ""},
		"a chosen IPv6":  {"web", IPv6, "fd00::5", ""},
		"no subnet":      {"", IPv4, "", "spec.subnetRef.name: Required"},
		"neither":        {"web", "", "", "spec.family: Required"},
		"another family": {"web", "IPv5", "", "spec.family: Unsupported"},
		"they differ":    {"web", IPv6, "10.0.1.5", "not an IPv6 address"},
		"no address":     {"web", IPv4, "web-1", "spec.address"},
		"a range":        {"web", IPv4, "10.0.1.0/24", "spec.address"},
		"another form":   {"web", IPv6, "FD00::5", "did you mean fd00::5"},
		"a zone":         {"web", IPv6, "fe80::1%eth0", "spec.address"},
		"IPv4 as IPv6":   {"web", IPv6, "::ffff:10.0.1.5", "spec.address"},
	} {
		t.Run(name, func(t *testing.T) {
			a := &IPAddress{Spec: IPAddressSpec{SubnetRef: LocalReference{Name: c.subnet}, Family: c.family, Address: c.addr}}
			wants(t, a.Validate(context.Background()), c.want)
		})
	}
}

func TestIPAddressOfAPool(t *testing.T) {
	subnet, pool := LocalReference{Name: "web"}, LocalReference{Name: "internet"}
	for name, c := range map[string]struct {
		spec IPAddressSpec
		want string
	}{
		"any":        {IPAddressSpec{PoolRef: pool, Family: IPv4}, ""},
		"any IPv6":   {IPAddressSpec{PoolRef: pool, Family: IPv6}, ""},
		"a wish":     {IPAddressSpec{PoolRef: pool, Family: IPv4, Address: "198.51.100.7"}, ""},
		"both":       {IPAddressSpec{SubnetRef: subnet, PoolRef: pool, Family: IPv4}, "spec.poolRef: Forbidden"},
		"none":       {IPAddressSpec{Family: IPv4}, "a subnetRef or a poolRef"},
		"a bad name": {IPAddressSpec{PoolRef: LocalReference{Name: "a/b"}, Family: IPv4}, "spec.poolRef.name"},
		"ephemeral":  {IPAddressSpec{PoolRef: pool, Family: IPv4, Ephemeral: true}, "spec.ephemeral: Forbidden"},
	} {
		t.Run(name, func(t *testing.T) { wants(t, (&IPAddress{Spec: c.spec}).Validate(context.Background()), c.want) })
	}
	old := &IPAddress{Spec: IPAddressSpec{PoolRef: pool, Family: IPv4}}
	for name, spec := range map[string]IPAddressSpec{"another pool": {PoolRef: LocalReference{Name: "other"}, Family: IPv4}, "a subnet": {SubnetRef: subnet, Family: IPv4}} {
		t.Run(name, func(t *testing.T) {
			wants(t, (&IPAddress{Spec: spec}).ValidateUpdate(context.Background(), old), "immutable")
			wants(t, old.ValidateUpdate(context.Background(), &IPAddress{Spec: spec}), "immutable")
		})
	}
	if fs := old.SelectableFields(); fs.Get("spec.poolRef.name") != "internet" || fs.Get("spec.subnetRef.name") != "" {
		t.Errorf("%v", fs)
	}
}

func TestAddressPool(t *testing.T) {
	ctx := context.Background()
	many := make([]string, MaxRanges+1)
	for i := range many {
		many[i] = fmt.Sprintf("10.0.%d.0/24", i)
	}
	for name, c := range map[string]struct {
		ranges []string
		want   string
	}{
		"both families":        {[]string{"198.51.100.0/24", "2001:db8:a::/64"}, ""},
		"one address":          {[]string{"198.51.100.7/32"}, ""},
		"side by side":         {[]string{"198.51.100.0/25", "198.51.100.128/25"}, ""},
		"private ones":         {[]string{"10.0.0.0/8", "fd00::/64"}, ""},
		"as many as there may": {many[:MaxRanges], ""},
		"none":                 {nil, "spec.ranges: Required"},
		"too many":             {many, "spec.ranges: Too many"},
		"no range":             {[]string{"198.51.100.7"}, "spec.ranges[0]"},
		"not canonical":        {[]string{"198.51.100.7/24"}, "198.51.100.0/24"},
		"another form":         {[]string{"2001:DB8::/64"}, "2001:db8::/64"},
		"twice":                {[]string{"198.51.100.0/24", "198.51.100.0/24"}, "spec.ranges[1]: Duplicate"},
		"one in another":       {[]string{"198.51.100.0/24", "198.51.100.8/29"}, "overlaps with 198.51.100.0/24"},
		"one around another":   {[]string{"198.51.100.8/29", "198.51.100.0/24"}, "overlaps with 198.51.100.8/29"},
		"loopback":             {[]string{"127.0.0.0/24"}, "127.0.0.0/8 cannot be used"},
		"link-local":           {[]string{"169.254.1.0/24"}, "169.254.0.0/16 cannot be used"},
		"multicast":            {[]string{"233.252.0.0/24"}, "224.0.0.0/3 cannot be used"},
		"unspecified":          {[]string{"0.0.0.0/32"}, "0.0.0.0/8 cannot be used"},
		"all of IPv4":          {[]string{"0.0.0.0/0"}, "cannot be used"},
		"IPv6 loopback":        {[]string{"::1/128"}, "::/8 cannot be used"},
		"IPv6 unspecified":     {[]string{"::/128"}, "::/8 cannot be used"},
		"IPv6 link-local":      {[]string{"fe80::/64"}, "fe80::/10 cannot be used"},
		"IPv6 multicast":       {[]string{"ff0e::/64"}, "ff00::/8 cannot be used"},
		"all of IPv6":          {[]string{"::/0"}, "cannot be used"},
	} {
		t.Run(name, func(t *testing.T) {
			p := &AddressPool{Spec: AddressPoolSpec{Ranges: c.ranges}}
			wants(t, p.Validate(ctx), c.want)
			wants(t, p.ValidateUpdate(ctx, &AddressPool{Spec: AddressPoolSpec{Ranges: []string{"203.0.113.0/24"}}}), c.want)
		})
	}
	p := &AddressPool{Spec: AddressPoolSpec{Ranges: []string{"198.51.100.0/24"}, Namespaces: &metav1.LabelSelector{}}, Status: AddressPoolStatus{IPv4: &AddressPoolUsage{}}}
	wants(t, p.Validate(ctx), "")
	p.Spec.Namespaces = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "public", Operator: "Is"}}}
	wants(t, p.Validate(ctx), "spec.namespaces.matchExpressions[0].operator")
	if p.PrepareForCreate(ctx); p.Status.IPv4 != nil || !slices.Contains(p.Finalizers, Finalizer) {
		t.Errorf("%+v", p)
	}
}

func TestIPAddressGetsItsFamily(t *testing.T) {
	for addr, want := range map[string]IPFamily{"10.0.1.5": IPv4, "fd00::5": IPv6, "": "", "x": ""} {
		a := &IPAddress{Spec: IPAddressSpec{Address: addr}, Status: IPAddressStatus{Address: "10.9.9.9"}}
		a.PrepareForCreate(context.Background())
		if a.Spec.Family != want || a.Status.Address != "" {
			t.Errorf("%q: family %q, status %+v", addr, a.Spec.Family, a.Status)
		}
	}
}

func TestIPAddressUpdate(t *testing.T) {
	old := &IPAddress{
		Spec:   IPAddressSpec{SubnetRef: LocalReference{Name: "web"}, Family: IPv4, Ephemeral: true},
		Status: IPAddressStatus{Address: "10.0.1.5"},
	}
	for name, c := range map[string]struct {
		change func(*IPAddress)
		want   string
	}{
		"nothing":                 {func(*IPAddress) {}, ""},
		"keep it":                 {func(a *IPAddress) { a.Spec.Ephemeral = false }, ""},
		"a user":                  {func(a *IPAddress) { a.Status.UsedBy = &AddressUser{Kind: "NetworkInterface", Name: "a", UID: "u"} }, ""},
		"another subnet":          {func(a *IPAddress) { a.Spec.SubnetRef.Name = "db" }, "immutable"},
		"another family":          {func(a *IPAddress) { a.Spec.Family = IPv6 }, "immutable"},
		"choose an address later": {func(a *IPAddress) { a.Spec.Address = "10.0.1.6" }, "immutable"},
		"another address":         {func(a *IPAddress) { a.Status.Address = "10.0.1.6" }, "status.address"},
		"the address goes":        {func(a *IPAddress) { a.Status.Address = "" }, "status.address"},
	} {
		t.Run(name, func(t *testing.T) {
			a := old.DeepCopy()
			c.change(a)
			wants(t, a.ValidateUpdate(context.Background(), old), c.want)
		})
	}
	kept := old.DeepCopy()
	kept.Spec.Ephemeral = false
	wants(t, old.ValidateUpdate(context.Background(), kept), "spec.ephemeral")
	chosen := &IPAddress{Spec: IPAddressSpec{SubnetRef: LocalReference{Name: "web"}, Family: IPv4, Address: "10.0.1.5"}}
	other := chosen.DeepCopy()
	other.Status.Address = "10.0.1.6"
	wants(t, other.ValidateUpdate(context.Background(), chosen), "status.address")
}

func TestNetworkInterface(t *testing.T) {
	for name, c := range map[string]struct {
		subnet    string
		addresses []string
		want      string
	}{
		"free addresses": {"web", nil, ""},
		"one":            {"web", []string{"web-1"}, ""},
		"both families":  {"web", []string{"web-1", "web-1-v6"}, ""},
		"no subnet":      {"", nil, "spec.subnetRef.name: Required"},
		"an address":     {"web", []string{"10.0.1.5/24"}, "not the name of an IPAddress"},
		"IPv6":           {"web", []string{"fd00::5"}, "not the name of an IPAddress"},
		"nothing":        {"web", []string{""}, "spec.addresses[0]"},
		"twice":          {"web", []string{"web-1", "web-1"}, "spec.addresses[1]: Duplicate"},
		"three":          {"web", []string{"a", "b", "c"}, "spec.addresses: Too many"},
	} {
		t.Run(name, func(t *testing.T) {
			n := &NetworkInterface{Spec: NetworkInterfaceSpec{SubnetRef: LocalReference{Name: c.subnet}, Addresses: c.addresses}}
			wants(t, n.Validate(context.Background()), c.want)
		})
	}
	n := &NetworkInterface{Status: NetworkInterfaceStatus{UsedBy: &InterfaceUser{Name: "a"}}}
	if n.PrepareForCreate(context.Background()); n.Status.UsedBy != nil {
		t.Error("a user can write a status")
	}
}

func TestNetworkInterfaceUpdate(t *testing.T) {
	user := InterfaceUser{Kind: KindMachine, Name: "web-1", UID: "u1", Interface: "eth0"}
	old := &NetworkInterface{
		Spec:   NetworkInterfaceSpec{SubnetRef: LocalReference{Name: "web"}, Addresses: []string{"web-1"}, Ephemeral: true},
		Status: NetworkInterfaceStatus{Addresses: []string{"10.0.1.5"}, UsedBy: &user},
	}
	use := func(change func(*InterfaceUser)) func(*NetworkInterface) {
		return func(n *NetworkInterface) {
			u := user
			change(&u)
			n.Status.UsedBy = &u
		}
	}
	for name, c := range map[string]struct {
		change func(*NetworkInterface)
		want   string
	}{
		"nothing":            {func(*NetworkInterface) {}, ""},
		"a label":            {func(n *NetworkInterface) { n.Labels = map[string]string{"app": "web"} }, ""},
		"keep it":            {func(n *NetworkInterface) { n.Spec.Ephemeral = false }, ""},
		"its user goes":      {func(n *NetworkInterface) { n.Status.UsedBy = nil }, ""},
		"the other family":   {func(n *NetworkInterface) { n.Status.Addresses = []string{"10.0.1.5", "fd00::5"} }, ""},
		"another subnet":     {func(n *NetworkInterface) { n.Spec.SubnetRef.Name = "db" }, "immutable"},
		"another address":    {func(n *NetworkInterface) { n.Spec.Addresses = []string{"web-2"} }, "immutable"},
		"one more address":   {func(n *NetworkInterface) { n.Spec.Addresses = []string{"web-1", "web-1-v6"} }, "immutable"},
		"its address goes":   {func(n *NetworkInterface) { n.Status.Addresses = nil }, "10.0.1.5 is missing"},
		"it gets another":    {func(n *NetworkInterface) { n.Status.Addresses = []string{"10.0.1.6"} }, "10.0.1.5 is missing"},
		"two of one family":  {func(n *NetworkInterface) { n.Status.Addresses = []string{"10.0.1.5", "10.0.1.6"} }, "another IPv4"},
		"no address":         {func(n *NetworkInterface) { n.Status.Addresses = []string{"10.0.1.5", "x"} }, "status.addresses[1]"},
		"another VM":         {use(func(u *InterfaceUser) { u.Name, u.UID = "web-2", "u2" }), "Machine web-1 uses it"},
		"the VM made anew":   {use(func(u *InterfaceUser) { u.UID = "u2" }), "Machine web-1 uses it"},
		"another interface":  {use(func(u *InterfaceUser) { u.Interface = "eth1" }), "Machine web-1 uses it"},
		"a user without UID": {use(func(u *InterfaceUser) { u.UID = "" }), "status.usedBy.uid: Required"},
		"another kind":       {use(func(u *InterfaceUser) { u.Kind = "Pod" }), "status.usedBy.kind"},
	} {
		t.Run(name, func(t *testing.T) {
			n := old.DeepCopy()
			c.change(n)
			wants(t, n.ValidateUpdate(context.Background(), old), c.want)
		})
	}
	kept, free := old.DeepCopy(), old.DeepCopy()
	kept.Spec.Ephemeral, free.Status.UsedBy = false, nil
	wants(t, old.ValidateUpdate(context.Background(), kept), "spec.ephemeral")
	wants(t, old.ValidateUpdate(context.Background(), free), "")
}

// The hosts know a network by its ID, so another one would be another network.
func TestTheIDNeverChanges(t *testing.T) {
	ctx, meta := context.Background(), metav1.ObjectMeta{Name: "web", UID: "new"}
	vpc := func(id types.UID) *VPC { return &VPC{ObjectMeta: meta, Status: VPCStatus{ID: id}} }
	subnet := func(id types.UID) *Subnet { return &Subnet{ObjectMeta: meta, Status: SubnetStatus{ID: id}} }
	nic := func(id types.UID) *NetworkInterface {
		return &NetworkInterface{ObjectMeta: meta, Status: NetworkInterfaceStatus{ID: id}}
	}
	for _, c := range []struct {
		old, now types.UID
		field    string
	}{{"", "", ""}, {"", "new", ""}, {"", "lost", ""}, {"lost", "lost", ""}, {"lost", "new", "status.id"}, {"lost", "", "status.id"}} {
		wants(t, vpc(c.now).ValidateUpdate(ctx, vpc(c.old)), c.field)
		wants(t, subnet(c.now).ValidateUpdate(ctx, subnet(c.old)), c.field)
		wants(t, nic(c.now).ValidateUpdate(ctx, nic(c.old)), c.field)
	}
	// A user who names one could get into the network of somebody else.
	v, s, n := vpc("lost"), subnet("lost"), nic("lost")
	v.PrepareForCreate(ctx)
	s.PrepareForCreate(ctx)
	n.PrepareForCreate(ctx)
	if v.Status.ID != "" || s.Status.ID != "" || n.Status.ID != "" {
		t.Error("who makes one says which network it is")
	}
}

func TestSecurityGroup(t *testing.T) {
	web, tcp := Peer{Group: &LocalReference{Name: "web"}}, PortRange{Protocol: ProtocolTCP, Port: 443}
	many := func(n int) (rs []IngressRule) {
		for range n {
			rs = append(rs, IngressRule{From: web})
		}
		return rs
	}
	in := func(from Peer, ports ...PortRange) SecurityGroupSpec {
		return SecurityGroupSpec{VPCRef: LocalReference{Name: "main"}, Ingress: []IngressRule{{From: from, Ports: ports}}}
	}
	prefix := func(s string) SecurityGroupSpec { return in(Peer{Prefix: s}) }
	for name, c := range map[string]struct {
		spec SecurityGroupSpec
		want string
	}{
		"nothing comes in":       {SecurityGroupSpec{VPCRef: LocalReference{Name: "main"}}, ""},
		"nothing goes out":       {SecurityGroupSpec{VPCRef: LocalReference{Name: "main"}, Egress: &[]EgressRule{}}, ""},
		"a group":                {in(web), ""},
		"a port":                 {in(web, tcp), ""},
		"some ports":             {in(web, PortRange{Protocol: ProtocolUDP, Port: 6000, EndPort: 6010}), ""},
		"all of TCP":             {in(web, PortRange{Protocol: ProtocolTCP}), ""},
		"ICMP":                   {in(web, PortRange{Protocol: ProtocolICMP}), ""},
		"a prefix":               {prefix("10.0.0.0/8"), ""},
		"IPv6":                   {prefix("fd00:0:0:9::/64"), ""},
		"one address":            {prefix("192.0.2.7/32"), ""},
		"the world":              {prefix("0.0.0.0/0"), ""},
		"the world of IPv6":      {prefix("::/0"), ""},
		"no VPC":                 {SecurityGroupSpec{}, "spec.vpcRef.name: Required"},
		"from nobody":            {in(Peer{}), "spec.ingress[0].from: Required"},
		"from two":               {in(Peer{Group: web.Group, Prefix: "10.0.0.0/8"}), "spec.ingress[0].from: Forbidden"},
		"a group without a name": {in(Peer{Group: &LocalReference{}}), "spec.ingress[0].from.group.name: Required"},
		"an address":             {prefix("192.0.2.7"), "did you mean 192.0.2.7/32"},
		"not the first address":  {prefix("10.0.1.5/24"), "did you mean 10.0.1.0/24"},
		"IPv6 not shortest":      {prefix("fd00:0::/64"), "did you mean fd00::/64"},
		"IPv4 in IPv6":           {prefix("::ffff:10.0.0.0/104"), "spec.ingress[0].from.prefix"},
		"no prefix":              {prefix("web"), "spec.ingress[0].from.prefix"},
		"another protocol":       {in(web, PortRange{Protocol: "SCTP"}), "spec.ingress[0].ports[0].protocol: Unsupported"},
		"no protocol":            {in(web, PortRange{Port: 80}), "spec.ingress[0].ports[0].protocol: Required"},
		"ICMP with a port":       {in(web, PortRange{Protocol: ProtocolICMP, Port: 8}), "spec.ingress[0].ports[0].port: Forbidden"},
		"too high a port":        {in(web, PortRange{Protocol: ProtocolTCP, Port: 65536}), "spec.ingress[0].ports[0].port"},
		"a negative port":        {in(web, PortRange{Protocol: ProtocolTCP, Port: -1}), "spec.ingress[0].ports[0].port"},
		"an end without a start": {in(web, PortRange{Protocol: ProtocolTCP, EndPort: 80}), "spec.ingress[0].ports[0].port: Required"},
		"an end before the start": {in(web, PortRange{Protocol: ProtocolTCP, Port: 80, EndPort: 79}),
			"spec.ingress[0].ports[0].endPort"},
		"too high an end": {in(web, PortRange{Protocol: ProtocolTCP, Port: 80, EndPort: 65536}), "spec.ingress[0].ports[0].endPort"},
		"to nobody": {SecurityGroupSpec{VPCRef: LocalReference{Name: "main"}, Egress: &[]EgressRule{{Ports: []PortRange{tcp}}}},
			"spec.egress[0].to: Required"},
		"out to a bad port": {SecurityGroupSpec{VPCRef: LocalReference{Name: "main"}, Egress: &[]EgressRule{{To: web, Ports: []PortRange{{}}}}},
			"spec.egress[0].ports[0].protocol"},
		"many rules":     {SecurityGroupSpec{VPCRef: LocalReference{Name: "main"}, Ingress: many(MaxRules)}, ""},
		"too many rules": {SecurityGroupSpec{VPCRef: LocalReference{Name: "main"}, Ingress: many(MaxRules + 1)}, "spec.ingress: Too many"},
		"too many ports": {in(web, make([]PortRange, MaxPorts+1)...), "spec.ingress[0].ports: Too many"},
	} {
		t.Run(name, func(t *testing.T) {
			g := &SecurityGroup{ObjectMeta: metav1.ObjectMeta{Name: "db"}, Spec: c.spec}
			wants(t, g.Validate(context.Background()), c.want)
			wants(t, g.ValidateUpdate(context.Background(), g), c.want)
		})
	}
	long := &SecurityGroup{ObjectMeta: metav1.ObjectMeta{Name: "db.prod"}, Spec: in(web)}
	wants(t, long.Validate(context.Background()), "metadata.name")
}

func TestSecurityGroupUpdate(t *testing.T) {
	ctx := context.Background()
	old := &SecurityGroup{ObjectMeta: metav1.ObjectMeta{Name: "db"}, Spec: SecurityGroupSpec{VPCRef: LocalReference{Name: "main"}}}
	rules := old.DeepCopy()
	rules.Spec.Ingress = []IngressRule{{From: Peer{Prefix: "10.0.0.0/8"}}}
	wants(t, rules.ValidateUpdate(ctx, old), "")
	moved := old.DeepCopy()
	moved.Spec.VPCRef.Name = "other"
	wants(t, moved.ValidateUpdate(ctx, old), "immutable")

	// To say nothing about sending, and to forbid it, are two things.
	closed := old.DeepCopy()
	closed.Spec.Egress = &[]EgressRule{}
	if !closed.SpecChanged(old) || !old.SpecChanged(closed) || closed.SpecChanged(closed.DeepCopy()) {
		t.Error("an empty egress is taken for none")
	}
	old.Status.Conditions = []metav1.Condition{{Type: ConditionReady}}
	if old.PrepareForCreate(ctx); old.Status.Conditions != nil {
		t.Error("a user can write a status")
	}
	if len(old.Finalizers) > 0 {
		t.Error("a group that is deleted waits for something: it allows nothing any more")
	}
	if got := old.SelectableFields().Get("spec.vpcRef.name"); got != "main" {
		t.Errorf("spec.vpcRef.name = %q", got)
	}
}

func TestGroupsOfAnInterface(t *testing.T) {
	ctx := context.Background()
	nic := func(groups ...string) *NetworkInterface {
		return &NetworkInterface{Spec: NetworkInterfaceSpec{SubnetRef: LocalReference{Name: "web"}, SecurityGroups: groups}}
	}
	many := make([]string, MaxGroups+1)
	for i := range many {
		many[i] = "g" + strings.Repeat("x", i)
	}
	for name, c := range map[string]struct {
		groups []string
		want   string
	}{
		"none":      {nil, ""},
		"some":      {[]string{"web", "db"}, ""},
		"many":      {many[:MaxGroups], ""},
		"too many":  {many, "spec.securityGroups: Too many"},
		"twice":     {[]string{"web", "web"}, "spec.securityGroups[1]: Duplicate"},
		"no name":   {[]string{""}, "spec.securityGroups[0]"},
		"not a one": {[]string{"Web"}, "spec.securityGroups[0]"},
	} {
		t.Run(name, func(t *testing.T) {
			wants(t, nic(c.groups...).Validate(ctx), c.want)
			// They change while a VM runs, also to none and back.
			wants(t, nic(c.groups...).ValidateUpdate(ctx, nic("web")), c.want)
			wants(t, nic(c.groups...).ValidateUpdate(ctx, nic()), c.want)
		})
	}
}

func aBalancer() *LoadBalancer {
	return &LoadBalancer{ObjectMeta: metav1.ObjectMeta{Name: "api"}, Spec: LoadBalancerSpec{VPCRef: LocalReference{Name: "main"}, SubnetRef: LocalReference{Name: "front"},
		Addresses: []string{"api-v4", "api-v6"}, Ports: []LoadBalancerPort{{Protocol: ProtocolTCP, Port: 443, TargetPort: 8443}},
		Targets: metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}}, HealthCheck: &HealthCheck{Port: 10256}, SessionAffinity: SessionAffinityClientIP}}
}

func TestLoadBalancer(t *testing.T) {
	ctx := context.Background()
	many := make([]LoadBalancerPort, MaxBalancerPorts+1)
	for i := range many {
		many[i] = LoadBalancerPort{Protocol: ProtocolUDP, Port: int32(i + 1)}
	}
	for name, c := range map[string]struct {
		change func(*LoadBalancer)
		want   string
	}{
		"all of it": {func(*LoadBalancer) {}, ""},
		"as little as there can be": {func(b *LoadBalancer) {
			b.Spec.Addresses, b.Spec.HealthCheck, b.Spec.SessionAffinity, b.Spec.Ports[0].TargetPort = nil, nil, "", 0
		}, ""},
		"no VPC":                  {func(b *LoadBalancer) { b.Spec.VPCRef.Name = "" }, "spec.vpcRef.name: Required"},
		"no Subnet":               {func(b *LoadBalancer) { b.Spec.SubnetRef.Name = "" }, "spec.subnetRef.name: Required"},
		"a name that is too long": {func(b *LoadBalancer) { b.Name = "api.prod" }, "metadata.name"},
		"three addresses":         {func(b *LoadBalancer) { b.Spec.Addresses = []string{"a", "b", "c"} }, "spec.addresses: Too many"},
		"an address twice":        {func(b *LoadBalancer) { b.Spec.Addresses = []string{"a", "a"} }, "spec.addresses[1]: Duplicate"},
		"no port":                 {func(b *LoadBalancer) { b.Spec.Ports = nil }, "spec.ports: Required"},
		"many ports":              {func(b *LoadBalancer) { b.Spec.Ports = many[1:] }, ""},
		"too many ports":          {func(b *LoadBalancer) { b.Spec.Ports = many }, "spec.ports: Too many"},
		"port 0":                  {func(b *LoadBalancer) { b.Spec.Ports[0].Port = 0 }, "spec.ports[0].port"},
		"too high a targetPort":   {func(b *LoadBalancer) { b.Spec.Ports[0].TargetPort = 65536 }, "spec.ports[0].targetPort"},
		"ICMP":                    {func(b *LoadBalancer) { b.Spec.Ports[0].Protocol = ProtocolICMP }, "spec.ports[0].protocol: Unsupported"},
		"no protocol":             {func(b *LoadBalancer) { b.Spec.Ports[0].Protocol = "" }, "spec.ports[0].protocol"},
		"a port twice": {func(b *LoadBalancer) {
			b.Spec.Ports = append(b.Spec.Ports, LoadBalancerPort{Protocol: ProtocolTCP, Port: 443})
		}, "spec.ports[1]: Duplicate"},
		"a port of both protocols": {func(b *LoadBalancer) {
			b.Spec.Ports = append(b.Spec.Ports, LoadBalancerPort{Protocol: ProtocolUDP, Port: 443})
		}, ""},
		"all interfaces of the VPC": {func(b *LoadBalancer) { b.Spec.Targets = metav1.LabelSelector{} }, "spec.targets: Required"},
		"a label that is none":      {func(b *LoadBalancer) { b.Spec.Targets.MatchLabels["app"] = "a b" }, "spec.targets.matchLabels"},
		"an expression": {func(b *LoadBalancer) {
			b.Spec.Targets = metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: "Exists"}}}
		}, ""},
		"an expression that is none": {func(b *LoadBalancer) {
			b.Spec.Targets.MatchExpressions = []metav1.LabelSelectorRequirement{{Key: "app", Operator: "In"}}
		}, "spec.targets.matchExpressions[0].values: Required"},
		"a check of no port":           {func(b *LoadBalancer) { b.Spec.HealthCheck.Port = 0 }, "spec.healthCheck.port"},
		"an affinity that we have not": {func(b *LoadBalancer) { b.Spec.SessionAffinity = "Cookie" }, "spec.sessionAffinity: Unsupported"},
	} {
		t.Run(name, func(t *testing.T) {
			b := aBalancer()
			c.change(b)
			wants(t, b.Validate(ctx), c.want)
			wants(t, b.ValidateUpdate(ctx, b), c.want)
		})
	}
}

func TestLoadBalancerUpdate(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		change func(*LoadBalancer)
		want   string
	}{
		"other ports, targets and checks": {func(b *LoadBalancer) {
			b.Spec.Ports, b.Spec.Targets.MatchLabels = []LoadBalancerPort{{Protocol: ProtocolUDP, Port: 53}}, map[string]string{"app": "dns"}
			b.Spec.HealthCheck, b.Spec.SessionAffinity = nil, ""
		}, ""},
		"another VPC":        {func(b *LoadBalancer) { b.Spec.VPCRef.Name = "other" }, "spec.vpcRef"},
		"another Subnet":     {func(b *LoadBalancer) { b.Spec.SubnetRef.Name = "other" }, "spec.subnetRef"},
		"another address":    {func(b *LoadBalancer) { b.Spec.Addresses[0] = "other" }, "spec.addresses"},
		"one address less":   {func(b *LoadBalancer) { b.Spec.Addresses = b.Spec.Addresses[:1] }, "spec.addresses"},
		"no address by name": {func(b *LoadBalancer) { b.Spec.Addresses = nil }, "spec.addresses"},
	} {
		t.Run(name, func(t *testing.T) {
			b := aBalancer()
			c.change(b)
			wants(t, b.ValidateUpdate(ctx, aBalancer()), c.want)
		})
	}
	b := aBalancer()
	b.Status.Addresses = []string{"10.0.0.5"}
	if b.PrepareForCreate(ctx); b.Status.Addresses != nil || len(b.Finalizers) > 0 {
		t.Errorf("a new one has the status %v and the finalizers %v", b.Status, b.Finalizers)
	}
	if got := b.SelectableFields().Get("spec.vpcRef.name"); got != "main" {
		t.Errorf("spec.vpcRef.name = %q", got)
	}
}

func TestNATGateway(t *testing.T) {
	ctx := context.Background()
	gateway := func() *NATGateway {
		return &NATGateway{ObjectMeta: metav1.ObjectMeta{Name: "internet"}, Spec: NATGatewaySpec{VPCRef: LocalReference{Name: "main"}, Type: NATGatewayShared}}
	}
	for name, c := range map[string]struct {
		change           func(*NATGatewaySpec)
		create, onUpdate string
	}{
		"all of it":               {func(*NATGatewaySpec) {}, "", ""},
		"another VPC":             {func(s *NATGatewaySpec) { s.VPCRef.Name = "other" }, "", "spec.vpcRef"},
		"no VPC":                  {func(s *NATGatewaySpec) { s.VPCRef.Name = "" }, "spec.vpcRef.name: Required", "spec.vpcRef"},
		"no type":                 {func(s *NATGatewaySpec) { s.Type = "" }, "spec.type: Required", "spec.type"},
		"a type that we have not": {func(s *NATGatewaySpec) { s.Type = "Static" }, "spec.type: Unsupported", "spec.type"},
	} {
		t.Run(name, func(t *testing.T) {
			g := gateway()
			c.change(&g.Spec)
			wants(t, g.Validate(ctx), c.create)
			wants(t, g.ValidateUpdate(ctx, gateway()), c.onUpdate)
		})
	}
	g := gateway()
	g.Status.Conditions = []metav1.Condition{{Type: "Ready"}}
	if g.PrepareForCreate(ctx); g.Status.Conditions != nil || len(g.Finalizers) > 0 {
		t.Errorf("a new one has the status %v and the finalizers %v", g.Status, g.Finalizers)
	}
	if got := g.SelectableFields().Get("spec.vpcRef.name"); got != "main" {
		t.Errorf("spec.vpcRef.name = %q", got)
	}
}
