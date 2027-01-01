// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package linux

import (
	"encoding/binary"
	"net/netip"

	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/internal/nft"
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
		nft.Attributes(m[nl.SizeofNfgenmsg:], func(kind uint16, v, _ []byte) {
			if kind != elementsList {
				return
			}
			nft.Attributes(v, func(_ uint16, v, _ []byte) {
				nft.Attributes(v, func(kind uint16, v, _ []byte) {
					if kind != elementKey {
						return
					}
					nft.Attributes(v, func(kind uint16, v, _ []byte) {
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
