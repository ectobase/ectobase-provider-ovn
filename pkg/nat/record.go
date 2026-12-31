// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package nat

import (
	"maps"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// nobodyKnows stands for the VPC of a block that was in use, and that the record does not have. It is no UID.
const nobodyKnows = types.UID("?")

// Owner is who a block is for.
type Owner struct {
	VPC types.UID `json:"vpc,omitempty"`
	// Interface is that of the VM, by the UID of its Endpoint. It stays the same when the VM starts again.
	Interface types.UID `json:"interface,omitempty"`
	// Attachment is one run of the interface.
	Attachment string `json:"attachment,omitempty"`
}

// Lease is a block that a VM has or had. Without an Attachment the VM is gone, and the block waits: a late answer may still
// come. Without a VPC too, the wait is over, and everybody may have it.
type Lease struct {
	Block
	Owner
	// Freed is when the VM went, in seconds since the host started.
	Freed int64 `json:"freed,omitempty"`
}

func (l Lease) taken() bool { return l.Attachment != "" }
func (l Lease) waits() bool { return !l.taken() && l.VPC != "" }

// Record is who has which block. It has to be on the disk before anything goes by it, and it outlives a restart of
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
	return &Record{Leases: slices.Clone(r.Leases), Numbers: maps.Clone(r.Numbers), Unknown: r.Unknown}
}

// Empty: it says nothing that a new one does not say.
func (r *Record) Empty() bool {
	return r.Unknown == 0 && len(r.Numbers) == 0 && !slices.ContainsFunc(r.Leases, func(l Lease) bool { return l.VPC != "" })
}

// Restarted is for after a start of the host: no VM of before is there, and nobody knows for how long it was off.
func (r *Record) Restarted(now time.Duration) {
	r.Numbers = nil
	r.Leases = slices.DeleteFunc(r.Leases, func(l Lease) bool { return l.VPC == "" })
	for i := range r.Leases {
		r.Leases[i].Attachment, r.Leases[i].Freed = "", seconds(now)
	}
	if r.Unknown != 0 {
		r.Unknown = seconds(now)
	}
}

// Expire ends the waits that are over.
func (r *Record) Expire(now, wait time.Duration) {
	over := func(since int64) bool { return now >= time.Duration(since)*time.Second+wait }
	if r.Unknown != 0 && over(r.Unknown) {
		r.Unknown = 0
	}
	for i, l := range r.Leases {
		if l.waits() && over(l.Freed) {
			r.Leases[i].Owner = Owner{}
		}
	}
}

// Found notes blocks that are in use. Those that the record does not have wait from now on, for nobody.
func (r *Record) Found(blocks []Block, now time.Duration) {
	for _, b := range blocks {
		if !slices.ContainsFunc(r.Leases, func(l Lease) bool { return l.VPC != "" && l.contains(b) }) {
			r.Leases = append(r.Leases, Lease{Block: b, Owner: Owner{VPC: nobodyKnows}, Freed: seconds(now)})
		}
	}
}

// Of is the block of an attachment in one family.
func (r *Record) Of(attachment string, v4 bool) (Block, bool) {
	for _, l := range r.Leases {
		if l.taken() && l.Attachment == attachment && l.Address.Is4() == v4 {
			return l.Block, true
		}
	}
	return Block{}, false
}

// Release lets those of the taken blocks wait that do not stay. Only call it once nothing is translated to them any
// more, and no connection of them is left.
func (r *Record) Release(now time.Duration, stays func(Lease) bool) {
	for i, l := range r.Leases {
		if l.taken() && !stays(l) {
			r.Leases[i].Attachment, r.Leases[i].Freed = "", seconds(now)
		}
	}
}

// Taken are those that have a VM.
func (r *Record) Taken() (all []Lease) {
	for _, l := range r.Leases {
		if l.taken() {
			all = append(all, l)
		}
	}
	return all
}

// next is the block that an interface gets: its own one, if that still waits, and else one that is free, and of those the one
// that is free for the longest time. Never one that waits for another interface, also not of the same VPC: a late answer
// would reach the wrong VM. free counts those that everybody may have.
//
// Its own is only a block of the very same ports. Of one of another size, a part may be nobody's or somebody else's.
func (r *Record) next(all []Block, who Owner) (best Block, ok bool, free int) {
	if r.Unknown != 0 {
		return best, false, 0
	}
	own, bestFreed := false, int64(0)
	for _, b := range all {
		mine, freed, may := false, int64(0), true
		for _, l := range r.Leases {
			switch {
			case !l.overlaps(b):
			case l.waits() && l.Block == b && who.Interface != "" && l.Interface == who.Interface && l.VPC == who.VPC:
				mine = true
			case l.taken() || l.waits():
				may = false
			default:
				freed = max(freed, l.Freed)
			}
		}
		switch {
		case !may:
		case mine:
			best, ok, own = b, true, true
		default:
			free++
			if !own && (!ok || freed < bestFreed) {
				best, ok, bestFreed = b, true, freed
			}
		}
	}
	return best, ok, free
}

// Free is how many of these blocks everybody may have.
func (r *Record) Free(all []Block) int {
	_, _, free := r.next(all, Owner{})
	return free
}

// Give takes one of these blocks for an interface, if there is one that it may have.
//
// First call Release for what is gone. Else a VM that starts again takes one more, as its old one does not wait yet.
func (r *Record) Give(all []Block, who Owner) bool {
	b, ok, _ := r.next(all, who)
	if !ok {
		return false
	}
	// A block of another size that is larger still waits for the rest of its ports.
	r.Leases = slices.DeleteFunc(r.Leases, func(l Lease) bool { return b.contains(l.Block) })
	r.Leases = append(r.Leases, Lease{Block: b, Owner: who})
	return true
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
