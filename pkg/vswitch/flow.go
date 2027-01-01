// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package vswitch

import (
	"encoding/binary"
	"errors"
	"math/bits"
	"net"
	"net/netip"
	"strings"
)

// Kind says what a flow is for. It is the low byte of its cookie, and so we find our flows again. Kinds are those of whoever writes the bridge.
type Kind uint8

// Flow is one rule of a bridge. Two with the same table, priority and match are the same rule.
type Flow struct {
	table    uint8
	priority uint16
	cookie   uint64
	match    string
	do       string // the instructions
}

// NewFlow makes a flow. value is any number with up to 56 bits that Seen returns. Without an action it drops.
//
// A field has to come after those that it needs, as in the packet: the family before the address, the protocol before the port.
func NewFlow(table uint8, priority uint16, kind Kind, value uint64, match []Field, do ...Action) Flow {
	var acts, goes strings.Builder
	for _, a := range do {
		if a.isInstruction() {
			goes.WriteString(string(a))
		} else {
			acts.WriteString(string(a))
		}
	}
	all := goes.String()
	if acts.Len() > 0 { // they come before it goes on to another table, whatever the order here is
		all = string(append([]byte{0, 4, byte((acts.Len() + 8) >> 8), byte(acts.Len() + 8), 0, 0, 0, 0}, acts.String()...)) + all
	}
	var m strings.Builder
	for _, f := range match {
		m.WriteString(string(f))
	}
	return Flow{table, priority, value<<8 | uint64(kind), m.String(), all}
}

const (
	flowAdd          = 0
	flowDelete       = 3
	flowDeleteStrict = 4
)

// mod is the message that adds it, or takes it away.
func (f Flow) mod(command byte) []byte {
	b := make([]byte, 0, 64+len(f.match)+len(f.do))
	b = binary.BigEndian.AppendUint64(b, f.cookie)
	b = binary.BigEndian.AppendUint64(b, 0)
	b = append(b, f.table, command, 0, 0, 0, 0)
	b = binary.BigEndian.AppendUint16(b, f.priority)
	b = append(b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0)
	b = append(b, matchOf([]byte(f.match))...)
	if command != flowAdd {
		return b
	}
	return append(b, f.do...)
}

// everyFlow takes all flows away.
func everyFlow() []byte {
	b := Flow{table: 0xff}.mod(flowDelete)
	return b
}

func matchOf[T ~string | ~[]byte](fields T) []byte {
	size := 4 + len(fields)
	b := append([]byte{0, 1, byte(size >> 8), byte(size)}, fields...)
	return append(b, make([]byte, (8-size%8)%8)...)
}

// Field is what a packet has to have, or what an action writes into it.
type Field string

const (
	basic    = 0x8000
	extended = 0x0001
)

func field(class uint16, number uint8, value, mask []byte) Field {
	has := uint8(0)
	if mask != nil {
		has = 1
	}
	b := []byte{byte(class >> 8), byte(class), number<<1 | has, byte(len(value) + len(mask))}
	return Field(append(append(b, value...), mask...))
}

// Ports of a bridge that are none.
const (
	// Back is the port that a packet came from. A flow sends nothing there by its number.
	Back       uint32 = 0xfffffff8
	controller uint32 = 0xfffffffd
)

// InPort is the port that a packet came from.
func InPort(port uint32) Field {
	return field(basic, 0, binary.BigEndian.AppendUint32(nil, port), nil)
}

// EthSrc is the MAC that sent it.
func EthSrc(mac net.HardwareAddr) Field { return field(basic, 4, mac, nil) }

// EthDst is the MAC that it goes to.
func EthDst(mac net.HardwareAddr) Field { return field(basic, 3, mac, nil) }

// IPv4 and IPv6 are the families.
var (
	IPv4 = field(basic, 5, []byte{0x08, 0x00}, nil)
	IPv6 = field(basic, 5, []byte{0x86, 0xdd}, nil)
)

// Protocol is that of what is in the packet. Of a fragment too.
func Protocol(number uint8) Field { return field(basic, 10, []byte{number}, nil) }

// Source is the address that it comes from. Family goes before it.
func Source(p netip.Prefix) Field { return address(p, 11, 26) }

// Destination is the address that it goes to. Family goes before it.
func Destination(p netip.Prefix) Field { return address(p, 12, 27) }

func address(p netip.Prefix, four, six uint8) Field {
	number := four
	if p.Addr().Is6() {
		number = six
	}
	var mask []byte
	if !p.IsSingleIP() {
		mask = net.CIDRMask(p.Bits(), p.Addr().BitLen())
	}
	return field(basic, number, p.Masked().Addr().AsSlice(), mask)
}

// Family is that of an address.
func Family(a netip.Addr) Field {
	if a.Is4() {
		return IPv4
	}
	return IPv6
}

// The protocols with a port.
const (
	TCP uint8 = 6
	UDP uint8 = 17
)

// SourcePort is the port that it comes from, with the bits of mask. Protocol goes before it, and is TCP or UDP.
func SourcePort(protocol uint8, port, mask uint16) Field { return portOf(protocol, 0, port, mask) }

// DestinationPort is the port that it goes to, in the same way.
func DestinationPort(protocol uint8, port, mask uint16) Field {
	return portOf(protocol, 1, port, mask)
}

func portOf(protocol, side uint8, port, mask uint16) Field {
	number := 13 + side
	if protocol == UDP {
		number = 15 + side
	}
	var m []byte
	if mask != 0xffff {
		m = binary.BigEndian.AppendUint16(nil, mask)
	}
	return field(basic, number, binary.BigEndian.AppendUint16(nil, port&mask), m)
}

// The protocols of ICMP.
const (
	ICMP   uint8 = 1
	ICMPv6 uint8 = 58
	// FragmentHeader is what a later part of a packet of IPv6 has as its protocol, whatever it is a part of.
	FragmentHeader uint8 = 44
)

// ICMPType is what an ICMP packet is. Protocol goes before it. A later fragment has 0.
func ICMPType(protocol, is uint8) Field {
	number := uint8(19)
	if protocol == ICMPv6 {
		number = 29
	}
	return field(basic, number, []byte{is}, nil)
}

// Fragment is any part of a packet that was cut, LaterFragment any but the first, which alone has the ports.
var (
	Fragment      = field(extended, 26, []byte{1}, []byte{1})
	LaterFragment = field(extended, 26, []byte{3}, []byte{3})
)

// Register is a number that an earlier table wrote. There are 16.
func Register(number uint8, value uint32) Field {
	return field(extended, number, binary.BigEndian.AppendUint32(nil, value), nil)
}

// Action is what is done with a packet.
type Action string

// isInstruction: it goes beside the list of actions, and not into it.
func (a Action) isInstruction() bool { return strings.HasPrefix(string(a), "\x00\x01\x00\x08") }

// Output sends it out of a port.
func Output(port uint32) Action { return output(port, 0) }

// ToAgent gives all of it to whoever opened the bridge.
func ToAgent() Action { return output(controller, 0xffff) }

func output(port uint32, most uint16) Action {
	b := binary.BigEndian.AppendUint32([]byte{0, 0, 0, 16}, port)
	b = binary.BigEndian.AppendUint16(b, most)
	return Action(append(b, 0, 0, 0, 0, 0, 0))
}

// Set writes a field.
func Set(f Field) Action {
	size := 4 + len(f)
	all := (size + 7) / 8 * 8
	b := append([]byte{0, 25, byte(all >> 8), byte(all)}, f...)
	return Action(append(b, make([]byte, all-size)...))
}

// CopyPort writes the bits of mask of the port that Source or DestinationPort names into a register. What Open vSwitch remembers then is for all ports with these bits, as with a
// flow that has the mask itself. The protocol has to be known.
func CopyPort(of func(protocol uint8, port, mask uint16) Field, protocol uint8, mask uint16, register uint8) Action {
	low := bits.TrailingZeros16(mask)
	b := []byte{0, 28, 0, 24, 0, byte(16 - low), 0, byte(low), 0, byte(low), 0, 0} // how many bits, and from where on in each
	b = append(b, of(protocol, 0, 0xffff)[:4]...)
	b = append(b, Register(register, 0)[:4]...)
	return Action(append(b, 0, 0, 0, 0))
}

// Goto goes on in a later table, after all other actions.
func Goto(table uint8) Action { return Action([]byte{0, 1, 0, 8, table, 0, 0, 0}) }

// Limit drops what is more than a meter lets through.
func Limit(meter uint32) Action {
	return Action(binary.BigEndian.AppendUint32([]byte{0, 29, 0, 8}, meter))
}

// The actions that only Open vSwitch has.
const (
	noteOf  = 8
	trackOf = 35
)

func experimenter(what uint8, body []byte) Action {
	size := 10 + len(body)
	all := (size + 7) / 8 * 8
	b := append([]byte{0xff, 0xff, byte(all >> 8), byte(all), 0, 0, 0x23, 0x20, 0, what}, body...)
	return Action(append(b, make([]byte, all-size)...))
}

// Note does nothing. Seen returns it, so a flow can say something about all of them.
func Note(text string) Action { return experimenter(noteOf, []byte(text)) }

// Track looks a packet up in a zone of the kernel's table of connections, which puts fragments together for that, and goes on in a table. It remembers nothing.
func Track(zone uint16, table uint8) Action {
	b := []byte{0, 0, 0, 0, 0, 0, byte(zone >> 8), byte(zone), table, 0, 0, 0, 0, 0}
	return experimenter(trackOf, b)
}

// Match is what the packets of a flow have to have.
type Match []byte

// Address is that which Source or Destination wrote, without a prefix.
func (m Match) Address(of func(netip.Prefix) Field) (a netip.Addr, ok bool) {
	for _, any := range []netip.Addr{netip.IPv4Unspecified(), netip.IPv6Unspecified()} {
		want := of(netip.PrefixFrom(any, any.BitLen()))[:4]
		for b := []byte(m); len(b) >= 4 && 4+int(b[3]) <= len(b); b = b[4+int(b[3]):] {
			if string(b[:4]) == string(want) {
				return netip.AddrFromSlice(b[4 : 4+int(b[3])])
			}
		}
	}
	return a, false
}

// Register is the value that a register has to have.
func (m Match) Register(number uint8) (value uint32, ok bool) {
	want := Register(number, 0)[:4]
	for b := []byte(m); len(b) >= 4 && 4+int(b[3]) <= len(b); b = b[4+int(b[3]):] {
		if string(b[:4]) == string(want) {
			return binary.BigEndian.Uint32(b[4:]), true
		}
	}
	return 0, false
}

// Seen is a flow as the bridge has it.
type Seen struct {
	Match   Match
	Value   uint64 // as NewFlow got it
	Packets uint64
	Note    string
}

const seenHead = 24

// seenIn reads an entry of the list of flows.
func seenIn(b []byte) (s Seen, err error) {
	s.Value = binary.BigEndian.Uint64(b[16:]) >> 8
	rest, ok := after(b[seenHead:]) // the match
	if !ok {
		return s, errNoFlow
	}
	s.Match = Match(b[seenHead+4 : seenHead+int(binary.BigEndian.Uint16(b[seenHead+2:]))])
	numbers, ok := rest, len(rest) >= 4
	if ok {
		rest, ok = after(rest)
	}
	if !ok {
		return s, errNoFlow
	}
	for n := numbers[4:binary.BigEndian.Uint16(numbers[2:])]; len(n) >= 4; {
		const counters, packets = 0x8002, 4
		size := 4 + int(n[3])
		if size > len(n) {
			return s, errNoFlow
		}
		if binary.BigEndian.Uint16(n) == counters && n[2]>>1 == packets && size == 12 {
			s.Packets = binary.BigEndian.Uint64(n[4:])
		}
		n = n[size:]
	}
	err = each(rest, 2, 8, func(i []byte) error {
		if i[1] != 4 {
			return nil
		}
		return each(i[8:], 2, 8, func(a []byte) error {
			if strings.HasPrefix(string(a), "\xff\xff") && len(a) >= 10 && string(a[4:10]) == "\x00\x00\x23\x20\x00\x08" {
				s.Note = strings.TrimRight(string(a[10:]), "\x00")
			}
			return nil
		})
	})
	return s, err
}

// after skips a part that has its size at 2, and is filled up to 8 bytes.
func after(b []byte) ([]byte, bool) {
	if len(b) < 4 {
		return nil, false
	}
	size := int(binary.BigEndian.Uint16(b[2:]))
	size = (size + 7) / 8 * 8
	if size < 4 || size > len(b) {
		return nil, false
	}
	return b[size:], true
}

var errNoFlow = errors.New("a flow of Open vSwitch that is none")
