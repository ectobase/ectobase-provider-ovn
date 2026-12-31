# The script of make test-hosts (checks.vm-hosts). What happens is in test-hosts.sh; only this can take the power
# from a host. RUN names some of the parts.
import os


def part(name):
    status, out = kube.execute(f"test-hosts {name} 2>&1", timeout=1500)
    print(out, flush=True)
    if status != 0:
        print(hostb.execute("journalctl --no-pager --lines=60 --unit='ectobase-vm-*' --unit=k3s")[1], flush=True)
    assert status == 0, f"{name} failed: see above"


start_all()
part("up")
for name in os.environ.get("ECTOBASE_VMTEST_RUN", "").split() or ["moves", "groups", "restarts", "way-out", "closed", "dropped", "balancer", "power"]:
    if name == "balancer":
        part("balancer")
        hostb.crash()
        part("balancer-lost")
        hostb.start()
        part("balancer-back")
        continue
    if name != "power":
        part(name)
        continue
    part("before-lost")
    hostb.crash()
    part("lost")
    hostb.start()
    part("back")
