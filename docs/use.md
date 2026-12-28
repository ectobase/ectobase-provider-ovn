---
title: "Use"
description: "Make a VPC and a subnet, give a VM an interface, and keep an address"
---

# Use

The operator has made the class `ovn` ([Install](install.md#class)). All objects are in your own namespace.

## A VPC with a subnet { #vpc }

```yaml
apiVersion: ovn.ectobase.dev/v1alpha1
kind: VPC
metadata:
  name: shop
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: Subnet
metadata:
  name: web
spec:
  vpcRef: {name: shop}
  ipv4: 10.0.1.0/24
  ipv6: fd12:3456:789a:1::/64
```

```sh
kubectl wait vpcs.ovn.ectobase.dev/shop subnets.ovn.ectobase.dev/web --for=condition=Ready --timeout=1m
```

- **All subnets of a VPC reach each other.** Another VPC is never reached, and may have the same addresses.
- **IPv4 is a range from /8 to /29, IPv6 a /64 of `fd00::/8`.** A subnet has one of them or both. The first address of each is the gateway's.
- **Neither can be changed later.** Make another subnet for that.

## A VM in it { #machine }

```yaml
# in spec of the Machine
interfaces:
  - name: eth0
    attachment:
      className: ovn
      ref: {apiGroup: ovn.ectobase.dev, kind: Subnet, name: web}
```

The rest of the Machine is that of [The first Machine](https://ectobase.dev/operate/first-machine/). The guest gets its addresses, the gateway and the MTU
by DHCP and DHCPv6. It gets no DNS server. There is [no way out of a VPC yet](status.md#order).

The interface and its addresses go with the Machine. Until then they stay the same, also when it moves.

```sh
kubectl get networkinterfaces.ovn.ectobase.dev,ipaddresses.ovn.ectobase.dev
```

## Keep an interface or an address { #keep }

Make them yourself, and name the interface in place of the subnet. Then the next VM with it has the same addresses and the same MAC.

```yaml
apiVersion: ovn.ectobase.dev/v1alpha1
kind: IPAddress
metadata:
  name: web-1
spec:
  subnetRef: {name: web}
  address: 10.0.1.10        # or family: IPv4 for any free one
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: NetworkInterface
metadata:
  name: web-1
spec:
  subnetRef: {name: web}
  addresses: [web-1]        # leave it out for free ones
```

```yaml
      ref: {apiGroup: ovn.ectobase.dev, kind: NetworkInterface, name: web-1}
```

One VM at a time can have an interface. Another one that names it waits.

## Delete { #delete }

Delete in any order. What is still in use stays, takes nobody new, and goes with its last user. Its condition `Ready` says who that is.
