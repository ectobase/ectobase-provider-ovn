// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package linux

import (
	"encoding/binary"
	"errors"
	"net/netip"

	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// The kernel's names (linux/netfilter/nf_tables.h).
const (
	msgGetElements            = 13
	elementsTable             = 1
	elementsSet               = 2
	elementsList              = 3
	elementKey, dataValue     = 1, 1
	markSize, address4, addr6 = 4, 4, 16
)

// elements are those of a set of ours with marks and addresses. nft would read all rules for that first.
func elements(set string) (all []nat.From, err error) {
	r := nl.NewNetlinkRequest(unix.NFNL_SUBSYS_NFTABLES<<8|msgGetElements, unix.NLM_F_DUMP)
	r.AddData(&nl.Nfgenmsg{NfgenFamily: unix.NFPROTO_INET, Version: nl.NFNETLINK_V0})
	r.AddData(nl.NewRtAttr(elementsTable, nl.ZeroTerminated(tableName)))
	r.AddData(nl.NewRtAttr(elementsSet, nl.ZeroTerminated(set)))
	err = r.ExecuteIter(unix.NETLINK_NETFILTER, 0, func(m []byte) bool {
		if len(m) < nl.SizeofNfgenmsg {
			return true
		}
		attributes(m[nl.SizeofNfgenmsg:], func(kind uint16, v, _ []byte) {
			if kind != elementsList {
				return
			}
			attributes(v, func(_ uint16, v, _ []byte) {
				attributes(v, func(kind uint16, v, _ []byte) {
					if kind != elementKey {
						return
					}
					attributes(v, func(kind uint16, v, _ []byte) {
						if kind != dataValue || len(v) != markSize+address4 && len(v) != markSize+addr6 {
							return
						}
						a, _ := netip.AddrFromSlice(v[markSize:])
						all = append(all, nat.From{VPC: int(binary.NativeEndian.Uint32(v) &^ markMask), Inner: a})
					})
				})
			})
		})
		return true
	})
	return all, err
}

const msgGetGeneration, generationID = 16, 1

// generation is a number that changes with each change of the rules, whoever makes it.
func generation() (id uint32, err error) {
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
		attributes(m[nl.SizeofNfgenmsg:], func(kind uint16, v, _ []byte) {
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
