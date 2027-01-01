// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package authz

import (
	"context"
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"

	"github.com/ectobase/ectobase-provider-ovn/internal/apiserver/authn"
)

const (
	users   = "ovn.ectobase.dev"
	plane   = "dataplane.ovn.ectobase.dev"
	records = "record.ovn.ectobase.dev"
)

func TestWhoMayDoWhat(t *testing.T) {
	alice := &user.DefaultInfo{Name: "alice", Groups: []string{"dev"}}
	admin := &user.DefaultInfo{Name: "root", Groups: []string{authn.GroupAdmins}}
	controller := &user.DefaultInfo{Name: authn.ControllerName, Groups: []string{authn.GroupController}}
	nobody := &user.DefaultInfo{Name: user.Anonymous, Groups: []string{user.AllUnauthenticated}}
	host := func(name string) user.Info {
		return &user.DefaultInfo{Name: "ovn.ectobase.dev:host:" + name, Groups: []string{authn.GroupHosts}}
	}
	h1, broken := host("a.h1"), host("a.broken")
	edge := &user.DefaultInfo{Name: "ovn.ectobase.dev:forwarder:edge-1", Groups: []string{authn.GroupForwarders}}
	may := New(func(_ context.Context, host string) ([]types.UID, error) {
		switch host {
		case "a.h1":
			return []types.UID{"v1", "v2"}, nil
		case "a.broken":
			return nil, errors.New("etcd is away")
		}
		return nil, nil
	})
	do := func(verb, group, resource, name, selector string) authorizer.AttributesRecord {
		s, err := fields.ParseSelector(selector)
		if err != nil {
			t.Fatal(err)
		}
		a := authorizer.AttributesRecord{Verb: verb, APIGroup: group, Resource: resource, Name: name, ResourceRequest: true, FieldSelectorRequirements: s.Requirements()}
		return a
	}
	status := func(a authorizer.AttributesRecord) authorizer.AttributesRecord { a.Subresource = "status"; return a }
	path := func(p string) authorizer.AttributesRecord { return authorizer.AttributesRecord{Verb: "get", Path: p} }
	for name, c := range map[string]struct {
		who  user.Info
		what authorizer.AttributesRecord
		want bool
	}{
		"a user makes a VPC":                 {alice, do("create", users, "vpcs", "", ""), true},
		"a user reads a status":              {alice, status(do("get", users, "vpcs", "x", "")), true},
		"a user writes a status":             {alice, status(do("update", users, "ipaddresses", "x", "")), false},
		"a user reads what the hosts follow": {alice, do("list", plane, "endpoints", "", ""), true},
		"a user writes the groups there":     {alice, do("create", plane, "groupstates", "", ""), false},
		"a user writes the balancers there":  {alice, do("create", plane, "balancerstates", "", ""), false},
		"a user makes a load balancer":       {alice, do("create", users, "loadbalancers", "", ""), true},
		"a user says that it is ready":       {alice, status(do("update", users, "loadbalancers", "x", "")), false},
		"a user makes a group":               {alice, do("create", users, "securitygroups", "", ""), true},
		"a user makes a way out":             {alice, do("create", users, "natgateways", "", ""), true},
		"a user writes it":                   {alice, do("delete", plane, "endpoints", "x", ""), false},
		"a user says how full a pool is":     {alice, status(do("update", users, "addresspools", "x", "")), false},
		"the operator makes a forwarder":     {alice, do("create", users, "forwarders", "", ""), true},
		"a user says that it forwards":       {alice, status(do("update", users, "forwarders", "x", "")), false},
		"a user gives a host ports":          {alice, do("update", plane, "hostports", "a.h1", ""), false},
		"a user writes the record":           {alice, do("create", records, "clientcas", "", ""), false},
		"a user takes the Lease":             {alice, do("update", "coordination.k8s.io", "leases", "x", ""), false},
		"a user asks for the kinds":          {alice, path("/openapi/v3"), true},
		"a user reads the metrics":           {alice, path("/metrics"), false},
		"an administrator":                   {admin, do("delete", records, "claims", "x", ""), true},
		"the controller":                     {controller, status(do("update", users, "ipaddresses", "x", "")), true},
		"nobody, health":                     {nobody, path("/readyz"), true},
		"nobody, kinds":                      {nobody, path("/apis"), false},
		"nobody, a VPC":                      {nobody, do("get", users, "vpcs", "x", ""), false},

		"a host asks for the kinds":              {h1, path("/apis/" + plane + "/v1alpha1"), true},
		"a host reads the metrics":               {h1, path("/metrics"), false},
		"its HostState":                          {h1, do("get", plane, "hoststates", "a.h1", ""), true},
		"its HostState, watched":                 {h1, do("watch", plane, "hoststates", "", "metadata.name=a.h1"), true},
		"that of another":                        {h1, do("get", plane, "hoststates", "a.h2", ""), false},
		"that of another cell":                   {h1, do("get", plane, "hoststates", "b.h1", ""), false},
		"that of another, watched":               {h1, do("watch", plane, "hoststates", "", "metadata.name=a.h2"), false},
		"all HostStates":                         {h1, do("list", plane, "hoststates", "", ""), false},
		"all but one":                            {h1, do("list", plane, "hoststates", "", "metadata.name!=a.h1"), false},
		"its status":                             {h1, status(do("patch", plane, "hoststates", "a.h1", "")), true},
		"the status of another":                  {h1, status(do("update", plane, "hoststates", "a.h2", "")), false},
		"its orders":                             {h1, do("update", plane, "hoststates", "a.h1", ""), false},
		"its HostState away":                     {h1, do("delete", plane, "hoststates", "a.h1", ""), false},
		"the hosts":                              {h1, do("watch", plane, "tunnelhosts", "", ""), true},
		"a host is taken back in":                {h1, do("update", plane, "tunnelhosts", "a.h1", ""), false},
		"the history":                            {h1, do("get", records, "histories", "history", ""), true},
		"the claims":                             {h1, do("list", records, "claims", "", ""), false},
		"a VPC of its own":                       {h1, do("watch", plane, "vpcstates", "", "metadata.name=v1"), true},
		"a VPC of its own, by name":              {h1, do("get", plane, "vpcstates", "v2", ""), true},
		"another VPC":                            {h1, do("watch", plane, "vpcstates", "", "metadata.name=v3"), false},
		"all VPCs":                               {h1, do("list", plane, "vpcstates", "", ""), false},
		"the endpoints of its VPC":               {h1, do("list", plane, "endpoints", "", "spec.vpc=v2"), true},
		"some of these":                          {h1, do("list", plane, "endpoints", "", "metadata.name=x,spec.vpc=v2"), true},
		"those of another VPC":                   {h1, do("watch", plane, "endpoints", "", "spec.vpc=v3"), false},
		"all others":                             {h1, do("watch", plane, "endpoints", "", "spec.vpc!=v3"), false},
		"all endpoints":                          {h1, do("watch", plane, "endpoints", "", ""), false},
		"the groups of its VPC":                  {h1, do("watch", plane, "groupstates", "", "spec.vpc=v2"), true},
		"the groups of another VPC":              {h1, do("list", plane, "groupstates", "", "spec.vpc=v3"), false},
		"all groups":                             {h1, do("list", plane, "groupstates", "", ""), false},
		"one group, whose VPC it may not see":    {h1, do("get", plane, "groupstates", "v1", ""), false},
		"a rule of its own":                      {h1, do("update", plane, "groupstates", "v1.db", ""), false},
		"the balancers of its VPC":               {h1, do("watch", plane, "balancerstates", "", "spec.vpc=v2"), true},
		"the balancers of another VPC":           {h1, do("list", plane, "balancerstates", "", "spec.vpc=v3"), false},
		"all balancers":                          {h1, do("list", plane, "balancerstates", "", ""), false},
		"one balancer, whose VPC it may not see": {h1, do("get", plane, "balancerstates", "v1", ""), false},
		"public balancers of all VPCs":           {h1, do("list", plane, "balancerstates", "", "spec.public=true"), false},
		"a target of its own":                    {h1, do("update", plane, "balancerstates", "x", ""), false},
		"those without a VPC":                    {h1, do("watch", plane, "endpoints", "", "spec.vpc="), false},
		"one endpoint, whose VPC it may not see": {h1, do("get", plane, "endpoints", "v1", ""), false},
		"an endpoint away":                       {h1, do("deletecollection", plane, "endpoints", "", "spec.vpc=v1"), false},
		"a user's VPC":                           {h1, do("get", users, "vpcs", "x", ""), false},
		"the pools of addresses":                 {h1, do("list", users, "addresspools", "", ""), false},
		"a host without VMs":                     {host("a.h2"), do("watch", plane, "endpoints", "", "spec.vpc=v1"), false},
		"its VPCs cannot be read":                {broken, do("watch", plane, "endpoints", "", "spec.vpc=v1"), false},
		"its ports":                              {h1, do("get", plane, "hostports", "a.h1", ""), true},
		"its ports, watched":                     {h1, do("watch", plane, "hostports", "", "metadata.name=a.h1"), true},
		"those of another host":                  {h1, do("get", plane, "hostports", "a.h2", ""), false},
		"those of another host, watched":         {h1, do("watch", plane, "hostports", "", "metadata.name=a.h2"), false},
		"all ports":                              {h1, do("list", plane, "hostports", "", ""), false},
		"what it says of its ports":              {h1, status(do("update", plane, "hostports", "a.h1", "")), true},
		"what another one says":                  {h1, status(do("update", plane, "hostports", "a.h2", "")), false},
		"ports for itself":                       {h1, do("update", plane, "hostports", "a.h1", ""), false},
		"the record of an address":               {h1, do("get", records, "addressports", "198.51.100.7", ""), false},
		"the forwarders":                         {h1, do("list", users, "forwarders", "", ""), false},

		"a forwarder asks for the kinds":     {edge, path("/apis/" + plane + "/v1alpha1"), true},
		"a forwarder reads the metrics":      {edge, path("/metrics"), false},
		"a forwarder, the hosts":             {edge, do("watch", plane, "tunnelhosts", "", ""), true},
		"a forwarder, all ports":             {edge, do("list", plane, "hostports", "", ""), true},
		"a forwarder, all ports, watched":    {edge, do("watch", plane, "hostports", "", ""), true},
		"a forwarder, the pools":             {edge, do("watch", users, "addresspools", "", ""), true},
		"a forwarder, the history":           {edge, do("get", records, "histories", "history", ""), true},
		"a forwarder, itself":                {edge, do("get", users, "forwarders", "edge-1", ""), true},
		"a forwarder, itself, watched":       {edge, do("watch", users, "forwarders", "", "metadata.name=edge-1"), true},
		"a forwarder says how it is":         {edge, status(do("update", users, "forwarders", "edge-1", "")), true},
		"a forwarder says how it is, partly": {edge, status(do("patch", users, "forwarders", "edge-1", "")), true},
		"a forwarder says how another is":    {edge, status(do("update", users, "forwarders", "edge-2", "")), false},
		"a forwarder, another one":           {edge, do("get", users, "forwarders", "edge-2", ""), false},
		"a forwarder, all of them":           {edge, do("list", users, "forwarders", "", ""), false},
		"a forwarder moves":                  {edge, do("update", users, "forwarders", "edge-1", ""), false},
		"a forwarder ends itself":            {edge, do("delete", users, "forwarders", "edge-1", ""), false},
		"a forwarder makes another one":      {edge, do("create", users, "forwarders", "", ""), false},
		"a forwarder gives a host ports":     {edge, do("update", plane, "hostports", "a.h1", ""), false},
		"a forwarder says what is closed":    {edge, status(do("update", plane, "hostports", "a.h1", "")), false},
		"a forwarder says how full":          {edge, status(do("update", users, "addresspools", "x", "")), false},
		"a forwarder makes a pool":           {edge, do("create", users, "addresspools", "", ""), false},
		"a forwarder drops a host":           {edge, do("update", plane, "tunnelhosts", "a.h1", ""), false},
		"a forwarder, the VMs":               {edge, do("list", plane, "endpoints", "", "spec.vpc=v1"), false},
		"a forwarder, public balancers":      {edge, do("list", plane, "balancerstates", "", "spec.public=true"), true},
		"a forwarder watches them":           {edge, do("watch", plane, "balancerstates", "", "spec.public=true"), true},
		"a forwarder, the others":            {edge, do("list", plane, "balancerstates", "", "spec.public=false"), false},
		"a forwarder, those of a VPC":        {edge, do("list", plane, "balancerstates", "", "spec.vpc=v1"), false},
		"a forwarder, all balancers":         {edge, do("watch", plane, "balancerstates", "", ""), false},
		"a forwarder, one balancer":          {edge, do("get", plane, "balancerstates", "x", ""), false},
		"a forwarder takes a target out":     {edge, do("update", plane, "balancerstates", "x", ""), false},
		"a forwarder, a VPC":                 {edge, do("get", plane, "vpcstates", "v1", ""), false},
		"a forwarder, a host's orders":       {edge, do("get", plane, "hoststates", "a.h1", ""), false},
		"a forwarder, the record":            {edge, do("list", records, "addressports", "", ""), false},
		"a forwarder, the claims":            {edge, do("list", records, "claims", "", ""), false},
		"a forwarder, a user's address":      {edge, do("get", users, "ipaddresses", "x", ""), false},
		"a forwarder takes the Lease":        {edge, do("update", "coordination.k8s.io", "leases", "x", ""), false},
	} {
		t.Run(name, func(t *testing.T) {
			c.what.User = c.who
			d, _, err := may.Authorize(context.Background(), c.what)
			if (d == authorizer.DecisionAllow) != c.want {
				t.Errorf("decision %v, %v", d, err)
			}
			if (err != nil) != (c.who == broken) {
				t.Errorf("error %v", err)
			}
		})
	}
}
