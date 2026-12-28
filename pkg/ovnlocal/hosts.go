// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

// peersOf are the addresses of the hosts that this one talks to, by name.
func peersOf(self string, hosts map[string]v1alpha1.TunnelHostSpec) map[string]string {
	peers := map[string]string{}
	for name, h := range hosts {
		if name != self && len(h.DroppedFor) == 0 {
			peers[name] = h.Address
		}
	}
	return peers
}

// applyHosts brings the list of the other hosts to want. This is the one thing that we write into the
// southbound database: ovn-controller has no other list of hosts that have an OVN of their own.
func (l *Local) applyHosts(ctx context.Context, want map[string]v1alpha1.TunnelHostSpec) error {
	peers := peersOf(l.Host, want)
	// OVN has each address once. A list with a mistake must not keep a dropped host in.
	var errs []error
	seen := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(peers)) {
		if other, twice := seen[peers[name]]; twice {
			errs = append(errs, fmt.Errorf("host %s has the address of %s", name, other))
			delete(peers, name)
			continue
		}
		seen[peers[name]] = name
	}
	ops, err := l.hostChanges(ctx, peers)
	if err == nil {
		_, err = transact(ctx, l.sb, ops)
	}
	return errors.Join(append(errs, err)...)
}

func (l *Local) hostChanges(ctx context.Context, peers map[string]string) ([]ovsdb.Operation, error) {
	have, err := list[chassis](ctx, l.sb)
	if err != nil {
		return nil, err
	}
	encaps, err := byUUID(ctx, l.sb, func(e encap) string { return e.UUID })
	if err != nil {
		return nil, err
	}
	t := changes{c: l.sb}
	missing := maps.Clone(peers)
	for _, c := range have {
		if c.OtherConfig["is-remote"] != "true" {
			continue // that of this host is ovn-controller's
		}
		at, wanted := peers[c.Name]
		if wanted && len(c.Encaps) == 1 && encaps[c.Encaps[0]].Type == "geneve" && encaps[c.Encaps[0]].IP == at {
			delete(missing, c.Name)
			continue
		}
		t.remove(&c)
	}
	for _, name := range slices.Sorted(maps.Keys(missing)) {
		e := &encap{UUID: t.name(), Type: "geneve", IP: missing[name], Options: map[string]string{"csum": "true"}, ChassisName: name}
		t.create(e)
		t.create(&chassis{UUID: t.name(), Name: name, Encaps: []string{e.UUID}, OtherConfig: map[string]string{"is-remote": "true"}})
	}
	return t.ops, t.err
}
