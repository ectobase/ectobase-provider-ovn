// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// carry is a client and a server in the guests of make test-hosts and make test-forwarders, whose open TCP connections can go on in another
// VM that has the same addresses: as in a live move, which the disks of make test-hosts cannot do. The kernel gives the state
// of a socket out, and takes it in again (TCP_REPAIR, made for CRIU). Neither side sends anything for that.
//
//	carry serve PORT NAME             answers with NAME: to each connection at once and to each line, and to each UDP packet
//	                                  with - for NAME: with the address and port of who asks
//	carry who ADDRESS PORT FIRST N    says who answers N connections and N packets, from the ports FIRST and following
//	carry open ADDRESS PORT FIRST N   opens N connections, and keeps them
//	carry freeze                      has the process of serve or open end, and prints its connections: none of them is closed
//	carry thaw FILE [PORT NAME]       goes on with the connections in the file: as open, or as serve
//	carry ask                         has open send a line on each connection, and says who answers
//	carry push                        has serve send a line on each connection that it was given by thaw
//	carry heard                       says from whom open got a line without asking for it
//	carry late PORT SECONDS           answers each UDP packet with what is in it, and says the same again every 0.2 s for so long
//	carry named ADDRESS PORT FIRST N NAME   sends NAME from N UDP ports each second. NAME has to be all that comes back
//	carry names                       says how many answers named got, and which others than its own
//	carry beat ADDRESS PORT           sends a UDP packet every 10 ms, from one port
//	carry new ADDRESS PORT LISTEN [MS]  sends one every 50 ms, or MS, each from another port, and hears at the port LISTEN what beat sends
//	carry gap                         has new end, and say for how long it heard nothing from beat, and for how long nobody answered. Of all it asked, so many
//	                                  had no answer, within so many ms from the first of these to the last
//	carry flood ADDRESS PORT SECONDS RATE  sends so many UDP packets a second, from random addresses of 198.18.0.0/15
//
// Of each that is told something by another one, only one can run at a time, or CARRY names another socket for it.
package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	controlNamed = "/tmp/carry-named" // the socket of named, which runs beside the others
	patience     = 3 * time.Second
	beat         = 10 * time.Millisecond
	// Two of them for half a minute, for which a connection counts, stay below the 2000 connections that a VM may have.
	between = 50 * time.Millisecond
)

// control is the socket at which serve, open and new take freeze, ask, push, heard and gap.
var control = cmp.Or(os.Getenv("CARRY"), "/tmp/carry")

// These are in linux/tcp.h, and not in package syscall.
const (
	tcpRepair        = 19
	tcpRepairQueue   = 20
	tcpQueueSeq      = 21
	tcpRepairOptions = 22
	tcpTimestamp     = 24
	tcpRepairWindow  = 29

	repairOn, repairOff     = 1, -1 // off without a packet to the other side
	receiveQueue, sendQueue = 1, 2

	optionMSS, optionScale, optionSACK, optionTimestamps = 2, 3, 4, 8
	hasTimestamps, hasSACK, hasScale                     = 1, 2, 4 // in tcp_info
)

// socket is all that the kernel has of an idle connection.
type socket struct {
	Local, Remote  netip.AddrPort
	Receive, Send  uint32 // sequence numbers
	MSS, Timestamp uint32
	Options, Scale byte
	Window         [5]uint32
	Who            string
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Println("carry:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	word := ""
	if len(args) > 0 {
		word = args[0]
	}
	number := func(i int) int { n, _ := strconv.Atoi(args[i]); return n }
	switch {
	case word == "serve" && len(args) == 3:
		return serve(number(1), args[2], nil)
	case word == "who" && len(args) == 5:
		return who(args[1], number(2), number(3), number(4))
	case word == "open" && len(args) == 5:
		var all []*conn
		for i := range number(4) {
			c, err := dial(args[1], number(2), number(3)+i)
			if err != nil {
				return err
			}
			all = append(all, c)
		}
		return keep(all)
	case word == "thaw" && (len(args) == 2 || len(args) == 4):
		var state []socket
		text, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(text)))
		if err := errors.Join(err, json.Unmarshal(b, &state)); err != nil {
			return err
		}
		var all []*conn
		for _, s := range state {
			c, err := s.thaw()
			if err != nil {
				return fmt.Errorf("%s to %s: %w", s.Local, s.Remote, err)
			}
			all = append(all, c)
		}
		if len(args) == 4 {
			return serve(number(2), args[3], all)
		}
		return keep(all)
	case word == "late" && len(args) == 3:
		return late(number(1), time.Duration(number(2))*time.Second)
	case word == "named" && len(args) == 6:
		return named(args[1], number(2), number(3), number(4), args[5])
	case word == "beat" && len(args) == 3:
		return beats(args[1], number(2))
	case word == "new" && len(args) == 4:
		return fresh(args[1], number(2), number(3), between)
	case word == "new" && len(args) == 5:
		return fresh(args[1], number(2), number(3), time.Duration(number(4))*time.Millisecond)
	case word == "flood" && len(args) == 5:
		return flood(args[1], number(2), time.Duration(number(3))*time.Second, number(4))
	case (word == "gap" || word == "freeze" || word == "ask" || word == "push" || word == "heard" || word == "names") && len(args) == 1:
		at := control
		if word == "names" {
			at = controlNamed
		}
		c, err := net.Dial("unix", at)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintln(c, word); err != nil {
			return err
		}
		_, err = io.Copy(os.Stdout, c)
		return err
	}
	return errors.New("see the top of its source")
}

// conn is a connection of a client or a server.
type conn struct {
	*net.TCPConn
	who   string // the server, for a client
	lines chan string
}

func (c *conn) read() {
	r := bufio.NewReader(c)
	for {
		l, err := r.ReadString('\n')
		if err != nil {
			close(c.lines)
			return
		}
		c.lines <- strings.TrimSpace(l)
	}
}

func (c *conn) line(wait time.Duration) string {
	select {
	case l, open := <-c.lines:
		if !open {
			return "closed"
		}
		return l
	case <-time.After(wait):
		return "nobody"
	}
}

func dial(address string, port, from int) (*conn, error) {
	// Without keepalives: what is frozen has to be silent.
	d := net.Dialer{Timeout: patience, KeepAlive: -1, LocalAddr: &net.TCPAddr{Port: from}}
	c, err := d.Dial("tcp", net.JoinHostPort(address, strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	k := &conn{TCPConn: c.(*net.TCPConn), lines: make(chan string, 16)}
	go k.read()
	k.who = k.line(patience)
	return k, nil
}

func who(address string, port, first, n int) error {
	var tcp, udp []string
	for i := range n {
		name := "nobody"
		if c, err := dial(address, port, first+i); err == nil {
			name = c.who
			_ = c.SetLinger(0) // the port is free at once
			_ = c.Close()
		} else if errors.Is(err, syscall.EADDRINUSE) {
			return err // somebody else on this machine has that port, which says nothing of who answers
		} else if errors.Is(err, syscall.ECONNREFUSED) {
			name = "refused"
		} else {
			explain(err)
		}
		tcp = append(tcp, name)
		udp = append(udp, ask(address, port, first+i))
	}
	fmt.Println("TCP", strings.Join(tcp, " "))
	fmt.Println("UDP", strings.Join(udp, " "))
	return nil
}

// explain says why there is nobody, unless it is only that no answer came in time.
func explain(err error) {
	if !os.IsTimeout(err) {
		_, _ = fmt.Fprintln(os.Stderr, err)
	}
}

func ask(address string, port, from int) string {
	d := net.Dialer{LocalAddr: &net.UDPAddr{Port: from}}
	c, err := d.Dial("udp", net.JoinHostPort(address, strconv.Itoa(port)))
	if err != nil {
		explain(err)
		return "nobody"
	}
	defer func() { _ = c.Close() }()
	b := make([]byte, 100)
	for range 3 {
		if _, err := c.Write([]byte("who\n")); errors.Is(err, syscall.ECONNREFUSED) {
			return "refused"
		} else if err != nil {
			explain(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(patience / 3))
		n, err := c.Read(b)
		if err == nil {
			return string(b[:n])
		} else if errors.Is(err, syscall.ECONNREFUSED) {
			return "refused"
		}
		explain(err)
	}
	return "nobody"
}

// keep holds the connections of a client.
func keep(all []*conn) error {
	return listen(control, func(word string, out io.Writer) bool {
		for _, c := range all {
			switch word {
			case "ask":
				_, _ = fmt.Fprintln(c, "who")
				_, _ = fmt.Fprint(out, c.who, "=", c.line(patience), " ")
			case "heard":
				_, _ = fmt.Fprint(out, c.who, "=", c.line(patience/10), " ")
			}
		}
		_, _ = fmt.Fprintln(out)
		return word == "freeze" && freeze(all, out)
	})
}

// udp takes packets at a port of all addresses, and answers each from the address that it came to. Linux would take that of the device.
func udp(port int, got func(says string, from *net.UDPAddr, answer func(string))) error {
	u, err := net.ListenUDP("udp", &net.UDPAddr{Port: port})
	if err != nil {
		return err
	}
	raw, err := u.SyscallConn()
	if err != nil {
		return err
	}
	var failed error
	if err := errors.Join(raw.Control(func(fd uintptr) {
		failed = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IPV6, syscall.IPV6_RECVPKTINFO, 1)
	}), failed); err != nil {
		return err
	}
	go func() {
		b, info := make([]byte, 100), make([]byte, 100)
		for {
			n, m, _, from, err := u.ReadMsgUDP(b, info)
			if err != nil {
				continue // a port that is closed by now
			}
			to := append([]byte{}, info[:m]...)
			if m >= syscall.CmsgLen(syscall.SizeofInet6Pktinfo) {
				clear(to[syscall.CmsgLen(syscall.SizeofInet6Pktinfo)-4 : syscall.CmsgLen(syscall.SizeofInet6Pktinfo)]) // any device
			}
			got(string(b[:n]), from, func(says string) { _, _, _ = u.WriteMsgUDP([]byte(says), to, from) })
		}
	}()
	return nil
}

// late is a server whose answers also come long after they were asked for.
func late(port int, long time.Duration) error {
	err := udp(port, func(says string, _ *net.UDPAddr, answer func(string)) {
		go func() {
			for end := time.Now().Add(long); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
				answer(says)
			}
		}()
	})
	if err != nil {
		return err
	}
	select {}
}

// named asks all the time, and counts who is answered.
func named(address string, port, first, n int, name string) error {
	var mu sync.Mutex
	own, others := 0, map[string]int{}
	for i := range n {
		d := net.Dialer{LocalAddr: &net.UDPAddr{Port: first + i}}
		c, err := d.Dial("udp", net.JoinHostPort(address, strconv.Itoa(port)))
		if err != nil {
			return err
		}
		go func() {
			for ; ; time.Sleep(time.Second) {
				_, _ = fmt.Fprint(c, name)
			}
		}()
		go func() {
			b := make([]byte, 100)
			for {
				n, err := c.Read(b)
				if err != nil {
					time.Sleep(10 * time.Millisecond) // it was refused
					continue
				}
				mu.Lock()
				if s := string(b[:n]); s == name {
					own++
				} else {
					others[s]++
				}
				mu.Unlock()
			}
		}()
	}
	return listen(controlNamed, func(_ string, out io.Writer) bool {
		mu.Lock()
		defer mu.Unlock()
		_, _ = fmt.Fprintln(out, "own", own, "others", others)
		return false
	})
}

func beats(address string, port int) error {
	c, err := net.Dial("udp", net.JoinHostPort(address, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	for range time.Tick(beat) {
		_, _ = c.Write([]byte("beat")) // it may be refused, for as long as nobody listens
	}
	return nil
}

// fresh has somebody new ask all the time. A port comes again only after 500 s: until then the machines on the way may take it for the same.
// Two of these can run at once, one with an even port to hear at, and one with an odd one.
func fresh(address string, port, at int, every time.Duration) error {
	const ports = 10000
	first := 10000 + at%2*ports
	var mu sync.Mutex
	var heard []time.Time
	type question struct {
		at       time.Time
		answered bool
	}
	var asked []*question
	l, err := net.ListenUDP("udp", &net.UDPAddr{Port: at})
	if err != nil {
		return err
	}
	go func() {
		b := make([]byte, 100)
		for {
			if _, err := l.Read(b); err == nil {
				mu.Lock()
				heard = append(heard, time.Now())
				mu.Unlock()
			}
		}
	}()
	go func() {
		for i := 0; ; i++ {
			q := &question{at: time.Now()}
			d := net.Dialer{LocalAddr: &net.UDPAddr{Port: first + i%ports}}
			if c, err := d.Dial("udp", net.JoinHostPort(address, strconv.Itoa(port))); err == nil {
				mu.Lock()
				asked = append(asked, q)
				mu.Unlock()
				go func() {
					defer func() { _ = c.Close() }()
					_, _ = c.Write([]byte("who\n"))
					_ = c.SetReadDeadline(q.at.Add(patience))
					_, err := c.Read(make([]byte, 100))
					mu.Lock()
					defer mu.Unlock()
					q.answered = err == nil
				}()
			}
			time.Sleep(time.Until(q.at.Add(every)))
		}
	}()
	return listen(control, func(_ string, out io.Writer) bool {
		time.Sleep(patience)
		mu.Lock()
		defer mu.Unlock()
		var silent, lost time.Duration
		var back, works time.Time
		for i := 1; i < len(heard); i++ {
			if d := heard[i].Sub(heard[i-1]); d > silent {
				silent, back = d, heard[i]
			}
		}
		since, none, all := time.Time{}, 0, 0
		var first, last time.Time // that had no answer, whoever had one in between
		for _, q := range asked {
			if time.Since(q.at) < patience {
				break // its answer may still come
			}
			all++
			if !q.answered {
				if last = q.at; first.IsZero() {
					first = q.at
				}
			}
			switch {
			case !q.answered && since.IsZero():
				since, none = q.at, none+1
			case !q.answered:
				none++
			case !since.IsZero():
				if d := q.at.Sub(since); d > lost {
					lost, works = d, q.at
				}
				since = time.Time{}
			}
		}
		if !since.IsZero() {
			_, _ = fmt.Fprintln(out, "nobody answers any more")
			return true
		}
		if lost == 0 {
			works = back
		}
		_, _ = fmt.Fprintf(out, "silent %d lost %d after %d of %d none %d within %d\n", silent.Milliseconds(), lost.Milliseconds(), works.Sub(back).Milliseconds(), all, none, last.Sub(first).Milliseconds())
		return true
	})
}

// flood is an attack. Nobody has those addresses (RFC 2544), and the test sees to it that what goes back to them is dropped.
func flood(address string, port int, long time.Duration, rate int) error {
	to, err := netip.ParseAddr(address)
	if err != nil || !to.Is4() {
		return fmt.Errorf("%s is no address of IPv4: %w", address, err)
	}
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_RAW, syscall.IPPROTO_RAW)
	if err != nil {
		return err
	}
	a := to.As4()
	p := []byte{0x45, 0, 0, 34, 0, 0, 0, 0, 64, syscall.IPPROTO_UDP, 0, 0, 198, 18, 0, 0, a[0], a[1], a[2], a[3], 0, 0, byte(port >> 8), byte(port), 0, 14, 0, 0, 'a', 't', 't', 'a', 'c', 'k'}
	sent, began := 0, time.Now()
	for range time.Tick(time.Millisecond) {
		now := time.Since(began)
		for range min(int(now.Seconds()*float64(rate))-sent, rate/100) {
			r := rand.Uint64()
			p[13], p[14], p[15], p[20], p[21] = 18|byte(r)&1, byte(r>>8), byte(r>>16), byte(r>>24)|4, byte(r>>32)
			if err := syscall.Sendto(fd, p, 0, &syscall.SockaddrInet4{Addr: a}); err != nil {
				return err
			}
			sent++
		}
		if now > long {
			fmt.Printf("%.0f packets a second\n", float64(sent)/now.Seconds())
			return nil
		}
	}
	return nil
}

func serve(port int, name string, all []*conn) error {
	var mu sync.Mutex
	thawed := all
	to := func(a net.Addr) string {
		if name == "-" {
			return a.String()
		}
		return name
	}
	answer := func(c *conn) {
		for range c.lines {
			_, _ = fmt.Fprintln(c, to(c.RemoteAddr()))
		}
		_ = c.Close()
	}
	for _, c := range all {
		go answer(c)
	}
	config := net.ListenConfig{KeepAlive: -1}
	l, err := config.Listen(context.Background(), "tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return err
	}
	if err := udp(port, func(_ string, from *net.UDPAddr, answer func(string)) { answer(to(from)) }); err != nil {
		return err
	}
	go func() {
		for {
			k, err := l.Accept()
			if err != nil {
				continue // a health check that is over already
			}
			c := &conn{TCPConn: k.(*net.TCPConn), lines: make(chan string, 16)}
			if _, err := fmt.Fprintln(c, to(c.RemoteAddr())); err != nil {
				_ = c.Close()
				continue
			}
			mu.Lock()
			all = append(all, c)
			mu.Unlock()
			go c.read()
			go answer(c)
		}
	}()
	return listen(control, func(word string, out io.Writer) bool {
		mu.Lock()
		defer mu.Unlock()
		if word == "push" {
			for _, c := range thawed {
				_, _ = fmt.Fprintln(c, name)
			}
		}
		_, _ = fmt.Fprintln(out)
		return word == "freeze" && freeze(all, out)
	})
}

// listen does what it is told until do says that it is over.
func listen(at string, do func(word string, out io.Writer) bool) error {
	_ = os.Remove(at)
	l, err := net.Listen("unix", at)
	if err != nil {
		return err
	}
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		word, _ := bufio.NewReader(c).ReadString('\n')
		over := do(strings.TrimSpace(word), c)
		_ = c.Close()
		if over {
			return nil
		}
	}
}

func freeze(all []*conn, out io.Writer) bool {
	state := []socket{}
	for _, c := range all {
		if s, err := c.freeze(); err == nil { // else it was closed before
			state = append(state, s)
		}
	}
	b, err := json.Marshal(state)
	if err != nil {
		panic(err)
	}
	_, _ = fmt.Fprintln(out, "STATE", base64.StdEncoding.EncodeToString(b))
	return true
}

func get[T any](fd, option int, v *T) error {
	size := uint32(unsafe.Sizeof(*v))
	if _, _, e := syscall.Syscall6(syscall.SYS_GETSOCKOPT, uintptr(fd), syscall.IPPROTO_TCP, uintptr(option), uintptr(unsafe.Pointer(v)), uintptr(unsafe.Pointer(&size)), 0); e != 0 {
		return fmt.Errorf("get %d: %w", option, e)
	}
	return nil
}

func set[T any](fd, option int, v T) error {
	if _, _, e := syscall.Syscall6(syscall.SYS_SETSOCKOPT, uintptr(fd), syscall.IPPROTO_TCP, uintptr(option), uintptr(unsafe.Pointer(&v)), unsafe.Sizeof(v), 0); e != 0 {
		return fmt.Errorf("set %d: %w", option, e)
	}
	return nil
}

// freeze reads the state of an idle connection. It is closed after it, and the other side hears nothing of that.
func (c *conn) freeze() (s socket, err error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return s, err
	}
	s.Local, s.Remote, s.Who = c.LocalAddr().(*net.TCPAddr).AddrPort(), c.RemoteAddr().(*net.TCPAddr).AddrPort(), c.who
	var failed error
	err = raw.Control(func(f uintptr) {
		fd := int(f)
		var info [104]byte // struct tcp_info: the state is first, then the options at 5 and the scales at 6
		var mss int32
		failed = errors.Join(get(fd, syscall.TCP_INFO, &info), get(fd, syscall.TCP_MAXSEG, &mss))
		if failed == nil && info[0] != 1 {
			failed = errors.New("it is not established")
		}
		if failed != nil {
			return
		}
		s.Options, s.Scale, s.MSS = info[5], info[6], uint32(mss)
		failed = errors.Join(
			set(fd, tcpRepair, int32(repairOn)),
			set(fd, tcpRepairQueue, int32(receiveQueue)), get(fd, tcpQueueSeq, &s.Receive),
			set(fd, tcpRepairQueue, int32(sendQueue)), get(fd, tcpQueueSeq, &s.Send),
			get(fd, tcpTimestamp, &s.Timestamp), get(fd, tcpRepairWindow, &s.Window))
	})
	if err = errors.Join(err, failed); err == nil {
		_ = c.Close()
	}
	return s, err
}

func address(a netip.AddrPort) (int, syscall.Sockaddr) {
	if ip := a.Addr().Unmap(); ip.Is4() {
		return syscall.AF_INET, &syscall.SockaddrInet4{Port: int(a.Port()), Addr: ip.As4()}
	}
	return syscall.AF_INET6, &syscall.SockaddrInet6{Port: int(a.Port()), Addr: a.Addr().As16()}
}

// thaw makes the connection again.
func (s socket) thaw() (*conn, error) {
	family, local := address(s.Local)
	_, remote := address(s.Remote)
	fd, err := syscall.Socket(family, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	type option struct{ code, value uint32 }
	steps := []func() error{
		func() error { return set(fd, tcpRepair, int32(repairOn)) },
		func() error { return syscall.Bind(fd, local) },
		func() error { return set(fd, tcpRepairQueue, int32(receiveQueue)) },
		func() error { return set(fd, tcpQueueSeq, s.Receive) },
		func() error { return set(fd, tcpRepairQueue, int32(sendQueue)) },
		func() error { return set(fd, tcpQueueSeq, s.Send) },
		func() error { return syscall.Connect(fd, remote) }, // sends nothing
		func() error { return set(fd, tcpRepairOptions, option{optionMSS, s.MSS}) },
		func() error {
			if s.Options&hasScale == 0 {
				return nil
			}
			return set(fd, tcpRepairOptions, option{optionScale, uint32(s.Scale&15) | uint32(s.Scale>>4)<<16})
		},
		func() error {
			if s.Options&hasSACK == 0 {
				return nil
			}
			return set(fd, tcpRepairOptions, option{optionSACK, 0})
		},
		func() error {
			if s.Options&hasTimestamps == 0 {
				return nil
			}
			return errors.Join(set(fd, tcpRepairOptions, option{optionTimestamps, 0}), set(fd, tcpTimestamp, s.Timestamp))
		},
		func() error { return set(fd, tcpRepairWindow, s.Window) },
		func() error { return set(fd, tcpRepair, int32(repairOff)) },
		// The kernel took that away with the repair. Others of a server have the same port, and it listens there.
		func() error { return syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1) },
		func() error { return syscall.SetNonblock(fd, true) },
	}
	for i, step := range steps {
		if err := step(); err != nil {
			_ = syscall.Close(fd)
			return nil, fmt.Errorf("step %d: %w", i, err)
		}
	}
	f := os.NewFile(uintptr(fd), "tcp")
	defer func() { _ = f.Close() }()
	k, err := net.FileConn(f)
	if err != nil {
		return nil, err
	}
	c := &conn{TCPConn: k.(*net.TCPConn), who: s.Who, lines: make(chan string, 16)}
	if err := c.SetKeepAlive(false); err != nil {
		return nil, err
	}
	go c.read()
	return c, nil
}
