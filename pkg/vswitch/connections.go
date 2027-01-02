// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package vswitch

import (
	"encoding/binary"
	"iter"
	"math"
	"net/netip"
	"strings"
)

// State is what the kernel's table of connections says about a packet, after Track.
type State uint32

// These are the bits of a State.
const (
	New         State = 1 << iota // of none yet
	Established                   // of one that is there
	Related                       // an ICMP error about one
	Answer                        // it goes the other way than the first one
	Invalid
	Tracked
)

// Is asks for a packet with all bits of is, and without those of not.
func Is(is, not State) Field {
	return field(extended, 105, binary.BigEndian.AppendUint32(nil, uint32(is)), binary.BigEndian.AppendUint32(nil, uint32(is|not)))
}

// Mark is a number that Remember wrote into the connection of a packet. Of an ICMP error it is that of the connection which it is about. It has only the bits of mask.
func Mark(value, mask uint32) Field {
	return field(extended, 107, binary.BigEndian.AppendUint32(nil, value), binary.BigEndian.AppendUint32(nil, mask))
}

// Began is the address that the first packet of a connection came from, before anything was translated. Family goes before it, and an Is that leaves out what is Invalid. It is no use for an ICMP error,
// where it is 0 more often than not.
func Began(a netip.Addr) Field {
	if a.Is4() {
		return field(extended, 120, a.AsSlice(), nil)
	}
	return field(extended, 122, a.AsSlice(), nil)
}

// These are the flags of TCP.
const (
	FIN uint16 = 1 << iota
	SYN
	RST
	_
	ACK
)

// Flags asks for a packet with all flags of is, and without those of not. Protocol goes before it, and is TCP.
func Flags(is, not uint16) Field {
	return field(basic, 42, binary.BigEndian.AppendUint16(nil, is), binary.BigEndian.AppendUint16(nil, is|not))
}

// To is what the address of a packet is changed to.
type To struct {
	Address netip.Addr
	// First to Last are the ports. 0: the packet keeps its own, unless another connection has it.
	First, Last uint16
}

// Translate says for Track what happens to addresses. The zero value does to a packet what was done to the first of its connection.
type Translate struct {
	// Source and Destination change a new connection, which Remember then keeps. At most one of them is there.
	Source, Destination *To
}

func (n Translate) action() Action {
	const source, destination = 1, 2
	flags, to := uint16(0), n.Source
	switch {
	case n.Source != nil:
		flags = source
	case n.Destination != nil:
		flags, to = destination, n.Destination
	}
	b := []byte{0, 0, byte(flags >> 8), byte(flags), 0, 0}
	if to != nil && to.Address.IsValid() {
		const min4, min6, minPort, maxPort = 1, 4, 16, 32
		b = append(b, to.Address.AsSlice()...)
		if b[5] = min4; to.Address.Is6() {
			b[5] = min6
		}
		if to.First != 0 {
			b[5] |= minPort | maxPort
			b = binary.BigEndian.AppendUint16(b, to.First)
			b = binary.BigEndian.AppendUint16(b, to.Last)
		}
	}
	const natOf = 36
	return experimenter(natOf, b)
}

// Zone says which zone of the kernel's table it is: a number, or what a register has.
type Zone struct {
	number uint16
	field  uint32
}

// ZoneOf is the one with a number.
func ZoneOf(number uint16) Zone { return Zone{number: number} }

// ZoneIn is the one whose number is in the low half of a register.
func ZoneIn(register uint8) Zone {
	const lowHalf = 0<<6 | 15 // from bit 0 on, 16 bits
	return Zone{lowHalf, extended<<16 | uint32(register)<<9 | 4}
}

// TrackAs looks a packet up in a zone, translates it, and goes on in a table.
func TrackAs(z Zone, n Translate, table uint8) Action { return track(0, z, n, table, "") }

// Remember does the same, and a new connection stays in the zone from then on, with this Mark.
//
// A packet for which the kernel has no flow goes through ovs-vswitchd, and comes here late. Meanwhile one of the other side may have begun the connection. The late one would give that its Mark, which is then
// wrong about who began. With force it begins the connection anew, as if it had been the first.
func Remember(z Zone, n Translate, mark uint32, table uint8) Action {
	return track(remember|force, z, n, table, Set(field(extended, 107, binary.BigEndian.AppendUint32(nil, mark), nil)))
}

// RememberStill is for another packet of a connection that Remember began, with a Source, and that nobody answered yet. It stays as it is, and the packet is translated like the first one. bits are some that
// its Mark has. If the connection ends just before that, a new one begins, which is not translated and has only these.
func RememberStill(z Zone, bits uint32, table uint8) Action {
	b := binary.BigEndian.AppendUint32(nil, bits)
	return track(remember, z, Translate{Source: &To{}}, table, Set(field(extended, 107, b, b)))
}

// RememberAbout is for a packet about a connection that is there, such as an ICMP error: Open vSwitch translates one that goes the way of the first packet only if it may also remember something.
func RememberAbout(z Zone, table uint8) Action { return track(remember, z, Translate{}, table, "") }

// The flags of track.
const remember, force = 1, 2

func track(flags uint16, z Zone, n Translate, table uint8, also Action) Action {
	b := binary.BigEndian.AppendUint16(nil, flags)
	b = binary.BigEndian.AppendUint32(b, z.field)
	b = binary.BigEndian.AppendUint16(b, z.number)
	return experimenter(trackOf, append(append(b, table, 0, 0, 0, 0, 0), string(n.action()+also)...))
}

// Group has several ways on, and each packet takes one of them.
type Group struct {
	ID      uint32
	Buckets []Bucket
}

// Bucket is one of the ways. All packets between two ports of two addresses take the same. Weight is how often it is this one, next to the others.
type Bucket struct {
	Weight uint16
	Do     []Action // no Goto: Resubmit goes on in another table
}

// ToGroup gives it to a group.
func ToGroup(id uint32) Action {
	return Action(binary.BigEndian.AppendUint32([]byte{0, 22, 0, 8}, id))
}

const (
	groupAdd    = 0
	groupDelete = 2
	everyGroup  = 0xfffffffc
)

// mod is the message that makes it as it is here, or takes it away.
func (g Group) mod(command uint16) []byte {
	const selects, add, addOrChange = 1, 0, 0x8000
	kind := byte(selects)
	if command == add {
		command = addOrChange
	}
	var all []byte
	for i, b := range g.Buckets {
		var do strings.Builder
		for _, a := range b.Do {
			do.WriteString(string(a))
		}
		const head, weight = 8, 8
		size := head + do.Len() + weight
		all = binary.BigEndian.AppendUint16(all, uint16(size))     //nolint:gosec // few actions
		all = binary.BigEndian.AppendUint16(all, uint16(do.Len())) //nolint:gosec // as above
		all = binary.BigEndian.AppendUint32(all, uint32(i))        //nolint:gosec // a number in a list
		all = append(all, do.String()...)
		all = append(all, 0, 0, 0, weight, byte(b.Weight>>8), byte(b.Weight), 0, 0)
	}
	b := binary.BigEndian.AppendUint16(nil, command)
	b = append(b, kind, 0)
	b = binary.BigEndian.AppendUint32(b, g.ID)
	b = binary.BigEndian.AppendUint16(b, uint16(len(all))) //nolint:gosec // put refuses what is too large
	b = append(b, 0, 0)
	b = binary.BigEndian.AppendUint32(b, math.MaxUint32) // all buckets
	b = append(b, all...)
	if command != groupDelete {
		// The kernel works out the hash of a connection, and so Open vSwitch needs a cached flow for each bucket only, and not for each connection.
		method := [16]byte{}
		copy(method[:], "dp_hash")
		b = append(b, 0xff, 0xff, 0, 40, 0, 0, 0x15, 0x4d, 0, 0, 0, 1, 0, 0, 0, 0)
		b = append(b, method[:]...)
		b = append(b, make([]byte, 8)...)
	}
	return b
}

func putGroups(all iter.Seq[Group], command uint16, add func(byte, []byte) error) error {
	if all == nil {
		return nil
	}
	for g := range all {
		if err := add(typeGroupMod, g.mod(command)); err != nil {
			return err
		}
	}
	return nil
}

// Resubmit goes on in another table, and then with the next action.
func Resubmit(table uint8) Action {
	const resubmitOf = 14
	return experimenter(resubmitOf, []byte{0xff, 0xf8, table, 0, 0, 0})
}
