// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"os"
	"reflect"
	"testing"

	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

func full(t *testing.T, boot string) *record {
	t.Helper()
	r := newRecord(boot)
	who := owner{"m", "eth0", 3}
	r.Attachments["a"] = attachment{owner: who, Bytes: []byte("context"), MTU: 1400}
	r.Closed["a"] = true
	r.Released["b"] = released{owner: owner{"m", "eth0", 2}}
	r.Applied = &v1alpha1.Version{}
	tr, err := r.tracker()
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.Acquire(who.key(), "a", who.Epoch, subject.Active); err != nil {
		t.Fatal(err)
	}
	for _, k := range tr.SubjectIDs() {
		r.Subjects[k], _ = tr.Snapshot(k)
	}
	return r
}

func TestRecordSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	if r, err := loadRecord(dir, "boot"); r != nil || err != nil {
		t.Fatalf("an empty directory gives %v, %v", r, err)
	}
	want := full(t, "boot")
	if c := want.clone(); !reflect.DeepEqual(c, want) {
		t.Errorf("the copy is %+v, not %+v", c, want)
	}
	if err := want.save(dir); err != nil {
		t.Fatal(err)
	}
	got, err := loadRecord(dir, "boot")
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%v: got %+v, not %+v", err, got, want)
	}
	tr, err := got.tracker()
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.Acquire("m/eth0", "older", 2, subject.Active); err == nil {
		t.Error("an older epoch got the interface after the restart")
	}
}

// No tap survives a reboot. The version does count: the API may be one that was restored.
func TestRecordAfterAReboot(t *testing.T) {
	dir := t.TempDir()
	old := full(t, "one")
	if err := old.save(dir); err != nil {
		t.Fatal(err)
	}
	want := newRecord("two")
	want.Applied = old.Applied
	if got, err := loadRecord(dir, "two"); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%v: got %+v, not %+v", err, got, want)
	}
}

// Whoever cannot read the record must not take it for an empty one.
func TestRecordThatCannotBeRead(t *testing.T) {
	for name, content := range map[string]string{"half": `{"version": 1, "boot`, "newer": `{"version": 2, "boot": "b"}`, "empty": ""} {
		dir := t.TempDir()
		if err := os.WriteFile(recordFile(dir), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if r, err := loadRecord(dir, "b"); err == nil {
			t.Errorf("%s: no error, but %+v", name, r)
		}
	}
	// What a crash left while it wrote is no record.
	dir := t.TempDir()
	want := full(t, "b")
	if err := want.save(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(recordFile(dir)+".new", []byte(`{"ver`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := loadRecord(dir, "b"); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%v: got %+v, not %+v", err, got, want)
	}
}

// The same attachment has the same tap after an update of the agent.
func TestTapName(t *testing.T) {
	a, b := TapName("an attachment"), TapName("another one")
	if a == b || len(a) != 15 || len(b) != 15 {
		t.Errorf("%q and %q", a, b)
	}
	if a != TapName("an attachment") {
		t.Error("it changes")
	}
}
