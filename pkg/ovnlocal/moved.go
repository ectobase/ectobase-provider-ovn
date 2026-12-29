// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/types"
)

// The kernel's memory of the connections of a VM stays on the host that it leaves with a live move. On the new
// one, a rule judges the next packet of an open connection as if it began there: so what was an answer is
// dropped. The help is a rule for TCP packets from the middle of a connection, for some minutes. What gets in or
// out by it is marked, and a second rule keeps the marked ones as long as they last. A first packet (SYN) is
// judged as always. For UDP there is no such way, as nothing tells a first packet from a later one.

// Help is where a port is that came with a live move.
type Help int

const (
	// HelpBegins: it opens now for the first time. If it is open already, it has the help only if it is in the
	// database: that remembers whether the help ended, also if the caller could not write down that it began.
	HelpBegins Help = iota + 1
	// HelpGoesOn: it is over once it is not in the database any more.
	HelpGoesOn
	// HelpOver: only the marked connections go on.
	HelpOver
)

// The marks. Each side has its own: a connection that came in by the help has no right to send by it.
const markIn, markOut = 77, 78

// helpGroups are the port groups of the help, for what comes in and for what goes out. The second is only for
// a VM that may not send everything: any other has a rule for it, and needs no mark.
var helpGroups = []helpGroup{
	{"middle", "marked", "to-lport", "outport", inMiddle, inMarked, markIn},
	{"middleout", "markedout", "from-lport", "inport", outMiddle, outMarked, markOut},
}

type helpGroup struct {
	during, after      string // the kinds: with the help, and for good
	direction, port    string
	atFirst, afterward int // the priorities
	mark               int
}

// help adds the groups for the ports that came with a live move. have is what the database has: the help
// ends early, in the transaction that takes a right away from the VM. Else a connection that had that right
// would go on by the help.
func (want *groupRows) help(host string, uid types.UID, v VPC, moved map[string]Help, have *vpcRows) {
	for name, e := range v.Endpoints {
		if e.Place == nil || e.Place.Host != host || moved[e.Place.Attachment] == 0 {
			continue
		}
		on := moved[e.Place.Attachment] != HelpOver
		if id := have.portOf(name, e.Place.Attachment); id != "" {
			g := have.groups.ports[groupName(helpGroups[0].during, uid, "")]
			on = on && g != nil && slices.Contains(g.row.Ports, id) && !want.takesAway(have.groups, uid, name, id)
		} else {
			on = moved[e.Place.Attachment] == HelpBegins
		}
		for i, h := range helpGroups {
			if i == 1 && !want.has(groupName("limited", uid, ""), name) {
				continue
			}
			middle := fmt.Sprintf("%s == @%%s && tcp.flags[1] == 0", h.port)
			group := groupName(h.after, uid, "")
			want.add(uid, h.after, "", name, &acl{Direction: h.direction, Priority: h.afterward, Action: "allow-related",
				Match: fmt.Sprintf(middle, group) + fmt.Sprintf(" && ct.est && ct_label.label == %d", h.mark)})
			if on {
				group := groupName(h.during, uid, "")
				want.add(uid, h.during, "", name, &acl{Direction: h.direction, Priority: h.atFirst, Action: "allow-related", Label: h.mark, Match: fmt.Sprintf(middle, group)})
			}
		}
	}
}

func (r groupRows) has(group, port string) bool {
	g := r.ports[group]
	return g != nil && slices.Contains(g.members, port)
}

// takesAway says whether a port loses something that a rule in the database allows it: a rule, or an address
// of a group that the rule names. A rule that changes counts as one that goes.
func (want *groupRows) takesAway(have groupRows, uid types.UID, name, id string) bool {
	limited := groupName("limited", uid, "")
	if g := have.ports[limited]; want.has(limited, name) && (g == nil || !slices.Contains(g.row.Ports, id)) {
		return true
	}
	for group, g := range have.ports {
		if group == limited || !slices.Contains(g.row.Ports, id) || slices.ContainsFunc(helpGroups, func(h helpGroup) bool {
			return group == groupName(h.during, uid, "") || group == groupName(h.after, uid, "")
		}) {
			continue
		}
		for key, a := range g.acls {
			if !want.has(group, name) || want.ports[group].acls[key] == nil {
				return true
			}
			for set, s := range have.sets {
				if !strings.Contains(a.Match, "$"+set) {
					continue
				}
				if now := want.sets[set]; now == nil {
					return true
				} else if _, gone := differ(s.Addresses, now.Addresses); len(gone) > 0 {
					return true
				}
			}
		}
	}
	return false
}

// portOf is the UUID of the port of an attachment that is open here, or "".
func (r *vpcRows) portOf(name, attachment string) string {
	for _, s := range r.switches {
		if p := s.ports[name]; p != nil && p.Options["iface-id-ver"] == attachment {
			return p.UUID
		}
	}
	return ""
}
