{
  pkgs,
  idd,
  revision,
}: let
  fixtures = pkgs.runCommand "idd-investigation-test-fixtures" {nativeBuildInputs = [pkgs.go];} ''
    export CGO_ENABLED=0 GOPROXY=off GOSUMDB=off HOME="$TMPDIR" GOCACHE="$TMPDIR/go-cache"
    mkdir -p "$out"
    cd ${../packages/idd/go}
    go build -trimpath -o "$out/probe" ./internal/investigator/testdata/probe.go
    go test -c -o "$out/executor.test" ./internal/investigator
    go test -c -o "$out/controller.test" ./internal/controller
    go test -c -o "$out/worker.test" ./cmd/idd-investigator-worker
  '';
  test = pkgs.writeShellScript "test-idd-investigation" ''
    set -euo pipefail
    export PATH=${pkgs.lib.makeBinPath [pkgs.bash pkgs.coreutils pkgs.git pkgs.gnugrep]}
    export IDD_TEST_BWRAP=${pkgs.lib.getExe pkgs.bubblewrap}
    export IDD_TEST_WORKER=${idd}/libexec/idd-investigator-worker
    export IDD_TEST_PROBE=${fixtures}/probe
    printf 'IDD investigation evidence: revision %s\n' ${pkgs.lib.escapeShellArg revision}
    uname -sr
    test "$(ls /sys/class/net)" = lo
    "$IDD_TEST_BWRAP" --version
    check() {
      local -a statuses
      "$1" -test.v -test.timeout=45s -test.run="^$2$" | tee "/tmp/$2.log" || {
        statuses=("''${PIPESTATUS[@]}")
        printf 'Isolated fixture %s failed (test exit=%s, tee exit=%s)\n' \
          "$2" "''${statuses[0]}" "''${statuses[1]}" >&2
        return 1
      }
      grep -F -- "--- PASS: $2 (" "/tmp/$2.log"
      if grep -Fq -- '--- SKIP:' "/tmp/$2.log"; then
        return 1
      fi
    }
    check ${fixtures}/executor.test TestIsolatedSyntheticExecution
    check ${fixtures}/controller.test TestAdmittedIsolatedInvestigation
    check ${fixtures}/controller.test TestIsolatedInvestigationReportDelivery
    check ${fixtures}/controller.test TestIsolatedPRInvestigationReportDelivery
    check ${fixtures}/controller.test TestIsolatedVerificationDelivery
    check ${fixtures}/worker.test TestWorkerResourceLimits
    ${pkgs.lib.getExe pkgs.python3} ${../tests/idd-verification-cli.py} ${pkgs.lib.getExe idd} issue
    ${pkgs.lib.getExe pkgs.python3} ${../tests/idd-verification-cli.py} ${pkgs.lib.getExe idd} pr

    ${pkgs.lib.getExe pkgs.python3} -I - "$IDD_TEST_WORKER" <<'PY'
    from pathlib import Path
    import subprocess
    import sys
    import time

    limit_bytes = 1 << 30
    limit_kib = limit_bytes // 1024
    with subprocess.Popen(
        [sys.argv[1]],
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        cwd="/",
        env={"GOMAXPROCS": "1", "GOMEMLIMIT": "32MiB"},
    ) as worker:
        try:
            proc = Path(f"/proc/{worker.pid}")
            expected_limits = [str(limit_bytes)] * 2
            deadline = time.monotonic() + 15
            while time.monotonic() < deadline:
                if worker.poll() is not None:
                    _, stderr = worker.communicate(timeout=15)
                    raise AssertionError(f"Worker exited before setting RLIMIT_AS: {worker.returncode}, {stderr!r}")
                limits = (proc / "limits").read_text().splitlines()
                actual_limits = next(line.split()[3:5] for line in limits if line.startswith("Max address space"))
                if actual_limits == expected_limits:
                    break
                time.sleep(0.01)
            else:
                raise AssertionError("Worker did not set both RLIMIT_AS limits to 1 GiB before the deadline")

            status = (proc / "status").read_text().splitlines()
            peak_kib = next(int(line.split()[1]) for line in status if line.startswith("VmPeak:"))
            measurement = f"Packaged worker VmPeak: {peak_kib:,} KiB; RLIMIT_AS: {limit_kib:,} KiB"
            assert peak_kib <= limit_kib, measurement

            stdout, stderr = worker.communicate(b"startup probe", timeout=15)
            assert worker.returncode == 0, (worker.returncode, stderr.decode(errors="replace"))
            assert stdout == b"synthetic model: startup probe", stdout
            print(measurement)
        finally:
            if worker.poll() is None:
                worker.kill()
    PY
  '';
in
  pkgs.testers.runNixOSTest {
    name = "idd-investigation-isolation";
    # Allow emulation on CI without changing the guest isolation requirements.
    requiredFeatures.kvm = false;
    nodes.machine = {lib, ...}: {
      virtualisation = {
        memorySize = 1024;
        vlans = [];
        additionalPaths = [test];
        # An empty argument list makes QEMU add its default NIC.
        qemu.networkingOptions = lib.mkForce ["-nic none"];
      };
      networking.useDHCP = false;
      users.users.investigator = {
        isNormalUser = true;
        uid = 1000;
      };
    };
    testScript = ''
      from datetime import timedelta

      machine.wait_for_unit("multi-user.target", timeout=timedelta(seconds=60))
      print(machine.succeed("${pkgs.util-linux}/bin/runuser -u investigator -- ${test}"))
    '';
  }
