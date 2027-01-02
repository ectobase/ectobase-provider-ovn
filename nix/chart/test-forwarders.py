# The script of make test-forwarders (checks.vm-forwarders). What the VMs of customers do and see is in test-forwarders.sh; this
# takes the power from machines, and what is between them. RUN names some of the parts.
import json
import os
import time

edges = {"edge-1": edge1, "edge-2": edge2, "edge-3": edge3}


# What a forwarder did with the packets: its flows with their counts, its connections, and what was dropped. It is done by the programs of the container of
# Open vSwitch, whatever runs that one.
DID = r"""set +e
if ! pid=$(pidof -s ovs-vswitchd); then echo "-- Open vSwitch does not run"; else
  mapfile -d '' -t its < /proc/$pid/environ
  enter=$(command -v nsenter)
  v() { timeout 20 env -i "${its[@]}" $enter -t $pid -m -p -- "$@" 2>&1; }
  echo "-- flows that had packets"; v ovs-ofctl -O OpenFlow15 dump-flows br-edge | grep -v 'n_packets=0,' | cut -c1-400
  echo "-- meters and ports"; v ovs-ofctl -O OpenFlow15 meter-stats br-edge; v ovs-ofctl -O OpenFlow15 dump-ports br-edge
  echo "-- connections"; v ovs-appctl dpctl/dump-conntrack | grep port=7000 | head -n 200
  echo "-- dropped"; v ovs-appctl dpctl/show | head -n 5; v ovs-appctl coverage/show | grep -i drop
fi
ip -s link"""


def part(name):
    status, out = kube.execute(f"test-forwarders {name} 2>&1", timeout=1500)
    print(out, flush=True)
    if status != 0:
        for m in edges.values():
            print(m.execute("ip route; ip -6 route; nft list ruleset | head -n 60; journalctl --no-pager --lines=40 | cut -c1-300")[1], flush=True)
            print(m.execute(DID, timeout=120)[1], flush=True)
        print(router.execute("ip route; ip -6 route; vtysh -c 'show bgp summary'")[1], flush=True)
    assert status == 0, f"{name} failed: see above"


def says(name):
    """The condition Ready of a Forwarder."""
    f = json.loads(kube.succeed(f"kubectl get forwarders.ovn.ectobase.dev {name} -o json"))
    return next((c for c in f.get("status", {}).get("conditions", []) if c["type"] == "Ready"), {"status": "none"})


def paths(family=""):
    """The addresses of the forwarders that the router sends to."""
    to = {"": "198.51.100.1", "-6": "2001:db8:f::1"}[family]
    out = router.succeed(f"ip {family} route show match {to} proto bgp")
    # With IPv6 that is the link-local address, made of the MAC.
    return {n for n in edges for w in out.split() if w in (f"10.3.0.{n[-1]}", f"fe80::5054:ff:fe12:30{n[-1]}")}


def until(seconds, what, is_so):
    end = time.monotonic() + seconds
    while not is_so():
        assert time.monotonic() < end, what()
        time.sleep(0.5)


def announced(*names):
    began = time.monotonic()
    until(60, lambda: f"the router does not send to {names} alone: {paths()}, {paths('-6')}", lambda: paths() == paths("-6") == set(names))
    print(f"the router sends to {', '.join(names)} after {time.monotonic() - began:.0f} s", flush=True)


def container(machine, name, program):
    """Starts a forwarder as docs/install.md says it for a router."""
    machine.succeed("mkdir -p /etc/ectobase/forwarder /run/forwarder; cp /etc/forwarder/compose.yaml /run/forwarder/")
    for f in ("tls.crt", "tls.key", "provider-ca.crt"):
        text = kube.succeed(f"base64 -w0 /run/forwarders/{name}/{f}").strip()
        machine.succeed(f"umask 077; echo {text} | base64 -d > /etc/ectobase/forwarder/{f}")
    server = kube.succeed("cat /run/forwarders/server").strip()
    address = machine.succeed("ip -4 -json address show eth1").strip()
    address = json.loads(address)[0]["addr_info"][0]["local"]
    machine.succeed(f"printf 'TAG=%s\\nFORWARDER={name}\\nTUNNEL_ADDRESS={address}\\nSERVER={server}\\nMETRICS={address}:9464\\n' $TAG > /run/forwarder/.env")
    machine.succeed(f"for i in $IMAGES; do {program} load -i $i; done", timeout=300)
    if program == "docker":
        # Docker drops what it does not forward itself, if it was Docker that switched forwarding on. Here it was not, so the test does.
        machine.succeed("for c in iptables ip6tables; do $c -P FORWARD DROP; $c -I DOCKER-USER -i edge0 -j ACCEPT; $c -I DOCKER-USER -o edge0 -j ACCEPT; done")
    machine.succeed(f"cd /run/forwarder && {program}-compose up -d", timeout=120)


def spread():
    """What the VMs send goes by each forwarder, and nobody outside reaches one of them first."""
    def sent():
        return {n: int(m.succeed("cat /sys/class/net/edge0/statistics/rx_packets")) for n, m in edges.items() if n != "edge-3"}

    before = sent()
    part("way")
    by = {n: after - before[n] for n, after in sent().items()}
    print(f"packets of the VMs by forwarder: {by}", flush=True)
    assert min(by.values()) > 100, f"a forwarder gets next to nothing: {by}"
    # Only the public ones: what a VPC has inside is something else in the network of the router.
    of_pools = "kubectl get ipaddresses.ovn.ectobase.dev -A -o json | jq -r '.items[] | select(.spec.poolRef) | .status.address'"
    public = kube.succeed(of_pools).split()
    assert len(public) == 4, f"the public addresses are {public}"
    for address in public:
        says = router.succeed(f"carry who {address} 1024 30000 4; carry who {address} 80 31000 1")
        assert set(says.split()) == {"TCP", "UDP", "nobody"}, f"somebody answers at {address}: {says}"


def away():
    """A forwarder loses its power, and comes back. Then another one is there for the first time, and loses its Open vSwitch."""
    part("connect")
    edge2.crash()
    part("go-on")
    announced("edge-1")
    part("new-ones")
    edge2.start()
    edge2.wait_for_unit("multi-user.target")
    announced("edge-1", "edge-2")
    part("go-on")
    part("known")
    container(edge3, "edge-3", "docker")
    part("third")
    announced("edge-1", "edge-2", "edge-3")
    part("go-on")
    part("new-ones")
    switch_away()


def switch_away():
    """Open vSwitch of edge-3 is killed, and its agent is not. What is in the kernel passes packets on for a while, and nothing new gets in."""
    def flows(machine, program):
        """How many the forwarder has there. All have the same ones."""
        container = machine.succeed(f"{program} ps -q --filter label=com.docker.compose.service=vswitchd").strip()
        says = machine.succeed(f"{program} exec {container} ovs-ofctl -O OpenFlow15 dump-aggregate br-edge")
        return int(says.split("flow_count=")[1].split()[0])

    print(f"edge-3 has {flows(edge3, 'docker')} flows, and edge-2 has {flows(edge2, 'podman')}", flush=True)
    part("ask_all_the_time")
    edge3.succeed("cd /run/forwarder && docker-compose kill vswitchd")
    announced("edge-1", "edge-2")
    part("go-on")
    part("one_less")
    part("new-ones")
    edge3.succeed("cd /run/forwarder && docker-compose start vswitchd")
    before = flows(edge2, "podman")
    announced("edge-1", "edge-2", "edge-3")
    has, after = flows(edge3, "docker"), flows(edge2, "podman")
    assert has >= min(before, after), f"edge-3 takes part with {has} flows, and edge-2 has {before} and then {after}"
    print(f"edge-3 takes part again with {has} flows, and edge-2 has {after}", flush=True)
    part("go-on")
    part("new-ones")


def why():
    """What the agent of edge-1 logged when it left or came back: it names the look that failed."""
    return kube.execute("kubectl -n ectobase-edge logs deployment/ovn-forwarder-edge-1 -c node | grep 'whether it is ready' | tail -n 6")[1]


def loss(minutes):
    """A tenth of all packets is lost at edge-1, in each direction. Neither edge-1 nor a host takes that for a reason to do without it."""
    hosts = [json.loads(m.succeed("ip -4 -json address show eth1"))[0]["addr_info"][0]["local"] for m in (kube, hostb)]

    def used(h):
        """The host sends to edge-1 too."""
        return kube.execute(f"curl -sf --max-time 5 http://{h}:9464/metrics | grep '^ectobase_ovn_way_out_forwarder_answers{{forwarder=\"edge-1\"}} 1'")[0] == 0

    # edge-1 is just back, and a host uses it again 5 seconds after the router does.
    until(20, lambda: f"without a loss, not all of {hosts} use edge-1 again", lambda: all(used(h) for h in hosts))
    # BGP is TCP, and its own affair.
    edge1.succeed("nft 'table netdev loss { chain tenth { meta l4proto tcp accept; numgen random mod 10 == 0 counter drop; }; "
                  "chain in { type filter hook ingress devices = { eth1, eth2 } priority -500; jump tenth; }; "
                  "chain out { type filter hook egress devices = { eth1, eth2 } priority -500; jump tenth; }; }'")
    since = says("edge-1")
    for minute in range(minutes):
        for _ in range(60):
            assert paths() == paths("-6") == set(edges), f"with a loss of 10% the router sends to {paths()} and {paths('-6')}: {why()}"
            for h in hosts:
                assert used(h), f"with a loss of 10% the host {h} does not use edge-1: {why()}"
            time.sleep(1)
        assert says("edge-1") == since, f"with a loss of 10%, edge-1 says {says('edge-1')}, and before it was {since}: {why()}"
        lost = edge1.succeed("nft list chain netdev loss tenth | grep -o 'packets [0-9]*'").strip()
        print(f"{minute + 1} minutes with a loss of 10% in each direction, {lost} lost: edge-1 stays", flush=True)
    edge1.succeed("nft delete table netdev loss")


def cut():
    """A forwarder loses its router, the hosts, or all that is large. And then a tenth of everything, which does not make it leave."""
    part("connect")
    for what, rule in {
        "its router": "iifname eth2 drop",
        "the hosts": "iifname eth1 udp dport 6081 drop",
        "what is large": "iifname eth1 udp dport 6081 meta length > 1000 drop",
    }.items():
        edge1.succeed("nft 'add table inet cut; add chain inet cut in { type filter hook prerouting priority -500; }'")
        edge1.succeed(f"nft 'add rule inet cut in {rule}'")
        print(f"edge-1 has lost {what}", flush=True)
        announced("edge-2", "edge-3")
        part("go-on")
        part("new-ones")
        print(f"edge-1 says {says('edge-1')}", flush=True)
        edge1.succeed("nft delete table inet cut")
        announced("edge-1", "edge-2", "edge-3")
    part("go-on")

    loss(5)
    print(f"edge-1 logged\n{why()}", flush=True)


def deaf():
    """A forwarder hears nothing more from the provider, while ports go from one VM to another."""
    part("first")
    edge3.succeed("nft 'add table inet deaf; add chain inet deaf out { type filter hook output priority -500; }; add rule inet deaf out tcp dport 30643 drop'")
    part("late")
    part("out-of-date")
    edge3.succeed("nft delete table inet deaf")
    part("up-to-date")


def calls(name, address, first, n=10):
    """New connections from outside, and packets too: the VM of this name answers each."""
    says = router.succeed(f"carry who {address} 7000 {first} {n}").split()
    assert says == ["TCP"] + [name] * n + ["UDP"] + [name] * n, f"{name} has {address}, and there answers {says}"


class Outside:
    """Connections from outside to a VM, which stay open."""

    ports = iter(range(33000, 40000, 10))

    def __init__(self, name, addresses):
        self.name, self.addresses, self.n = name, addresses, 0

    def opens(self):
        self.n += 1
        for i, a in enumerate(self.addresses):
            at = f"/run/{self.name}-{self.n}-{i}"
            router.succeed(f"CARRY={at} carry open {a} 7000 {next(self.ports)} 10 > {at}.log 2>&1 &")
            router.wait_until_succeeds(f"test -S {at}", timeout=20)
        self.go_on("they were just opened")

    def go_on(self, when):
        for n in range(1, self.n + 1):
            for i, a in enumerate(self.addresses):
                says = router.succeed(f"CARRY=/run/{self.name}-{n}-{i} carry ask").split()
                assert says == [f"{self.name}={self.name}"] * 10, f"{when}, of the connections to {a} from outside some are gone: {says}"

    def end(self):
        for n in range(1, self.n + 1):
            for i in range(len(self.addresses)):
                router.execute(f"CARRY=/run/{self.name}-{n}-{i} carry freeze")
        self.n = 0


def own():
    """VMs with a public address of their own: live moves, a forwarder and a host that are cut off, and an attack."""
    part("own-start")
    mine, others = ([*line.split()] for line in kube.succeed("cat /run/own.addresses").splitlines())
    out, beside = Outside("own", mine), Outside("beside", others)
    ports = iter(range(40000, 60000, 20))

    def works(when):
        for name, addresses in ("own", mine), ("beside", others):
            for a in addresses:
                calls(name, a, next(ports))
        out.go_on(when)
        beside.go_on(when)
        part("own-works")
        print(f"{when}: open connections go on, from both sides, and new ones work", flush=True)

    out.opens()
    beside.opens()

    def moves(times):
        for n in range(times):
            # Somebody new asks every 50 ms, and the VM says something every 10 ms.
            for i, a in enumerate(mine):
                router.succeed(f"CARRY=/run/new-{i} carry new {a} 7000 {7101 + i} > /run/new-{i}.log 2>&1 &")
            part("own-move")
            for i, family in enumerate(("IPv4", "IPv6")):
                says = router.succeed(f"CARRY=/run/new-{i} carry gap").split()
                assert says[0] == "silent", f"new connections to {mine[i]} after a live move: {says}"
                silent, lost, after = int(says[1]), int(says[3]), int(says[5])
                print(f"live move {n + 1}, {family}: the VM was silent for {silent} ms. Nobody new was answered for {lost} ms, until {after} ms after the VM was there again", flush=True)
                assert after < 5000, f"new connections to {mine[i]} had to wait for {after} ms after a live move"
            works(f"after live move {n + 1}")
            out.opens()

    moves(4)

    # A forwarder is cut off from everybody, and the VM moves while it is.
    all_of_them = paths()
    edge1.succeed("nft 'table inet cut { chain in { type filter hook prerouting priority -500; iifname { eth1, eth2 } drop; }; "
                  "chain out { type filter hook output priority -500; oifname { eth1, eth2 } drop; }; }'")
    announced(*(all_of_them - {"edge-1"}))
    works("without edge-1")
    moves(1)
    edge1.succeed("nft delete table inet cut")
    announced(*all_of_them)
    works("edge-1 is back")

    attack(mine, out, beside, ports)

    # A host is cut off from everybody, with the VM on it, which goes on there until the host stops it.
    part("own-before")
    hostb.succeed("nft 'table inet cut { chain in { type filter hook prerouting priority -500; iifname { eth1, eth2 } drop; }; "
                  "chain out { type filter hook output priority -500; oifname { eth1, eth2 } drop; }; }'")
    out.end()
    part("own-again")
    for a in mine:
        calls("again", a, next(ports))
    beside.go_on("host-2 is cut off")
    hostb.succeed("nft delete table inet cut")
    end = time.monotonic() + 30
    while time.monotonic() < end:
        for a in mine:
            calls("again", a, next(ports))
        time.sleep(0.5)
    part("own-back")
    for a in mine:
        calls("again", a, next(ports))
    beside.go_on("host-2 is back")
    beside.end()
    part("own-end")


def attack(mine, out, beside, ports):
    """Somebody outside floods one/own, at a port that its group refuses and then at one that it allows. two/beside is at the same host."""
    if kube.succeed("kubectl -n one get machines.compute.ectobase.dev own -o jsonpath='{.status.host}'") != "host-1":
        part("own-move")
    router.succeed("ip route add blackhole 198.18.0.0/15")  # nobody is there
    for port, what in (9, "refuses"), (7999, "allows"):
        # Enough for the 2000 connections that the VM may have. With 20,000 a second the network between these machines stops for everybody,
        # BGP too. make test-ovn has the attack with more.
        router.succeed(f"carry flood {mine[0]} {port} 30 3000 > /run/flood.log 2>&1 &")
        time.sleep(5)
        for _ in range(3):
            for a in beside.addresses:
                calls("beside", a, next(ports))
            beside.go_on("during the attack")
            out.go_on("during the attack")
            if what == "refuses":
                for a in mine:
                    calls("own", a, next(ports))
        taken = [int(kube.succeed(f"cat /proc/sys/net/netfilter/nf_conntrack_{f}")) for f in ("count", "max")]
        router.wait_until_succeeds("grep 'packets a second' /run/flood.log", timeout=60)
        print(f"the group of one/own {what} the attack: {router.succeed('cat /run/flood.log').strip()}. Its host has {taken[0]} of {taken[1]} connections, and two/beside does not notice it", flush=True)
    # What nobody answers is forgotten after 30 s.
    router.wait_until_succeeds(f"carry who {mine[0]} 7000 {next(ports)} 10 | grep -q 'TCP{' own' * 10}'", timeout=60)
    router.succeed("ip route del blackhole 198.18.0.0/15")


def host():
    """A host loses its power, comes back, loses it again and is deleted."""
    part("before-lost")
    # It comes back as a machine that is installed anew: Open vSwitch has no bridge.
    # The databases of OVN are in the pod's directory, which is there again after a boot, and so is the file that lets ovn-controller start.
    hostb.succeed("rm -r /var/lib/openvswitch; test -e /var/lib/kubelet/pods/*/volumes/*/run-ovn/filled; rm /var/lib/kubelet/pods/*/volumes/*/run-ovn/*; sync")
    hostb.crash()
    part("lost")
    hostb.start()
    part("back")
    hostb.crash()
    part("deleted")


start_all()
part("start")
container(edge2, "edge-2", "podman")
part("open")
announced("edge-1", "edge-2")
# shared is before own: that cuts off host-2, and one/app then starts again on host-1, where nobody sets it up.
for name in os.environ.get("ECTOBASE_VMTEST_RUN", "").split() or ["way", "away", "cut", "deaf", "restore", "shared", "own", "host"]:
    {"way": spread, "away": away, "cut": cut, "deaf": deaf, "own": own, "host": host}.get(name, lambda: part(name))()
