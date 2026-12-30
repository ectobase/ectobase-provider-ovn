// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package authz says who may do what. For a user central's API server has asked before it
// forwards, so that is not asked again: what is here holds for every user, whatever central's
// roles say. A host reads what concerns it, and writes only the status of its own HostState.
package authz

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	"github.com/ectobase/ectobase-provider-ovn/internal/apiserver/authn"
)

// VPCs returns spec.vpcs of the HostState of a host, as it is stored now. A host without a
// HostState has none.
type VPCs func(ctx context.Context, host string) ([]types.UID, error)

// New returns the authorizer.
func New(vpcs VPCs) authorizer.Authorizer {
	return authorizer.AuthorizerFunc(func(ctx context.Context, a authorizer.Attributes) (authorizer.Decision, string, error) {
		ok, why, err := false, "", error(nil)
		groups := a.GetUser().GetGroups()
		host, isHost := authn.HostName(a.GetUser())
		switch {
		case slices.Contains(groups, authn.GroupController), slices.Contains(groups, authn.GroupAdmins):
			ok = true
		case isHost:
			ok, why, err = hostMay(ctx, host, vpcs, a)
		case slices.Contains(groups, user.AllUnauthenticated):
			ok = !a.IsResourceRequest() && slices.Contains(authn.HealthPaths, a.GetPath())
		default:
			ok, why = userMay(a)
		}
		if err != nil || !ok {
			return authorizer.DecisionDeny, why, err
		}
		return authorizer.DecisionAllow, "", nil
	})
}

func reads(a authorizer.Attributes) bool {
	return slices.Contains([]string{"get", "list", "watch"}, a.GetVerb())
}

// discovery says which kinds there are. Central asks it for its own discovery.
func discovery(a authorizer.Attributes) bool {
	p := a.GetPath()
	return a.GetVerb() == "get" && (p == "/version" || p == "/api" || p == "/apis" || strings.HasPrefix(p, "/apis/") || strings.HasPrefix(p, "/openapi/"))
}

func userMay(a authorizer.Attributes) (bool, string) {
	switch {
	case !a.IsResourceRequest():
		return discovery(a), ""
	case a.GetAPIGroup() == ovn.GroupName:
		return a.GetSubresource() == "" || reads(a), "only the provider writes a status"
	case a.GetAPIGroup() == dataplane.GroupName, a.GetAPIGroup() == record.GroupName:
		return reads(a), "only the provider writes it"
	}
	return false, ""
}

func hostMay(ctx context.Context, host string, vpcs VPCs, a authorizer.Attributes) (bool, string, error) {
	if !a.IsResourceRequest() {
		return discovery(a), "", nil
	}
	verb, name := a.GetVerb(), a.GetName()
	follows := verb == "list" || verb == "watch"
	switch a.GetAPIGroup() + "/" + a.GetResource() {
	case dataplane.GroupName + "/hoststates":
		if a.GetSubresource() == "status" {
			return name == host && slices.Contains([]string{"get", "update", "patch"}, verb), "a host writes only its own status", nil
		}
		// A list by name has the name here too.
		return a.GetSubresource() == "" && reads(a) && (name == host || follows && selected(a, "metadata.name") == host), "a host reads only its own HostState", nil
	case dataplane.GroupName + "/tunnelhosts", record.GroupName + "/histories":
		return a.GetSubresource() == "" && reads(a), "a host only reads it", nil
	case dataplane.GroupName + "/vpcstates", dataplane.GroupName + "/endpoints", dataplane.GroupName + "/groupstates", dataplane.GroupName + "/balancerstates":
		vpc, byVPC := name, a.GetResource() != "vpcstates"
		if follows {
			key := "metadata.name"
			if byVPC {
				key = "spec.vpc"
			}
			vpc = selected(a, key)
		}
		if a.GetSubresource() != "" || !reads(a) || vpc == "" || byVPC && !follows {
			return false, "a host lists and watches it for one of its VPCs", nil
		}
		has, err := vpcs(ctx, host)
		if err != nil {
			return false, "", fmt.Errorf("the VPCs of %s: %w", host, err)
		}
		return slices.Contains(has, types.UID(vpc)), "the host has no VM in this VPC", nil
	}
	return false, "a host may not do that", nil
}

// selected is the value that the field selector asks for, or "".
func selected(a authorizer.Attributes, key string) string {
	all, err := a.GetFieldSelector()
	if err != nil {
		return ""
	}
	i := slices.IndexFunc(all, func(r fields.Requirement) bool {
		return r.Field == key && (r.Operator == selection.Equals || r.Operator == selection.DoubleEquals)
	})
	if i < 0 {
		return ""
	}
	return all[i].Value
}
