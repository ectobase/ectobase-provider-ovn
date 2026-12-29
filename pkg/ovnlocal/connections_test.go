// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// What the kernel has is compared with what each port should have.
func TestUnlimitedConnections(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ovs-vswitchd.pid"), []byte("7\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(dir, "ovs-vswitchd.7.ctl"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	kernel := map[string]int{}
	var refuses any
	most := 0
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			var q struct {
				Method string
				Params []string
			}
			said := "default limit=0\n"
			if err := json.NewDecoder(c).Decode(&q); err != nil || q.Method != "dpctl/ct-get-limits" || len(q.Params) != 2 {
				said = "what?"
			} else {
				zones := strings.Split(strings.TrimPrefix(q.Params[1], "zone="), ",")
				most = max(most, len(zones))
				for _, z := range zones {
					said += fmt.Sprintf("zone=%s,limit=%d,count=3\n", z, kernel[z])
				}
			}
			_ = json.NewEncoder(c).Encode(map[string]any{"id": 0, "result": said, "error": refuses})
			_ = c.Close()
		}
	}()
	want, bridge := map[string]int{}, map[string]string{"ct-zone-other": "999"}
	for i := range 250 {
		port, zone := fmt.Sprintf("p%03d", i), fmt.Sprint(i+1)
		want[port], bridge["ct-zone-"+port], kernel[zone] = 8000+i, zone, 8000+i
	}
	says := func(parts ...string) {
		t.Helper()
		got := unlimitedConnections(t.Context(), dir, want, bridge)
		for _, p := range parts {
			if p == "" && got != "" || !strings.Contains(got, p) {
				t.Errorf("it says %q, not %q", got, p)
			}
		}
	}
	says("")
	if most > 100 {
		t.Errorf("it asked for %d zones at once", most)
	}
	delete(kernel, "18")
	says(" 1 VM interfaces", "p017")
	kernel["5"] = 1
	says(" 2 VM interfaces", "p004")
	delete(bridge, "ct-zone-p001")
	says(" 3 VM interfaces", "p001")
	refuses = "failed to get conntrack limit Operation not supported"
	says("nobody knows", "not supported")
}
