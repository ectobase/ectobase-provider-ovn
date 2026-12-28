# The script of make test-ovn (checks.vm-ovn): the Go tests of this directory, in the VM of nix/lab.
import os

tests = "/run/lab/bin/ovn.test -test.v -test.run '" + os.environ.get("ECTOBASE_VMTEST_RUN", "") + "' 2>&1"
quick = "/run/lab/bin/ovn.test -test.v -test.run 'TestPing|TestPrograms' 2>&1"

lab.start()
lab.wait_for_unit("multi-user.target")
print(lab.succeed("lab up 2"))
lab.copy_from_host(os.environ["ECTOBASE_VMTEST_BIN"], "/run/build")
print(lab.succeed("lab load /run/build"))

with subtest("the tests pass"):
    print(lab.succeed(tests))

if not os.environ.get("ECTOBASE_VMTEST_RUN"):
    with subtest("two of them fail while the OVN of a host does not run"):
        lab.succeed("lab stop h2 ovn-controller")
        out = lab.fail(quick)
        assert "--- FAIL: TestPing" in out and "--- FAIL: TestPrograms" in out, out
        lab.succeed("lab start h2 ovn-controller")

    with subtest("and pass again when it does"):
        lab.succeed(quick)
