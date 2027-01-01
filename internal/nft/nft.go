// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package nft talks to the kernel's nftables.
package nft

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// Run runs nft with a script.
func Run(ctx context.Context, script string, args ...string) (string, error) {
	var out, wrong bytes.Buffer
	c := exec.CommandContext(ctx, "nft", args...)
	c.Stdin, c.Stdout, c.Stderr = strings.NewReader(script), &out, &wrong
	if err := c.Run(); err != nil {
		return "", fmt.Errorf("nft: %w: %s", err, strings.TrimSpace(wrong.String()))
	}
	return out.String(), nil
}

// The kernel's names (linux/netfilter/nf_tables.h).
const msgGetGeneration, generationID = 16, 1

// Generation is a number that changes with each change of the rules, whoever makes it.
func Generation() (id uint32, err error) {
	r := nl.NewNetlinkRequest(unix.NFNL_SUBSYS_NFTABLES<<8|msgGetGeneration, 0)
	r.AddData(&nl.Nfgenmsg{NfgenFamily: unix.AF_UNSPEC, Version: nl.NFNETLINK_V0})
	all, err := r.Execute(unix.NETLINK_NETFILTER, 0)
	if err != nil {
		return 0, err
	}
	for _, m := range all {
		if len(m) < nl.SizeofNfgenmsg {
			continue
		}
		Attributes(m[nl.SizeofNfgenmsg:], func(kind uint16, v, _ []byte) {
			if kind == generationID && len(v) == 4 {
				id = binary.BigEndian.Uint32(v)
			}
		})
	}
	if id == 0 {
		return 0, errors.New("nftables does not say its generation")
	}
	return id, nil
}

// Attributes calls f for each attribute of a message of netlink. The type comes without its flags.
func Attributes(b []byte, f func(kind uint16, value, whole []byte)) {
	for len(b) >= 4 {
		size := int(binary.NativeEndian.Uint16(b))
		if size < 4 || size > len(b) {
			return
		}
		f(binary.NativeEndian.Uint16(b[2:])&0x3fff, b[4:size], b[:size])
		b = b[min(len(b), (size+3)&^3):]
	}
}
