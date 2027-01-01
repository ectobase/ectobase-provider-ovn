// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
)

// recordVersion is that of the format of node.json.
const recordVersion = 1

// owner is a run of an interface of a Machine.
type owner struct {
	MachineID string `json:"machineID"`
	Interface string `json:"interface"`
	Epoch     int64  `json:"epoch"`
}

func (o owner) key() string { return o.MachineID + "/" + o.Interface }

// attachment is one that core attached.
type attachment struct {
	owner
	Context ovncontext.Context `json:"context"`
	// Bytes are those of the Context as they came: they tell a repeated Attach from another one.
	Bytes []byte `json:"bytes"`
	// MTU is that of the tap. 0: there is no tap yet, and no port may open.
	MTU int32 `json:"mtu,omitempty"`
	// MilliCPU is 1000 for each vCPU of the VM. 0: core did not say.
	MilliCPU int64 `json:"milliCPU,omitempty"`
	// Moved: it came with a live move, so its open connections get help (ovnlocal.Help), until the host is up
	// for HelpUntil seconds. 0: its port did not open yet. Helped: OVN had the help.
	Moved     bool  `json:"moved,omitempty"`
	HelpUntil int64 `json:"helpUntil,omitempty"`
	Helped    bool  `json:"helped,omitempty"`
}

// released is an attachment that was detached.
type released struct {
	owner
	// Never: its Attach did not come before. Else a Promote of it stays OK.
	Never bool `json:"never,omitempty"`
}

// record is node.json: what the agent has to know after a restart. It is of one boot of the host, as no
// tap survives a reboot.
type record struct {
	Version     int                   `json:"version"`
	Boot        string                `json:"boot"`
	Attachments map[string]attachment `json:"attachments,omitempty"`
	// Closed are the attachments whose ports are closed for good, for an order of the provider.
	Closed map[string]bool `json:"closed,omitempty"`
	// Released are those that were detached. tidy takes them away, and with them what Closed and Subjects
	// have of them.
	Released map[string]released             `json:"released,omitempty"`
	Subjects map[string]subject.SubjectState `json:"subjects,omitempty"`
	// Applied is the last version that was in effect. The agent takes no older one of the same history.
	Applied *v1alpha1.Version `json:"applied,omitempty"`
	// Ports are the pieces of public addresses. Nil: this boot of the host has not seen yet what the provider says.
	Ports *ports `json:"ports,omitempty"`
	// NAT is who has which ports of the host, for the way out. Nil: nobody, and nobody had.
	NAT *nat.Record `json:"nat,omitempty"`
}

func newRecord(boot string) *record {
	return &record{
		Version: recordVersion, Boot: boot, Attachments: map[string]attachment{}, Closed: map[string]bool{},
		Released: map[string]released{}, Subjects: map[string]subject.SubjectState{},
	}
}

func recordFile(dir string) string { return filepath.Join(dir, "node.json") }

// loadRecord reads what the agent wrote in this boot. Nil: there is none.
func loadRecord(dir, boot string) (*record, error) {
	b, err := os.ReadFile(recordFile(dir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r := newRecord("")
	if err := json.Unmarshal(b, r); err != nil {
		return nil, fmt.Errorf("%s: %w", recordFile(dir), err)
	}
	if r.Version != recordVersion {
		return nil, fmt.Errorf("%s has the version %d, and this agent knows %d", recordFile(dir), r.Version, recordVersion)
	}
	if r.Boot != boot {
		// Only the version counts beyond a reboot, and which blocks others may not have yet.
		fresh := newRecord(boot)
		fresh.Applied = r.Applied
		if r.NAT != nil {
			now, err := uptime()
			if err != nil {
				return nil, err
			}
			fresh.NAT = r.NAT
			fresh.NAT.Restarted(now)
		}
		return fresh, nil
	}
	_, err = r.tracker()
	return r, err
}

// save replaces node.json. It is on the disk when save returns.
func (r *record) save(dir string) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	// Always the same name, so that a crash leaves one file at most.
	tmp := recordFile(dir) + ".new"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp, recordFile(dir)); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func (r *record) tracker() (*subject.Tracker, error) {
	t := subject.NewTracker(subject.NodeTier)
	for k, s := range r.Subjects {
		if err := t.Restore(k, s); err != nil {
			return nil, fmt.Errorf("the record of %s: %w", k, err)
		}
	}
	return t, nil
}

// tidy takes away what no longer decides anything. ordered is HostState.spec.close.
//
// A detached attachment goes once its epoch is below the active one of its interface on this host. That
// one never gets lower, so it answers each late call as the entry did: an Attach and a Promote are
// STALE_EPOCH, and a Detach finds nothing to do. The call brings its epoch along, and an attachment has
// only one. Until then the entry has to stay, however old it is: a copy of the Attach may still be on its
// way, and would make a tap for a VM that is gone. So the last entry stays for each interface whose VM ended
// or moved away, some 250 bytes, until it comes back or the host restarts. So does each target of a live
// move that came to nothing, until the VM is active here at a later epoch.
//
// Closed is for what may still be attached, and for the word to the provider. An attachment that was
// detached never comes back, and if the provider orders it once more, it is closed once more.
func (r *record) tidy(ordered []string) {
	over := func(id string) bool {
		a, there := r.Released[id]
		return there && a.Epoch > 0 && a.Epoch < r.Subjects[a.key()].Active && !slices.Contains(ordered, id)
	}
	for id := range r.Closed {
		if _, detached := r.Released[id]; detached && !slices.Contains(ordered, id) {
			delete(r.Closed, id)
		}
	}
	for k, s := range r.Subjects {
		s.ReleasedIDs = without(s.ReleasedIDs, over)
		s.ReleasedTargets = without(s.ReleasedTargets, func(epoch int64) bool { return epoch < s.Active })
		r.Subjects[k] = s
	}
	maps.DeleteFunc(r.Released, func(id string, _ released) bool { return over(id) })
}

// without returns nil, not an empty slice, if nothing is left, as a record that was read has it.
func without[T any](all []T, gone func(T) bool) (left []T) {
	for _, v := range all {
		if !gone(v) {
			left = append(left, v)
		}
	}
	return left
}

func (r *record) clone() *record {
	b, _ := json.Marshal(r)
	c := newRecord("")
	_ = json.Unmarshal(b, c)
	return c
}

// uptime is how long the host is up. Nobody can set this clock, and it goes on while the host sleeps.
func uptime() (time.Duration, error) {
	t := unix.Timespec{}
	err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &t)
	return time.Duration(t.Nano()), err
}

// bootID is the kernel's name of this boot of the host. A container reads the host's.
func bootID() (string, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	id := strings.TrimSpace(string(b))
	if err == nil && id == "" {
		err = errors.New("the kernel says no boot id")
	}
	return id, err
}
