// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package vswitchtest is an ovs-vswitchd for tests: it takes flows and meters, and passes on no packet. make test-ovn has the real one.
package vswitchtest

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// Switch is one bridge.
type Switch struct {
	// Dir is where its sockets are.
	Dir string

	t      *testing.T
	bridge string

	mu     sync.Mutex
	flows  map[string]string // by table, priority and match: the cookie and the instructions
	groups map[uint32]string
	meters map[uint32]uint32
	conns  map[net.Conn]bool
	sizes  []int

	// Open is called before a bundle is opened, Commit before one is done, and Round before the end of a round. All are for a test that wants something to happen there.
	Open, Commit, Round func()
	// Refuse says whether it refuses a flow with this cookie, or a group (kind 15) with this number, as Open vSwitch does with one that it does not understand.
	Refuse func(kind byte, which uint64) bool

	openFlowAt net.Listener
}

// New starts one.
func New(t *testing.T, bridge string) *Switch {
	dir, err := os.MkdirTemp("", "ovs") // the name of a socket has to be short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	s := &Switch{Dir: dir, t: t, bridge: bridge, flows: map[string]string{}, groups: map[uint32]string{}, meters: map[uint32]uint32{}, conns: map[net.Conn]bool{}}
	if err := os.WriteFile(filepath.Join(s.Dir, "ovs-vswitchd.pid"), []byte("7\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.serve("ovs-vswitchd.7.ctl", s.control)
	s.openFlowAt = s.serve(bridge+".mgmt", s.openFlow)
	return s
}

func (s *Switch) serve(name string, f func(net.Conn)) net.Listener {
	l, err := net.Listen("unix", filepath.Join(s.Dir, name))
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				f(c)
			}()
		}
	}()
	return l
}

func (s *Switch) control(c net.Conn) {
	var q struct{ Method string }
	if json.NewDecoder(c).Decode(&q) != nil {
		return
	}
	s.mu.Lock()
	round := s.Round
	s.mu.Unlock()
	if q.Method == "revalidator/wait" && round != nil {
		round()
	}
	_ = json.NewEncoder(c).Encode(map[string]any{"id": 0, "result": map[string]string{
		"upcall/show": "system@ovs-system:\n  flows         : (current 6) (avg 3) (max 8) (limit 200000)\n  dump duration : 1ms\n  ufid enabled : true\n\n  10: (keys 6)\n",
		"dpctl/show":  "system@ovs-system:\n  lookups: hit:90 missed:7 lost:2\n  flows: 6\n  masks: hit:120 total:3 hit/pkt:1.24\n  port 0: ovs-system (internal)\n",
	}[q.Method], "error": nil})
}

// Restart ends all connections and forgets everything, as Open vSwitch does.
func (s *Switch) Restart() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flows, s.groups, s.meters = map[string]string{}, map[uint32]string{}, map[uint32]uint32{}
	for c := range s.conns {
		_ = c.Close()
	}
}

// Away ends it, until back is called. Then it has forgotten everything.
func (s *Switch) Away() (back func()) {
	_ = s.openFlowAt.Close()
	s.Restart()
	return func() { s.openFlowAt = s.serve(s.bridge+".mgmt", s.openFlow) }
}

// Do runs f while nothing else happens here. It may change Open, Commit, Round and Refuse.
func (s *Switch) Do(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

// Flows are those that it has, as one text each, in a fixed order. Its meters and groups are among them.
func (s *Switch) Flows() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []string
	for k, v := range s.flows {
		all = append(all, fmt.Sprintf("table %d, priority %d, match %x: %x", k[0], binary.BigEndian.Uint16([]byte(k[1:])), k[3:], v))
	}
	for id, rate := range s.meters {
		all = append(all, fmt.Sprintf("meter %d: %d", id, rate))
	}
	for id, g := range s.groups {
		all = append(all, fmt.Sprintf("group %d: %x", id, g))
	}
	return slices.Sorted(slices.Values(all))
}

// Bundles are the numbers of changes in each bundle so far.
func (s *Switch) Bundles() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.sizes)
}

// openFlow answers a connection.
func (s *Switch) openFlow(c net.Conn) {
	s.mu.Lock()
	s.conns[c] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.conns, c)
	}()
	var bundle [][]byte
	say := func(kind byte, xid, body []byte) {
		_, _ = c.Write(slices.Concat([]byte{6, kind, byte((8 + len(body)) >> 8), byte(8 + len(body))}, xid, body))
	}
	say(0, []byte{0, 0, 0, 1}, nil) // it says hello with a number of its own, which may be that of a question
	for {
		head := make([]byte, 8)
		if _, err := io.ReadFull(c, head); err != nil {
			return
		}
		body := make([]byte, int(binary.BigEndian.Uint16(head[2:]))-8)
		if _, err := io.ReadFull(c, body); err != nil {
			return
		}
		xid := head[4:]
		switch head[1] {
		case 18: // multipart: the flows, and the meters, which have no more than their rate
			var all []byte
			switch body[1] {
			case 1:
				for _, f := range s.seen(binary.BigEndian.Uint64(body[24:]), binary.BigEndian.Uint64(body[32:])) {
					say(19, xid, slices.Concat(body[:2], []byte{0, 1, 0, 0, 0, 0}, f)) // one each, and there is more
				}
			case 10:
				s.mu.Lock()
				for id, rate := range s.meters {
					m := binary.BigEndian.AppendUint32([]byte{0, 24, 0, 2}, id)
					m = binary.BigEndian.AppendUint32(append(m, 0, 1, 0, 16), rate)
					all = append(append(all, m...), make([]byte, 8)...)
				}
				s.mu.Unlock()
			}
			say(19, xid, slices.Concat(body[:2], make([]byte, 6), all))
		case 20:
			say(21, xid, nil)
		case 29:
			s.mu.Lock()
			if id := binary.BigEndian.Uint32(body[4:]); body[1] == 2 {
				delete(s.meters, id)
			} else {
				s.meters[id] = binary.BigEndian.Uint32(body[12:])
			}
			s.mu.Unlock()
		case 33:
			s.mu.Lock()
			before := map[byte]func(){0: s.Open, 4: s.Commit}[body[5]]
			s.mu.Unlock()
			if before != nil {
				before()
			}
			switch body[5] {
			case 0, 6: // open and discard
				bundle = nil
			case 4:
				s.commit(c, bundle)
			}
			say(33, xid, slices.Concat(body[:5], []byte{body[5] + 1}, body[6:8]))
		case 34:
			s.mu.Lock()
			refuse := s.Refuse
			s.mu.Unlock()
			m := body[8:]
			which := binary.BigEndian.Uint64(m[8:])
			if m[1] == 15 {
				which &= 0xffffffff
			}
			if refuse != nil && refuse(m[1], which) { // the rest of the bundle stays
				say(1, xid, []byte{0, 5, 0, 0})
			} else {
				bundle = append(bundle, m)
			}
		}
	}
}

// seen are the flows with a cookie, as Open vSwitch lists them.
func (s *Switch) seen(cookie, mask uint64) (all [][]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.flows {
		if (binary.BigEndian.Uint64([]byte(v))^cookie)&mask != 0 {
			continue
		}
		match := inPairs([]byte(k[3:]))
		f := append(make([]byte, 16), v[:8]...)
		f = append(f, 0, 1, byte((len(match)+4)>>8), byte(len(match)+4))
		f = append(f, match...)
		f = append(f, make([]byte, (8-len(f)%8)%8)...)
		f = append(f, 0, 0, 0, 4, 0, 0, 0, 0) // it counted nothing
		f = append(f, v[8:]...)
		binary.BigEndian.PutUint16(f, uint16(len(f))) //nolint:gosec // it came in one message
		all = append(all, f)
	}
	return all
}

// inPairs has two registers of a match in one field, as Open vSwitch says them, however they were written.
func inPairs(match []byte) (all []byte) {
	pairs := map[byte][]byte{}
	for len(match) > 0 {
		f := match[:4+int(match[3])]
		match = match[len(f):]
		register := f[2] >> 1
		if f[0] != 0 || f[1] != 1 || register > 15 {
			all = append(all, f...)
			continue
		}
		p := pairs[register/2]
		if p == nil {
			p = make([]byte, 16)
			pairs[register/2] = p
		}
		at := register % 2 * 4
		copy(p[at:], f[4:8])
		copy(p[8+at:], "\xff\xff\xff\xff")
	}
	for n, p := range pairs {
		all = append(append(all, 0x80, 1, n<<1|1, 16), p...)
	}
	return all
}

func (s *Switch) commit(c net.Conn, all [][]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.conns[c] {
		return
	}
	flows, groups := maps.Clone(s.flows), maps.Clone(s.groups)
	// names finds the groups that a flow goes to.
	names := func(flow string) (ids []uint32) {
		for {
			_, rest, more := strings.Cut(flow, "\x00\x16\x00\x08")
			if !more || len(rest) < 4 {
				return ids
			}
			ids, flow = append(ids, binary.BigEndian.Uint32([]byte(rest))), rest[4:]
		}
	}
	for _, m := range all {
		kind := m[1]
		m = m[8:]
		if kind == 15 {
			id, command := binary.BigEndian.Uint32(m[4:]), binary.BigEndian.Uint16(m)
			for k, f := range flows {
				if command == 2 && slices.ContainsFunc(names(f), func(n uint32) bool { return n == id || id == 0xfffffffc }) {
					s.t.Errorf("the group %d goes, and a flow names it: %x", id, k)
				}
			}
			switch {
			case command == 2 && id == 0xfffffffc:
				clear(groups)
			case command == 2:
				delete(groups, id)
			default:
				groups[id] = string(m[16:])
			}
			continue
		}
		const head = 40
		size := int(binary.BigEndian.Uint16(m[head+2:]))
		key := string(m[16]) + string(m[22:24]) + string(m[head+4:head+size])
		switch m[17] {
		case 0:
			flows[key] = string(m[:8]) + string(m[head+(size+7)/8*8:])
			for _, id := range names(flows[key]) {
				if _, there := groups[id]; !there {
					s.t.Errorf("a flow names the group %d, which is not there", id)
				}
			}
		case 3:
			clear(flows)
		case 4:
			if _, there := flows[key]; !there {
				s.t.Errorf("a flow goes that is not there: %x", key)
			}
			delete(flows, key)
		}
	}
	s.flows, s.groups = flows, groups
	s.sizes = append(s.sizes, len(all))
}
