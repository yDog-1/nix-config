{
  inputs,
  pkgs,
  self,
  system,
}: let
  idd = self.packages.${system}.idd;
  iddBash = pkgs.callPackage ../packages/idd/bash.nix {};
in {
  zsh-command-completions =
    pkgs.runCommand "zsh-command-completions-tests" {
      nativeBuildInputs = [pkgs.zsh pkgs.coreutils pkgs.gnugrep pkgs.python3Packages.pip inputs.layat.packages.${system}.layat];
    } ''
      export HOME="$TMPDIR/home"
      export ZDOTDIR="$HOME"
      export XDG_CONFIG_HOME="$HOME/.config"
      export XDG_CACHE_HOME="$HOME/.cache"
      export TERM=xterm-256color
      export NIX_PROFILES=${pkgs.python3Packages.pip}
      mkdir -p "$HOME"
      cp ${self.homeConfigurations.ydog-1.config.home.file."./.zshrc".source} "$HOME/.zshrc"
      zsh -f ${../modules/home/shell/completions/test.zsh}
      touch "$out"
    '';

  issue-dev-standalone =
    pkgs.runCommand "issue-dev-tests" {
      nativeBuildInputs = [pkgs.bashInteractive pkgs.coreutils pkgs.git pkgs.gnugrep pkgs.jq pkgs.python3 pkgs.util-linux];
      SNAPSHOT_CONFIG = "${iddBash}/share/issue-dev";
      AUTOPILOT_DOC = ../docs/issue-dev.md;
    } ''
      bash ${../tests/issue-dev-github.sh}
      bash ${../tests/issue-dev-pr-read.sh}
      bash ${../tests/issue-dev-ci-infra.sh}
      bash ${../tests/issue-dev-recovery.sh}
      python3 -B ${../tests/issue-dev-repair.py}
      bash ${../tests/issue-dev.sh}
      ISSUE_DEV_BIN=${pkgs.lib.getExe iddBash} python3 -B ${../tests/issue-dev-autopilot.py}
      IDD_GO_EXECUTABLE=${idd}/bin/.issue-dev-go bash ${../tests/issue-dev.sh}
      IDD_NATIVE_RECEIPTS=1 OLD_ISSUE_DEV_BIN=${pkgs.lib.getExe iddBash} \
        ISSUE_DEV_BIN=${pkgs.lib.getExe idd} python3 -B ${../tests/issue-dev-autopilot.py}
      touch "$out"
    '';

  idd-golden =
    pkgs.runCommand "idd-golden-contract" {
      nativeBuildInputs = [pkgs.bash pkgs.git pkgs.python3];
      src = pkgs.lib.fileset.toSource {
        root = ../tests;
        fileset = pkgs.lib.fileset.unions [../tests/idd-golden.py ../tests/idd-golden ../tests/idd-compat.py ../tests/issue-dev-autopilot.py];
      };
    } ''
      python3 -B "$src/idd-golden.py" ${pkgs.lib.getExe iddBash}
      python3 -B "$src/idd-golden.py" ${pkgs.lib.getExe idd}
      python3 -B "$src/idd-compat.py" ${pkgs.lib.getExe iddBash} ${pkgs.lib.getExe idd}
      touch "$out"
    '';

  issue-dev = let
    inherit (self.homeConfigurations.ydog-1) config;
    inherit (config.xdg) configFile;
    package = self.packages.${system}.idd;
    configNames = builtins.filter (pkgs.lib.hasPrefix "issue-dev/") (builtins.attrNames configFile);
  in
    assert configNames == ["issue-dev/prompts/implement.md" "issue-dev/prompts/review.md" "issue-dev/repos"];
      pkgs.runCommand "issue-dev-home-manager-integration" {
        nativeBuildInputs = [pkgs.python3];
      } ''
        GH_TOKEN= python3 - "${package}/share/issue-dev" "${configFile."ghron/config.toml".source}" "${configFile."issue-dev/repos".source}" <<'PY'
        import shlex
        import subprocess
        import sys
        import tomllib
        from pathlib import Path

        runtime = Path(sys.argv[1])
        repos = Path(sys.argv[3]).read_text().splitlines()
        package_exe = "${pkgs.lib.getExe package}"
        poll = Path("${pkgs.lib.head config.systemd.user.services.issue-dev-poll.Service.ExecStart}").read_text()
        config_path = Path(sys.argv[2])
        config = tomllib.loads(config_path.read_text())
        # ghron parses the configuration and GraphQL documents before checking for a token.
        startup = subprocess.run(
            ["${pkgs.lib.getExe inputs.ghron.packages.${system}.ghron}", "--once", "--dry-run", "--config", config_path],
            capture_output=True,
            text=True,
        )
        assert (startup.returncode, startup.stderr.strip()) == (1, "ghron: GH_TOKEN is required"), startup
        jobs = config["jobs"]
        assert repos and len(jobs) == len(repos), (repos, jobs)
        queue = (runtime / "initial-queue.graphql").read_text()
        assert 'filterBy: { createdBy: "yDog-1", labels: ["agent:ready"] }' in queue
        assert 'filterBy: { createdBy: "yDog-1", labels: ["agent:autopilot"] }' in queue
        investigation_queue = (runtime / "investigation-queue.graphql").read_text()
        assert 'filterBy: { createdBy: "yDog-1", labels: ["agent:investigate"] }' in investigation_queue
        single_pr = (runtime / "pr.graphql").read_text()
        spread = "...IssueDevPullRequest"
        fragment = "fragment IssueDevPullRequest on PullRequest"
        assert spread in single_pr and fragment in single_pr
        runner = jobs[0]["command"][0]
        assert Path(runner).is_absolute() and Path(runner).name == "issue-dev", runner
        wrapper = Path(runner).read_text()
        assert f'exec {package_exe} "$@"' in wrapper, runner
        assert 'export ISSUE_DEV_LAUNCHER="$0"' in wrapper, runner
        exports = [arg for line in wrapper.splitlines() if line.startswith("export ") for arg in shlex.split(line)[1:]]
        assert "ISSUE_DEV_CONFIG=${config.xdg.configHome}/issue-dev" in exports, runner
        assert "ISSUE_DEV_PROMPTS=${config.xdg.configHome}/issue-dev/prompts" in exports, runner
        assert "ISSUE_DEV_STATE=${config.xdg.stateHome}/issue-dev" in exports, runner
        for action in ("reconcile-issues", "schedule-initial", "reap", "schedule-investigations"):
            assert f'{runner} {action} "$repo"' in poll, poll
        for repo, pr in zip(repos, jobs, strict=True):
            variables = dict(zip(("owner", "name"), repo.split("/"), strict=True))
            graphql = pr["graphql"]
            query = Path(graphql["query_file"])
            assert pr == {
                "command": [runner, "detect-pr", repo],
                "graphql": {
                    "query_file": str(query),
                    "connection": "repository.pullRequests",
                    "variables": variables,
                },
            }, pr
            assert query == runtime / "open-prs.graphql", query
            batch = query.read_text()
            assert spread in batch and fragment in batch
            assert batch.partition(fragment)[2] == single_pr.partition(fragment)[2], query
        print("issue-dev generated repository config and PR queries passed")
        PY
        touch "$out"
      '';

  sheldon-sync =
    pkgs.runCommand "sheldon-sync-tests" {
      nativeBuildInputs = [pkgs.bash pkgs.coreutils pkgs.diffutils];
    } ''
      bash ${../modules/home/shell/sheldon/test-sync.sh} ${../modules/home/shell/sheldon/sync.sh}
      touch "$out"
    '';

  pre-commit-check = inputs.git-hooks.lib.${system}.run {
    src = ../.;
    hooks = {
      actionlint.enable = true;
      alejandra.enable = true;
      deadnix.enable = true;
      prettier = {
        enable = true;
        excludes = ["^layat/ydog-1/files/\\.config/dms/settings\\.json$"];
      };
      statix = {
        enable = true;
        pass_filenames = true;
        entry = "${pkgs.writeShellScript "statix-pre-commit" ''
          set -e

          for file in "$@"; do
            ${pkgs.lib.getExe pkgs.statix} check --format errfmt "$file"
          done
        ''}";
      };
      stylua = {
        enable = true;
        types_or = ["lua"];
      };
    };
  };

  nixos-ydog-1 = self.nixosConfigurations.ydog-1.config.system.build.toplevel;
  home-ydog-1 = self.homeConfigurations."ydog-1".activationPackage;
  layat-ydog-1 = self.layat.${system}.ydog-1;
}
