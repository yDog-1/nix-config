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
