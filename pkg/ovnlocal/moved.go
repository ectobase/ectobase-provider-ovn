// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/types"
)

// The kernel's memory of the connections of a VM stays on the host that it leaves with a live move. On the new
// one, a rule judges the next packet of an open connection as if it began there: so an answer is dropped. The help
// lets the answers of TCP connections through for some minutes. What gets in or out by it is marked, and a second
// rule keeps the marked ones as long as they last. For UDP there is no such way, as nothing tells an answer from
// a first packet.
//
// An answer has no SYN, and goes to the port of a client. So who lost the right to a service of the VM does not
// get in again by the help. A VM that may send everything may have asked anybody, so it gets all answers. Any other
// one gets only those that its rules for sending allow now. And a VM with groups gives only the answers that its rules for
// what comes in allow now: else it would open the connection again by itself, as it goes on sending.

// clientPort is the first port that counts as one of a client. Linux takes 32768 to 60999 for them by default, and
// Windows and IANA those from 49152 on. Services have lower ones by far most of the time, also the NodePorts of
// Kubernetes (30000 to 32767).
const clientPort = 32768

// anAnswer is from any port, as a VM may use a high one for a service. One that is dropped has to be sure: it comes
// from the port of a service.
var anAnswer = fmt.Sprintf("tcp.dst >= %d && tcp.flags[1] == 0", clientPort)
var sureAnswer = fmt.Sprintf("ct.new && tcp.src < %d && %s", clientPort, anAnswer)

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

// The port groups of the help. These are for the minutes, beside "answers", which has the VMs of each group:
const (
	helped     = "helped"     // all
	helpedFree = "helpedfree" // those that may send everything
)

// And these for as long as the VM is here:
const (
	marked    = "marked"    // all
	markedOut = "markedout" // those that may not send everything: any other needs no mark to go on
	unasked   = "unasked"   // those that have groups and may send everything, but no answers that no rule allows
)

// help adds the groups for the ports that came with a live move. have is what the database has: the help
// ends early, in the transaction that takes a right away from the VM. Else a connection that had that right
// could go on by the help.
func (want *groupRows) help(host string, uid types.UID, v VPC, moved map[string]Help, have *vpcRows) {
	rule := func(kind, direction, port string, priority, label int, match string) *acl {
		a := &acl{Direction: direction, Priority: priority, Match: fmt.Sprintf("%s == @%s && %s", port, groupName(kind, uid, ""), match), Action: "allow-related", Label: label}
		if direction == "from-lport" {
			a.Options = afterBalancer
		}
		return a
	}
	is := func(mark int) string { return fmt.Sprintf("tcp.flags[1] == 0 && ct.est && ct_label.label == %d", mark) }
	answers := map[string]bool{} // the groups with a VM that gets the answers to their rules
	for _, name := range slices.Sorted(maps.Keys(v.Endpoints)) {
		e := v.Endpoints[name]
		if e.Place == nil || e.Place.Host != host || moved[e.Place.Attachment] == 0 {
			continue
		}
		limited := want.has(groupName("limited", uid, ""), name)
		want.add(uid, marked, "", name, rule(marked, "to-lport", "outport", inMarked, 0, is(markIn)))
		switch {
		case limited:
			want.add(uid, markedOut, "", name, rule(markedOut, "from-lport", "inport", outMarked, 0, is(markOut)))
		case !want.has(groupName("open", uid, ""), name):
			a := rule(unasked, "from-lport", "inport", outAnswer, 0, sureAnswer)
			a.Action = "drop"
			want.add(uid, unasked, "", name, a)
		}
		on := moved[e.Place.Attachment] == HelpBegins
		if id := have.portOf(name, e.Place.Attachment); id != "" {
			g := have.groups.ports[groupName(helped, uid, "")]
			on = moved[e.Place.Attachment] != HelpOver && g != nil && slices.Contains(g.row.Ports, id) && !want.takesAway(have.groups, uid, name, id)
		}
		if !on {
			continue
		}
		want.add(uid, helped, "", name)
		if !limited {
			want.add(uid, helpedFree, "", name, rule(helpedFree, "to-lport", "outport", inMiddle, markIn, anAnswer))
		}
		for _, g := range e.Groups {
			if want.has(groupName("g", uid, g), name) {
				want.add(uid, "answers", g, name)
				answers[g] = true
			}
		}
	}
	// The smallest first. For what does not fit any more there is no help.
	for _, r := range slices.Backward(want.rules) {
		if !answers[r.group] || want.room >= 0 && r.answerFlows > want.room {
			continue
		}
		if want.room >= 0 {
			want.room -= r.answerFlows
		}
		for _, a := range r.answers {
			want.ports[groupName("answers", uid, r.group)].acls[a.key()] = a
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
		// The groups that give rights are these.
		if group != groupName("open", uid, "") && group != groupName("g", uid, g.row.ExternalIDs[groupID]) || !slices.Contains(g.row.Ports, id) {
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
