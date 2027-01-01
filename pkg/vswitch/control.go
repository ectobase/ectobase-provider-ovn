// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package vswitch

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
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
