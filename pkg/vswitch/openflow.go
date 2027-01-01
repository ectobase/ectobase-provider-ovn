// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package vswitch

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// What we speak of OpenFlow 1.5, which is the version that ovn-controller speaks (openflow-15.h and nicira-ext.h of Open vSwitch).
const (
	version = 6

	typeHello         = 0
	typeError         = 1
	typeEchoRequest   = 2
	typeEchoReply     = 3
	typeSetConfig     = 9
	typePacketIn      = 10
	typePacketOut     = 13
	typeFlowMod       = 14
	typeGroupMod      = 15
	typeMultipart     = 18 // and one more is the reply
	typeBarrier       = 20 // the same
	typeMeterMod      = 29
	typeBundleControl = 33
	typeBundleAdd     = 34

	headSize = 8
	maxSize  = 1<<16 - 1
)

// Kinds of a multipart request.
const (
	flowsOf       = 1
	meterStatsOf  = 9
	meterConfigOf = 10
)

// Conn is one connection to a bridge. It ends with ovs-vswitchd.
type Conn struct {
	conn net.Conn
	done chan struct{} // closed once it is over

	writing sync.Mutex
	w       *bufio.Writer

	mu      sync.Mutex
	xid     uint32
	waiting map[uint32]question
	packets chan<- message // nil: nobody wants them
	missed  uint64         // packets that nobody had the time for
}

// question is somebody who waits for answers. over is closed once nobody does any more.
type question struct {
	answers chan message
	over    chan struct{}
}

type message struct {
	kind byte
	body []byte
}

// Dial connects to a bridge at its socket.
func Dial(ctx context.Context, at string) (*Conn, error) { return dial(ctx, at, nil) }

func dial(ctx context.Context, at string, packets chan<- message) (*Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", at)
	if err != nil {
		return nil, err
	}
	c := &Conn{conn: conn, done: make(chan struct{}), w: bufio.NewWriterSize(conn, 1<<16), waiting: map[uint32]question{}, packets: packets}
	go c.read()
	err = c.send(typeHello, 0, nil)
	if err == nil && packets != nil {
		// Packets come as a whole: nothing of them stays in Open vSwitch.
		err = c.send(typeSetConfig, 0, []byte{0, 0, 0xff, 0xff})
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// Close ends it.
func (c *Conn) Close() { _ = c.conn.Close() }

func (c *Conn) alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

// read gives each message to whoever waits for it, until the connection ends.
func (c *Conn) read() {
	defer close(c.done)
	defer c.Close()
	r := bufio.NewReaderSize(c.conn, 1<<16)
	for {
		head := make([]byte, headSize)
		if _, err := io.ReadFull(r, head); err != nil {
			return
		}
		size := int(binary.BigEndian.Uint16(head[2:])) - headSize
		if size < 0 {
			return // no message of OpenFlow
		}
		m := message{head[1], make([]byte, size)}
		if _, err := io.ReadFull(r, m.body); err != nil {
			return
		}
		xid := binary.BigEndian.Uint32(head[4:])
		switch m.kind {
		case typeEchoRequest:
			go func() { _ = c.send(typeEchoReply, xid, m.body) }() // as this must not wait for Open vSwitch
		case typePacketIn:
			select {
			case c.packets <- m:
			default:
				c.mu.Lock()
				c.missed++
				c.mu.Unlock()
			}
		case typeError, typeMultipart + 1, typeBarrier + 1, typeBundleControl: // all else, such as its hello, has a number of its own, which may be that of a question
			c.mu.Lock()
			q, asked := c.waiting[xid]
			c.mu.Unlock()
			if !asked {
				continue
			}
			if m.kind == typeError {
				select {
				case q.answers <- m:
				default: // one for each flow of a bundle, and the first one is enough
				}
				continue
			}
			select { // a long list has many parts, and none may get lost
			case q.answers <- m:
			case <-q.over:
			}
		}
	}
}

func (c *Conn) send(kind byte, xid uint32, body ...[]byte) error {
	c.writing.Lock()
	defer c.writing.Unlock()
	if err := c.put(kind, xid, body...); err != nil {
		return err
	}
	err := c.w.Flush()
	if err != nil {
		c.Close() // a part of it may be out
	}
	return err
}

// put writes a message. writing is held.
func (c *Conn) put(kind byte, xid uint32, body ...[]byte) error {
	size := headSize
	for _, b := range body {
		size += len(b)
	}
	if size > maxSize {
		return fmt.Errorf("a message of %d bytes is too large for OpenFlow", size)
	}
	head := [headSize]byte{version, kind}
	binary.BigEndian.PutUint16(head[2:], uint16(size)) //nolint:gosec // as large as maxSize
	binary.BigEndian.PutUint32(head[4:], xid)
	_, err := c.w.Write(head[:])
	for _, b := range body {
		if err == nil {
			_, err = c.w.Write(b)
		}
	}
	if err != nil {
		c.Close()
	}
	return err
}

// errClosed says that Open vSwitch ended the connection.
var errClosed = errors.New("the connection to Open vSwitch ended")

// ask opens a question: next returns the answers to what is sent with xid.
func (c *Conn) ask() (xid uint32, next func(context.Context) (message, error), end func()) {
	answers, over := make(chan message, 64), make(chan struct{})
	c.mu.Lock()
	c.xid++
	xid = c.xid
	c.waiting[xid] = question{answers, over}
	c.mu.Unlock()
	next = func(ctx context.Context) (message, error) {
		select {
		case m := <-answers:
			if m.kind == typeError {
				return m, errorOf(m.body)
			}
			return m, nil
		case <-c.done:
			return message{}, errClosed
		case <-ctx.Done():
			return message{}, fmt.Errorf("open vSwitch does not answer: %w", ctx.Err())
		}
	}
	return xid, next, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.waiting, xid)
		close(over)
	}
}

// refused is an error that Open vSwitch sent: it understood us and does not want it.
type refused struct{ kind, code uint16 }

func (r refused) Error() string {
	return fmt.Sprintf("open vSwitch says the OpenFlow error %d, code %d", r.kind, r.code)
}

func errorOf(b []byte) error {
	if len(b) < 4 {
		return errors.New("open vSwitch says an OpenFlow error that is none")
	}
	return refused{binary.BigEndian.Uint16(b), binary.BigEndian.Uint16(b[2:])}
}

// Barrier returns once Open vSwitch has done all that came before it. Only the ovs-vswitchd of this connection answers.
func (c *Conn) Barrier(ctx context.Context) error {
	xid, next, end := c.ask()
	defer end()
	if err := c.send(typeBarrier, xid); err != nil {
		return err
	}
	_, err := next(ctx)
	return err
}

// list sends a multipart request, and returns what the replies have of it.
func (c *Conn) list(ctx context.Context, what uint16, request []byte) (all []byte, err error) {
	xid, next, end := c.ask()
	defer end()
	if err := c.send(typeMultipart, xid, []byte{byte(what >> 8), byte(what), 0, 0, 0, 0, 0, 0}, request); err != nil {
		return nil, err
	}
	for {
		m, err := next(ctx)
		if err != nil {
			return nil, err
		}
		if m.kind != typeMultipart+1 || len(m.body) < 8 {
			return nil, fmt.Errorf("a reply of Open vSwitch that is none: %d, %x", m.kind, m.body)
		}
		// The kind and the flags come first. One flag says that there is more.
		all = append(all, m.body[8:]...)
		if m.body[3]&1 == 0 {
			return all, nil
		}
	}
}

// each cuts the entries of a list, which begin with their size at an offset.
func each(all []byte, at, least int, f func([]byte) error) error {
	for len(all) > 0 {
		size := 0
		if len(all) >= least {
			size = int(binary.BigEndian.Uint16(all[at:]))
		}
		if size < least || size > len(all) {
			return fmt.Errorf("an entry of Open vSwitch that is none: %x", all[:min(len(all), 64)])
		}
		if err := f(all[:size]); err != nil {
			return err
		}
		all = all[size:]
	}
	return nil
}

// flowsRequest asks for flows: a cookie with the bits of mask, and a match.
func flowsRequest(cookie, mask uint64, match []byte) []byte {
	b := []byte{0xff, 0, 0, 0}            // of any table,
	b = append(b, 0xff, 0xff, 0xff, 0xff) // to any port
	b = append(b, 0xff, 0xff, 0xff, 0xff) // and group
	b = append(b, 0, 0, 0, 0)
	b = binary.BigEndian.AppendUint64(b, cookie)
	b = binary.BigEndian.AppendUint64(b, mask)
	return append(b, matchOf(match)...)
}

// HasFlowTo says whether there is a flow for what is sent to a MAC.
func (c *Conn) HasFlowTo(ctx context.Context, to net.HardwareAddr) (bool, error) {
	flows, err := c.list(ctx, flowsOf, flowsRequest(0, 0, []byte(EthDst(to))))
	return len(flows) > 0, err
}

// BandwidthMeters counts the meters for bits. Those of OVN itself count packets.
func (c *Conn) BandwidthMeters(ctx context.Context) (n int, err error) {
	all, err := c.list(ctx, meterConfigOf, allMeters)
	if err != nil {
		return 0, err
	}
	err = each(all, 0, 8, func(m []byte) error {
		if m[3]&1 != 0 { // kbit/s
			n++
		}
		return nil
	})
	return n, err
}

var allMeters = []byte{0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0}

// Flags of a bundle: a packet meets all of it or nothing, and the messages are done in their order.
const bundleFlags = 1 | 2

const (
	bundleOpen    = 0 // and one more is the reply
	bundleClose   = 2
	bundleCommit  = 4
	bundleDiscard = 6
)

// bundle has Open vSwitch do some messages in one moment, or none of them. fill calls add for each.
func (c *Conn) bundle(ctx context.Context, fill func(add func(kind byte, body []byte) error) error) error {
	// All of it has the same number, so that an error about one of the messages comes here.
	xid, next, end := c.ask()
	defer end()
	stop := context.AfterFunc(ctx, func() { _ = c.conn.SetWriteDeadline(time.Now()) })
	defer func() {
		if !stop() {
			c.Close() // as nobody can write here any more
		}
	}()
	head := binary.BigEndian.AppendUint32(nil, xid)
	say := func(what uint16) error {
		return c.send(typeBundleControl, xid, head, []byte{0, byte(what), 0, bundleFlags})
	}
	control := func(what uint16) error {
		if err := say(what); err != nil {
			return err
		}
		m, err := next(ctx)
		if err == nil && (m.kind != typeBundleControl || len(m.body) < 6 || binary.BigEndian.Uint16(m.body[4:]) != what+1) {
			err = fmt.Errorf("an answer of Open vSwitch about a bundle that is none: %d, %x", m.kind, m.body)
		}
		if err != nil && !errors.As(err, new(refused)) {
			c.Close() // nobody knows what it did
		}
		return err
	}
	if err := control(bundleOpen); err != nil {
		return err
	}
	inner := make([]byte, 0, 512)
	if err := fill(func(kind byte, body []byte) error {
		size := headSize + len(body)
		inner = append(inner[:0], head...)
		inner = append(inner, 0, 0, 0, bundleFlags, version, kind, byte(size>>8), byte(size))
		inner = binary.BigEndian.AppendUint32(inner, xid)
		c.writing.Lock() // for each one, so that packets of others get in between
		defer c.writing.Unlock()
		return c.put(typeBundleAdd, xid, inner, body)
	}); err != nil {
		c.Close() // and the bundle is gone with it
		return err
	}
	// What it refused comes before the answer to this. A commit would do all the rest.
	if err := control(bundleClose); err != nil {
		_ = say(bundleDiscard)
		return err
	}
	return control(bundleCommit)
}

// packetOut sends a packet out of a port.
func (c *Conn) packetOut(packet []byte, to Action) error {
	b := []byte{0xff, 0xff, 0xff, 0xff, byte(len(to) >> 8), byte(len(to)), 0, 0} // it has no number in a buffer
	return c.send(typePacketOut, 0, b, matchOf(InPort(controller)), []byte(to), packet)
}
