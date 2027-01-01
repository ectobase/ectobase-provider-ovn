// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package nat

import (
	"maps"
	"net/netip"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// nobodyKnows stands for the VPC of a block that was in use, and that the record does not have. It is no UID.
const nobodyKnows = types.UID("?")

// Owner is who a block is for.
type Owner struct {
	// Host is where the interface is, if one record has those of several hosts: the one of public addresses. Else it is empty.
	Host string    `json:"host,omitempty"`
	VPC  types.UID `json:"vpc,omitempty"`
	// Interface is that of the VM, by the UID of its Endpoint. It stays the same when the VM starts again.
	Interface types.UID `json:"interface,omitempty"`
	// Attachment is one run of the interface.
	Attachment string `json:"attachment,omitempty"`
}

// Lease is a block that a VM has or had. Without an Attachment the VM is gone, or gave it back, and the block waits: a late
// answer may still come. Once the wait is over, there is no Lease.
type Lease struct {
	Block
	Owner
	// Rests: it takes no new connections (Mapping.Rests). Once it has none, it can be given back.
	Rests bool `json:"rests,omitempty"`
	// Freed is since when it waits, in seconds since the host started.
	Freed int64 `json:"freed,omitempty"`
	// Local is the number of the address that the interface has on the host itself (Local). All its blocks have the same. It stays while they wait, so that a late
	// answer finds nobody else. 0: the block is not one of a host.
	Local int `json:"local,omitempty"`
}

func (l Lease) taken() bool { return l.Attachment != "" }
func (l Lease) waits() bool { return !l.taken() }

// Record is who has which blocks. It has to be on the disk before anything goes by it, and it outlives a restart of
// the host.
//
// All times are those of a clock that nobody can set, and that begins anew with each start of the host. So each wait
// begins anew then: longer than needed, and never shorter.
type Record struct {
	Leases []Lease `json:"leases,omitempty"`
	// Numbers are those of the VPCs with a way out, from 1 on.
	Numbers map[types.UID]int `json:"numbers,omitempty"`
	// Unknown is the time before which nobody knows who had which block. So all of them wait from then on.
	Unknown int64 `json:"unknown,omitempty"`
	// LastLocal is the Local that was given out last.
	LastLocal int `json:"lastLocal,omitempty"`
}

// seconds rounds up, so that no wait is shorter. It is never 0.
func seconds(now time.Duration) int64 { return int64((now+time.Second-1)/time.Second) + 1 }

// Lost is the record of a host that may have given out blocks, and does not know which.
func Lost(now time.Duration) *Record { return &Record{Unknown: seconds(now)} }

// Clone returns a copy.
func (r *Record) Clone() *Record {
	if r == nil {
		return nil
	}
	return &Record{Leases: slices.Clone(r.Leases), Numbers: maps.Clone(r.Numbers), Unknown: r.Unknown, LastLocal: r.LastLocal}
}

// Empty: it says nothing that a new one does not say.
func (r *Record) Empty() bool {
	return r.Unknown == 0 && len(r.Numbers) == 0 && len(r.Leases) == 0
}

// Restarted is for after a start of the host: no VM of before is there, and nobody knows for how long it was off.
func (r *Record) Restarted(now time.Duration) {
	r.Numbers = nil
	for i := range r.Leases {
		r.Leases[i].wait(now)
	}
	if r.Unknown != 0 {
		r.Unknown = seconds(now)
	}
}

// wait has it wait from now on.
func (l *Lease) wait(now time.Duration) { l.Attachment, l.Rests, l.Freed = "", false, seconds(now) }

// Expire ends the waits that are over.
func (r *Record) Expire(now, wait time.Duration) {
	over := func(since int64) bool { return now >= time.Duration(since)*time.Second+wait }
	if r.Unknown != 0 && over(r.Unknown) {
		r.Unknown = 0
	}
	r.Leases = slices.DeleteFunc(r.Leases, func(l Lease) bool { return l.waits() && over(l.Freed) })
}

// Found notes blocks that are in use. Those that the record does not have wait from now on, for nobody.
func (r *Record) Found(blocks []Block, now time.Duration) {
	for _, b := range blocks {
		if !slices.ContainsFunc(r.Leases, func(l Lease) bool { return l.contains(b) }) {
			r.Leases = append(r.Leases, Lease{Block: b, Owner: Owner{VPC: nobodyKnows}, Freed: seconds(now)})
		}
	}
}

// Of are the blocks of an attachment in one family.
func (r *Record) Of(attachment string, v4 bool) (all []Lease) {
	for _, l := range r.Leases {
		if l.taken() && l.Attachment == attachment && l.Address.Is4() == v4 {
			all = append(all, l)
		}
	}
	return all
}

// Rest says which of the taken blocks rest.
func (r *Record) Rest(rests func(Lease) bool) {
	for i, l := range r.Leases {
		if l.taken() {
			r.Leases[i].Rests = rests(l)
		}
	}
}

// Release lets those of the taken blocks wait that do not stay. Only call it once nothing is translated to them any
// more, and no connection of them is left.
func (r *Record) Release(now time.Duration, stays func(Lease) bool) {
	for i, l := range r.Leases {
		if l.taken() && !stays(l) {
			r.Leases[i].wait(now)
		}
	}
}

// Taken are those that a VM has.
func (r *Record) Taken() (all []Lease) {
	for _, l := range r.Leases {
		if l.taken() {
			all = append(all, l)
		}
	}
	return all
}

// cell is what some ports are for an interface, the smallest that can be given out. The highest counts.
type cell uint8

const (
	free  cell = iota
	own        // waits for the same interface
	waits      // waits, for whomever
	taken
)

// cells are those of a room, for an interface or for nobody.
func (r *Record) cells(room Block, who Owner) []cell { return r.cellsOf([]Block{room}, who)[0] }

// cellsOf are those of each room. It looks at each lease once: a NATGateway may have 50,000.
func (r *Record) cellsOf(rooms []Block, who Owner) [][]cell {
	cells, at := make([][]cell, len(rooms)), map[netip.Addr][]int{}
	for i, room := range rooms {
		cells[i], at[room.Address] = make([]cell, room.Size()/smallest), append(at[room.Address], i)
		if r.Unknown != 0 {
			for j := range cells[i] {
				cells[i][j] = waits
			}
		}
	}
	for _, l := range r.Leases {
		for _, i := range at[l.Address] {
			if l.overlaps(rooms[i]) {
				r.mark(cells[i], rooms[i], l, who)
			}
		}
	}
	return cells
}

// mark puts a lease into the cells of a room that it overlaps.
func (r *Record) mark(cells []cell, room Block, l Lease, who Owner) {
	is := waits
	switch {
	case l.taken():
		is = taken
	case who.Interface != "" && l.Interface == who.Interface && l.VPC == who.VPC && l.Host == who.Host:
		is = own
	}
	for i := int(max(l.First, room.First)-room.First) / smallest; i < len(cells) && i <= int(min(l.Last, room.Last)-room.First)/smallest; i++ {
		cells[i] = max(cells[i], is)
	}
}

// Ports are how many of a room are in use, wait and are free. Fits is how many blocks of a size are free.
type Ports struct{ Used, Waiting, Free, Fits int }

// Count says what there is of a room.
func (r *Record) Count(room []Block, size int) (n Ports) {
	for _, b := range room {
		cells := r.cells(b, Owner{})
		for _, c := range cells {
			switch c {
			case taken:
				n.Used += smallest
			case free:
				n.Free += smallest
			default:
				n.Waiting += smallest
			}
		}
		for part := range slices.Chunk(cells, size/smallest) {
			if len(part) == size/smallest && slices.Max(part) == free {
				n.Fits++
			}
		}
	}
	return n
}

// Give takes a block of this size for an interface, or the largest one that there is. It lies at a multiple of its size. It is one
// that waits for the same interface, or else the lowest one, so that large ones stay whole. It is never one that waits for another
// interface, also not of the same VPC, and not for the same one on another host: a late answer would reach the wrong VM, or none.
//
// First call Release for what is gone. Else a VM that starts again takes one more, as its old one does not wait yet.
func (r *Record) Give(room []Block, size int, who Owner) (b Block, ok bool) {
	cells := r.cellsOf(room, who)
	for ; size >= smallest && !ok; size /= 2 {
		mine := false
		for i := range room {
			for at := 0; at+size <= len(cells[i])*smallest && !mine; at += size {
				part := cells[i][at/smallest : (at+size)/smallest]
				if slices.Max(part) > own {
					continue
				}
				if mine = slices.Min(part) == own; mine || !ok {
					first := room[i].First + uint16(at)                                 //nolint:gosec // within the room
					b, ok = Block{room[i].Address, first, first + uint16(size-1)}, true //nolint:gosec // within the room
				}
			}
		}
	}
	local := 0
	if ok && who.Host == "" {
		local, ok = r.localOf(who)
	}
	if !ok {
		return Block{}, false
	}
	if !slices.ContainsFunc(r.Leases, func(l Lease) bool { return l.overlaps(b) }) {
		r.Leases = append(r.Leases, Lease{Block: b, Owner: who, Local: local})
		return b, true
	}
	// Of one that waited, the rest goes on waiting.
	var all []Lease
	for _, l := range r.Leases {
		if !l.overlaps(b) {
			all = append(all, l)
			continue
		}
		if l.First < b.First {
			low := l
			low.Last = b.First - 1
			all = append(all, low)
		}
		if l.Last > b.Last {
			high := l
			high.First = b.Last + 1
			all = append(all, high)
		}
	}
	r.Leases = append(all, Lease{Block: b, Owner: who, Local: local})
	return b, true
}

// localOf is the number that the interface has or had, or the next one that nobody has. A number that somebody had comes last, as one that is free may still be in a packet.
func (r *Record) localOf(who Owner) (int, bool) {
	used := map[int]bool{}
	for _, l := range r.Leases {
		if l.Local != 0 && l.Host == who.Host && l.VPC == who.VPC && l.Interface == who.Interface && (l.waits() || l.Attachment == who.Attachment) {
			return l.Local, true
		}
		used[l.Local] = true
	}
	for i := range lastLocal {
		if n := (r.LastLocal+i)%lastLocal + 1; !used[n] {
			r.LastLocal = n
			return n, true
		}
	}
	return 0, false
}

// Number gives a VPC a number, if it has none. False: there is none left.
func (r *Record) Number(vpc types.UID) bool {
	if r.Numbers[vpc] != 0 {
		return true
	}
	used := map[int]bool{}
	for _, n := range r.Numbers {
		used[n] = true
	}
	for n := 1; n <= MaxVPCs; n++ {
		if !used[n] {
			if r.Numbers == nil {
				r.Numbers = map[types.UID]int{}
			}
			r.Numbers[vpc] = n
			return true
		}
	}
	return false
}

// Forget takes the numbers from the VPCs that do not stay. Only call it once nothing is translated for them any more,
// and no connection of them is left.
func (r *Record) Forget(stays func(types.UID) bool) {
	maps.DeleteFunc(r.Numbers, func(uid types.UID, _ int) bool { return !stays(uid) })
}
