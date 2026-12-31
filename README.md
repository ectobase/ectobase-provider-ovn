<p align="center"><img src="docs/assets/logo.svg" alt="ectobase" width="240"></p>

# ectobase-provider-ovn

A network provider on [OVN](https://www.ovn.org/) that gives the VMs of [ectobase](https://github.com/ectobase/ectobase)
VPCs.

**There is no release yet.** VPCs and subnets with IPv4 and IPv6 are built, with security groups, load balancers inside a VPC, a shared way out, moves and the cut-off of a lost host.
Everything else on this page is planned.

**Documentation: [ovn.ectobase.dev](https://ovn.ectobase.dev)** says how to install and use it, and has its limits and what comes next.

## What it does, and will do

- VPCs with subnets, routing between them, and addresses that may overlap between VPCs
- IPv4 and IPv6, and one address management for everything that has an address
- security groups, by address or by group
- load balancers inside a VPC, with health checks
- a shared way out (NAT), by an address of the host, for each VPC that has a `NATGateway`. All others are isolated
- public addresses from a pool of the operator. They can be reserved, and nothing uses them yet
- next: their use for VPCs and VMs, and load balancers for the outside
- after the first release: private service connect, peering, multicast between VMs

## How it works

- **Every host runs a complete OVN of its own.** No OVN database is shared between hosts.
- **The control plane is the provider's.** It knows every VPC and where every VM is. Hosts watch only the VPCs that they
  have a VM in.
- **If the provider is away, running traffic goes on.** New VMs and changes wait.
- **A lost host is cut off** by all others, without its help.

[ectobase#9](https://github.com/ectobase/ectobase/issues/9) has the decisions, the limits and the order of the work.

For a small provider that runs today, see [ectobase-provider-evpn](https://github.com/ectobase/ectobase-provider-evpn).
ectobase is a prototype. Nobody runs it in production yet.

## Build it

[Nix](https://nixos.org/download/) brings every tool:

```sh
nix develop
make build lint test
nix run .#docs-serve   # the documentation, while you edit it
```

## License

[Apache-2.0](LICENSE)
