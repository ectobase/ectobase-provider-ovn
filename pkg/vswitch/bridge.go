// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package vswitch writes the flows of our own bridges in Open vSwitch. OVN writes those of br-int, and the bridges themselves are made by pkg/ovnlocal.
//
// Open vSwitch forgets all flows when it starts again. So whoever writes a bridge says what all of it is, and the Bridge writes that anew on each new connection.
package vswitch

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/go-logr/logr"
)

// Rules are all that a bridge does.
type Rules struct {
	Flows  iter.Seq[Flow]
	Meters []Meter
	Groups iter.Seq[Group] // nil: the bridge never has any
}

// Change is what makes the rules of the last Write those of this one.
type Change struct {
	Gone, Added iter.Seq[Flow]
	// Meters are all that there are now.
	Meters []Meter
	// NewGroups are those that are new or different, and GoneGroups those that no flow names any more. nil: none.
	NewGroups, GoneGroups iter.Seq[Group]
}

// Meter drops what is more than Rate packets a second. What its number means must not change while flows use it.
type Meter struct{ ID, Rate uint32 }

// Packet is one that a flow gave to us (ToAgent).
type Packet struct {
	In   uint32 // the port that it came from
	Kind Kind   // of the flow
	Data []byte // from its Ethernet header on
}

// Bridge is one of ours.
type Bridge struct {
	dir, name string
	log       logr.Logger
	stop      context.CancelFunc
	over      sync.WaitGroup
	packets   chan message // nil: nobody wants them

	// turn is held by whoever writes.
	turn chan struct{}
	all  func() Rules // the last Write. nil: none yet

	mu     sync.Mutex
	conn   *Conn
	news   chan struct{} // closed when conn is another one
	has    *Conn         // the connection on which the bridge got all of the last Write. nil: none
	passes *Conn         // the same for that Write or an earlier one: until all of the next one is there, those count
	missed uint64        // of the connections before
}

// connectEvery is how long it waits before it tries again, and awayAfter how long a Write waits for a connection: who calls it may have more to do.
const connectEvery, awayAfter = 50 * time.Millisecond, time.Second

// ErrAway says that there is no connection to Open vSwitch. After a Write that says so, the bridge gets the flows of that one as soon as there is a connection.
var ErrAway = errors.New("there is no connection to Open vSwitch")

// Open begins to connect to a bridge, which does not have to be there yet. dir is where the sockets of Open vSwitch are. packets gets those of ToAgent, one at a time. What it has no time for is dropped.
func Open(dir, name string, packets func(Packet), log logr.Logger) *Bridge {
	ctx, stop := context.WithCancel(context.Background())
	b := &Bridge{dir: dir, name: name, log: log.WithValues("bridge", name), stop: stop, turn: make(chan struct{}, 1), news: make(chan struct{})}
	if packets != nil {
		b.packets = make(chan message, 1000)
		b.over.Go(func() {
			for {
				select {
				case m := <-b.packets:
					if p, ok := packetIn(m.body); ok {
						packets(p)
					}
				case <-ctx.Done():
					return
				}
			}
		})
	}
	b.over.Go(func() { b.keep(ctx) })
	return b
}

// Close ends the connection. The bridge goes on by its flows.
func (b *Bridge) Close() {
	b.stop()
	b.over.Wait()
}

// keep connects, and again after each end of a connection. Each new one gets all of the last Write.
func (b *Bridge) keep(ctx context.Context) {
	for ctx.Err() == nil {
		c, err := dial(ctx, SocketOf(b.dir, b.name), b.packets)
		if err != nil {
			select {
			case <-ctx.Done():
			case <-time.After(connectEvery):
			}
			continue
		}
		b.mu.Lock()
		b.conn = c
		close(b.news)
		b.news = make(chan struct{})
		b.mu.Unlock()
		if err := b.again(ctx, c); err != nil && ctx.Err() == nil {
			b.log.Error(err, "writing everything anew") // the next Write does it
		}
		select {
		case <-c.done:
		case <-ctx.Done():
			c.Close()
			<-c.done
		}
		b.mu.Lock()
		b.conn, b.has, b.passes = nil, nil, nil
		b.missed += c.missed
		b.mu.Unlock()
	}
}

// SocketOf is where a bridge speaks OpenFlow.
func SocketOf(dir, bridge string) string { return filepath.Join(dir, bridge+".mgmt") }

func (b *Bridge) take(ctx context.Context) error {
	select {
	case b.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *Bridge) again(ctx context.Context, c *Conn) error {
	if err := b.take(ctx); err != nil {
		return err
	}
	defer func() { <-b.turn }()
	if b.all == nil || b.holder() == c { // a Write was faster
		return nil
	}
	began := time.Now()
	if err := b.whole(ctx, c); err != nil {
		return err
	}
	b.log.Info("the bridge has all flows again", "took", time.Since(began))
	return nil
}

// holder is the connection that has the last Write, if it still is there.
func (b *Bridge) holder() *Conn {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.has == nil || !b.has.alive() {
		return nil
	}
	return b.has
}

// now is the connection, once there is one.
func (b *Bridge) now(ctx context.Context) (*Conn, error) {
	for {
		b.mu.Lock()
		c, news := b.conn, b.news
		b.mu.Unlock()
		if c != nil && c.alive() {
			return c, nil
		}
		select {
		case <-news:
		case <-time.After(connectEvery): // c ended, and keep does not know yet
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: %s: %w", ErrAway, b.name, ctx.Err())
		}
	}
}

// Write makes the bridge do what all says. Each packet meets the flows of before or the new ones. If the bridge has those of the last Write, it gets only
// the change, which has to lead to the same. change is nil if the caller does not know what the last Write was: then it gets everything. all is called again, also while nobody writes, and so must not use anything that changes.
//
// When it returns, new packets go by the new flows. Settled says when all do.
func (b *Bridge) Write(ctx context.Context, all func() Rules, change *Change) error {
	if err := b.take(ctx); err != nil {
		return err
	}
	defer func() { <-b.turn }()
	b.all = all
	has := b.holder()
	// Whatever happens now: nobody may take this for done.
	b.mu.Lock()
	b.has = nil
	b.mu.Unlock()
	if has != nil && change != nil {
		return b.change(ctx, has, *change)
	}
	soon, cancel := context.WithTimeout(ctx, awayAfter)
	defer cancel()
	c, err := b.now(soon)
	if err != nil {
		return err
	}
	return b.whole(ctx, c)
}

func (b *Bridge) whole(ctx context.Context, c *Conn) error {
	rules := b.all()
	return b.bring(ctx, c, rules.Meters, func(add func(byte, []byte) error) error {
		if err := add(typeFlowMod, everyFlow()); err != nil {
			return err
		}
		if rules.Groups != nil {
			if err := add(typeGroupMod, Group{ID: everyGroup}.mod(groupDelete)); err != nil {
				return err
			}
			if err := putGroups(rules.Groups, groupAdd, add); err != nil {
				return err
			}
		}
		return put(rules.Flows, flowAdd, add)
	})
}

func (b *Bridge) change(ctx context.Context, c *Conn, change Change) error {
	return b.bring(ctx, c, change.Meters, func(add func(byte, []byte) error) error {
		if err := putGroups(change.NewGroups, groupAdd, add); err != nil {
			return err
		}
		if err := put(change.Gone, flowDeleteStrict, add); err != nil {
			return err
		}
		if err := put(change.Added, flowAdd, add); err != nil {
			return err
		}
		return putGroups(change.GoneGroups, groupDelete, add) // the flows of a group go with it
	})
}

func put(all iter.Seq[Flow], command byte, add func(byte, []byte) error) error {
	if all == nil {
		return nil
	}
	for f := range all {
		if err := add(typeFlowMod, f.mod(command)); err != nil {
			return err
		}
	}
	return nil
}

// bring writes flows, and the meters beside them: Open vSwitch takes no meters in a bundle. So new ones come before the flows, and old ones go after them, as
// the flows of a meter go with it.
func (b *Bridge) bring(ctx context.Context, c *Conn, meters []Meter, flows func(func(byte, []byte) error) error) error {
	have, err := c.meters(ctx)
	if err != nil {
		return err
	}
	for _, m := range meters {
		if rate, there := have[m.ID]; !there {
			err = c.meter(0, m)
		} else if rate != m.Rate {
			err = c.meter(1, m)
		}
		if err != nil {
			return err
		}
		delete(have, m.ID)
	}
	if err := c.Barrier(ctx); err != nil { // an error about a meter shows in the flows that name it
		return err
	}
	if err := c.bundle(ctx, flows); err != nil {
		return fmt.Errorf("the flows of %s: %w", b.name, err)
	}
	for _, id := range slices.Sorted(maps.Keys(have)) {
		if err := c.meter(2, Meter{ID: id}); err != nil {
			return err
		}
	}
	if len(have) > 0 {
		if err := c.Barrier(ctx); err != nil {
			return err
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.has, b.passes = c, c
	return nil
}

// Adopt takes the flows that a bridge has for those of a Write: somebody before us wrote them. So they are written again if Open vSwitch starts again. It fails if the bridge
// started again after read began, which reads what it has.
func (b *Bridge) Adopt(ctx context.Context, read func() (func() Rules, error)) error {
	if err := b.take(ctx); err != nil {
		return err
	}
	defer func() { <-b.turn }()
	c, err := b.now(ctx)
	if err != nil {
		return err
	}
	all, err := read()
	if err != nil || all == nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.conn != c || !c.alive() {
		return fmt.Errorf("%s started again meanwhile", b.name)
	}
	b.all, b.has, b.passes = all, c, c
	return nil
}

// There says whether the bridge has all of the last Write. Who changes flows of it is on their own.
func (b *Bridge) There() bool { return b.holder() != nil }

// Passes says whether the bridge has all of some Write, and does not wait for one that is on its way.
func (b *Bridge) Passes() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.passes != nil && b.passes.alive()
}

// Has says whether the bridge has a flow of a kind. It asks by a connection of its own: on the other one the answer comes after all that is just written.
func (b *Bridge) Has(ctx context.Context, kind Kind) (bool, error) {
	c, err := Dial(ctx, SocketOf(b.dir, b.name))
	if err != nil {
		return false, err
	}
	defer c.Close()
	flows, err := c.list(ctx, flowsOf, flowsRequest(uint64(kind), 0xff, nil))
	return len(flows) > 0, err
}

// Settled returns once no packet goes by flows from before the last Write. It fails if the bridge does not have all of that, or if Open vSwitch
// started again meanwhile: what the datapath remembers then is from before.
func (b *Bridge) Settled(ctx context.Context) error {
	c := b.holder()
	if c == nil {
		return fmt.Errorf("%s does not have all flows", b.name)
	}
	if err := Rounds(ctx, b.dir); err != nil {
		return err
	}
	// The rounds were those of any ovs-vswitchd. This one only answers if it still is the same.
	if err := c.Barrier(ctx); err != nil {
		return err
	}
	if b.holder() != c {
		return fmt.Errorf("%s does not have all flows any more", b.name)
	}
	return nil
}

// Flows are those of a kind that the bridge has.
func (b *Bridge) Flows(ctx context.Context, kind Kind) (all []Seen, err error) {
	c, err := b.now(ctx)
	if err != nil {
		return nil, err
	}
	entries, err := c.list(ctx, flowsOf, flowsRequest(uint64(kind), 0xff, nil))
	if err != nil {
		return nil, err
	}
	err = each(entries, 0, seenHead+8, func(e []byte) error {
		s, err := seenIn(e)
		all = append(all, s)
		return err
	})
	return all, err
}

// Dropped counts what each meter dropped.
func (b *Bridge) Dropped(ctx context.Context) (map[uint32]uint64, error) {
	c, err := b.now(ctx)
	if err != nil {
		return nil, err
	}
	all, err := c.list(ctx, meterStatsOf, allMeters)
	if err != nil {
		return nil, err
	}
	n := map[uint32]uint64{}
	const head = 40 // and then the packets that its band dropped
	return n, each(all, 4, head, func(m []byte) error {
		for at := head; at+16 <= len(m); at += 16 {
			n[binary.BigEndian.Uint32(m)] += binary.BigEndian.Uint64(m[at:])
		}
		return nil
	})
}

// Missed counts the packets for us that were dropped here, as we had no time for them.
func (b *Bridge) Missed() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := b.missed
	if b.conn != nil {
		b.conn.mu.Lock()
		defer b.conn.mu.Unlock()
		n += b.conn.missed
	}
	return n
}

// Send sends a packet out of a port.
func (b *Bridge) Send(packet []byte, port uint32) error { return b.SendBy(packet, Output(port)) }

// SendBy does something with a packet, as a flow would.
func (b *Bridge) SendBy(packet []byte, do ...Action) error {
	b.mu.Lock()
	c := b.conn
	b.mu.Unlock()
	if c == nil {
		return errors.New("there is no connection to Open vSwitch")
	}
	return c.packetOut(packet, Action(slices.Concat(bytesOf(do)...)))
}

func bytesOf(all []Action) (b [][]byte) {
	for _, a := range all {
		b = append(b, []byte(a))
	}
	return b
}

// packetIn reads what Open vSwitch sent with a packet.
func packetIn(b []byte) (p Packet, ok bool) {
	const head = 16
	if len(b) < head {
		return p, false
	}
	p.Kind = Kind(b[15])
	rest, ok := after(b[head:])
	if !ok || len(rest) < 2 {
		return p, false
	}
	fields := b[head+4 : head+int(binary.BigEndian.Uint16(b[head+2:]))]
	p.Data = rest[2:]
	for len(fields) >= 4 {
		size := 4 + int(fields[3])
		if size > len(fields) {
			return p, false
		}
		if string(fields[:4]) == string(InPort(0)[:4]) {
			p.In = binary.BigEndian.Uint32(fields[4:])
		}
		fields = fields[size:]
	}
	return p, p.In != 0
}

// meters are those that a bridge has, with their rates.
func (c *Conn) meters(ctx context.Context) (map[uint32]uint32, error) {
	all, err := c.list(ctx, meterConfigOf, allMeters)
	if err != nil {
		return nil, err
	}
	n := map[uint32]uint32{}
	return n, each(all, 0, 8, func(m []byte) error {
		n[binary.BigEndian.Uint32(m[4:])] = 0
		if len(m) >= 16 {
			n[binary.BigEndian.Uint32(m[4:])] = binary.BigEndian.Uint32(m[12:])
		}
		return nil
	})
}

// meter adds (0), changes (1) or deletes (2) one.
func (c *Conn) meter(command byte, m Meter) error {
	const perPacket, burst, counts, drop = 2, 4, 8, 1
	b := []byte{0, command, 0, perPacket | burst | counts}
	b = binary.BigEndian.AppendUint32(b, m.ID)
	if command != 2 {
		b = append(b, 0, drop, 0, 16)
		b = binary.BigEndian.AppendUint32(b, m.Rate)
		b = binary.BigEndian.AppendUint32(b, m.Rate) // in one moment as many as in a second
		b = append(b, 0, 0, 0, 0)
	}
	return c.send(typeMeterMod, 0, b)
}
