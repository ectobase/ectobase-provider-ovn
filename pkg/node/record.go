// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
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
}

// record is node.json: what the agent has to know after a restart. It is of one boot of the host, as no
// tap survives a reboot.
type record struct {
	Version     int                   `json:"version"`
	Boot        string                `json:"boot"`
	Attachments map[string]attachment `json:"attachments,omitempty"`
	// Closed are the attachments whose ports are closed for good, for an order of the provider.
	Closed map[string]bool `json:"closed,omitempty"`
	// Released are those that were detached: a Promote of one stays OK.
	Released map[string]owner                `json:"released,omitempty"`
	Subjects map[string]subject.SubjectState `json:"subjects,omitempty"`
	// Applied is the last version that was in effect. The agent takes no older one of the same history.
	Applied *v1alpha1.Version `json:"applied,omitempty"`
}

func newRecord(boot string) *record {
	return &record{
		Version: recordVersion, Boot: boot, Attachments: map[string]attachment{}, Closed: map[string]bool{},
		Released: map[string]owner{}, Subjects: map[string]subject.SubjectState{},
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
		// Only the version counts beyond a reboot.
		fresh := newRecord(boot)
		fresh.Applied = r.Applied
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

func (r *record) clone() *record {
	b, _ := json.Marshal(r)
	c := newRecord("")
	_ = json.Unmarshal(b, c)
	return c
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
