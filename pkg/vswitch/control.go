// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package vswitch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Control gives a command to a program of Open vSwitch or OVN, as ovs-appctl does, and returns what it says. dir is where its sockets are.
func Control(ctx context.Context, dir, program, command string, args ...string) (string, error) {
	pid, err := os.ReadFile(filepath.Join(dir, program+".pid"))
	if err != nil {
		return "", err
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", filepath.Join(dir, fmt.Sprintf("%s.%s.ctl", program, strings.TrimSpace(string(pid)))))
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	defer context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })()
	if err := json.NewEncoder(conn).Encode(map[string]any{"id": 0, "method": command, "params": append([]string{}, args...)}); err != nil {
		return "", err
	}
	var answer struct {
		Result string
		Error  any
	}
	if err := json.NewDecoder(conn).Decode(&answer); err != nil {
		return "", fmt.Errorf("%s: %w", command, err)
	}
	if answer.Error != nil {
		return "", fmt.Errorf("%s: %v", command, answer.Error)
	}
	return answer.Result, nil
}

// Run names the run of ovs-vswitchd that is there, or is "" without one. Another one wrote its pid file anew, but in a container it may have the same pid.
func Run(dir string) (string, error) {
	f, err := os.Stat(filepath.Join(dir, "ovs-vswitchd.pid"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return f.ModTime().String(), nil
}

// Cache is what the kernel remembers of the flows, for all bridges of the machine together.
type Cache struct {
	// Flows are those that it remembers, and Limit how many Open vSwitch allows right now: it takes less if it cannot look at all of them in time.
	Flows, Limit uint64
	// Missed are the packets so far that it knew nothing for, so that ovs-vswitchd had to look at them, and Lost those of them that had no room there.
	Missed, Lost uint64
}

var inCache = map[string]*regexp.Regexp{
	"upcall/show": regexp.MustCompile(`\(current (\d+)\)[^\n]*\(limit (\d+)\)`),
	"dpctl/show":  regexp.MustCompile(`missed:(\d+) lost:(\d+)`),
}

// Cached asks for it.
func Cached(ctx context.Context, dir string) (c Cache, err error) {
	for command, to := range map[string][2]*uint64{"upcall/show": {&c.Flows, &c.Limit}, "dpctl/show": {&c.Missed, &c.Lost}} {
		says, err := Control(ctx, dir, "ovs-vswitchd", command)
		if err != nil {
			return c, err
		}
		n := inCache[command].FindStringSubmatch(says)
		if n == nil {
			return c, fmt.Errorf("%s says nothing about it: %.200q", command, says)
		}
		for i, v := range to {
			if *v, err = strconv.ParseUint(n[i+1], 10, 64); err != nil {
				return c, err
			}
		}
	}
	return c, nil
}

// Rounds returns once the datapath has forgotten what it remembered from flows that were gone before. Open vSwitch goes over what it remembers in rounds, and this
// waits for the end of one. The first may have begun before, and be past something that has to go. While ovs-vswitchd starts and waits
// for its flows (flow-restore-wait) there are no rounds, and so this waits too.
func Rounds(ctx context.Context, dir string) error {
	for range 2 {
		if _, err := Control(ctx, dir, "ovs-vswitchd", "revalidator/wait"); err != nil {
			return err
		}
	}
	return nil
}
