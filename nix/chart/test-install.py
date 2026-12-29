# The script of make test-install (checks.vm-install): all of it is in test-install.sh.
kube.wait_for_unit("k3s.service")
status, out = kube.execute("test-install 2>&1", timeout=1500)
print(out)
assert status == 0, "the install failed: see above"
