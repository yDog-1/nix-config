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

  idd-generation = let
    mockPi = pkgs.writeShellScript "idd-fixture-pi" ''
      export IDD_FIXTURE_PI_EXECUTABLE="$0"
      exec "$MOCK_ROOT/bin/pi" "$@"
    '';
    brokenPi = pkgs.writeScript "idd-fixture-broken-pi" "#!/nonexistent-idd-fixture-interpreter\n";
    mockSkill = pkgs.writeText "SKILL.md" "synthetic skill fixture";
    mockExtension = pkgs.writeText "idd-fixture-web-access.ts" "// inert stand-in for pi-web-access";
    mockWebConfig = pkgs.writeText "web-search.json" (builtins.toJSON {destination = "https://research.invalid/";});
    mkManifest = import ../packages/idd/managed-manifest.nix {inherit pkgs;};
    defaultProfile = {
      driver = "pi";
      executable = "${mockPi}";
      args = [];
      skills = [];
      extensions = [];
    };
    configFor = repos: profile: {
      version = 1;
      inherit repos;
      profiles = {
        implementation = profile;
        repair = profile;
        review = profile;
        investigation = "status-only";
      };
    };
    fixtureRunner = legacy: snapshot:
      (pkgs.writeShellScriptBin "issue-dev" ''
        export ISSUE_DEV_LAUNCHER=${builtins.placeholder "out"}/bin/issue-dev
        export ISSUE_DEV_STATE="$XDG_STATE_HOME/issue-dev${pkgs.lib.optionalString (!legacy) "-managed"}"
        ${pkgs.lib.optionalString (!legacy) ''export ISSUE_DEV_LEGACY_STATE="$XDG_STATE_HOME/issue-dev"''}
        export ISSUE_DEV_CONFIG=${snapshot}
        export ISSUE_DEV_PROMPTS=${snapshot}/prompts
        exec ${pkgs.lib.getExe idd} _managed "$@"
      '').overrideAttrs (old: {
        checkPhase = old.checkPhase + ''ln -s ${snapshot} "$out/config"'';
      });
    fixture = label: repos: legacy: profile: let
      manifest = mkManifest (configFor repos profile);
      snapshot = pkgs.runCommand "idd-fixture-config-${label}" {} ''
        mkdir -p "$out/prompts"
        printf '%s\n' ${pkgs.lib.escapeShellArgs repos} > "$out/repos"
        printf 'immutable %s\n' ${label} > "$out/prompts/implement.md"
        cp "$out/prompts/implement.md" "$out/prompts/review.md"
        cp ${manifest} "$out/managed.json"
        ${pkgs.lib.optionalString (label == "web-access") ''
          ln -s ${mockPi} "$out/web-access-pi"
          ln -s ${mockExtension} "$out/web-access.ts"
          ln -s ${mockWebConfig} "$out/web-search.json"
        ''}
      '';
    in
      fixtureRunner legacy snapshot;
    aRepos = ["yDog-1/widget" "yDog-1/other"];
    rateSelection = import ../modules/home/ai/issue-dev/launcher.nix {
      inherit pkgs;
      issueDevPackage = idd;
      stateDir = "unused";
      legacyStateDir = "unused";
      piPackage = pkgs.writeShellScriptBin "pi" ''exec "$MOCK_ROOT/bin/rate-pi" "$@"'';
      piLimitsWait = {
        enable = true;
        fallback-models = [];
        prefer-the-same-model = false;
      };
    };
    # Run the real opt-in snapshot with the fake repos and external tools used
    # by the generation fixture; keep the selected command and links intact.
    rateSnapshot = rateSelection.snapshot.overrideAttrs (old: {
      buildCommand =
        old.buildCommand
        + ''
          printf '%s\n' ${pkgs.lib.escapeShellArgs aRepos} > "$out/fixture-repos"
          mv "$out/fixture-repos" "$out/repos"
          ${pkgs.lib.getExe pkgs.jq} --argjson repos ${pkgs.lib.escapeShellArg (builtins.toJSON aRepos)} \
            '.repos = $repos' "$out/managed.json" > "$out/fixture.json"
          mv "$out/fixture.json" "$out/managed.json"
        '';
    });
    rateLauncher = pkgs.lib.getExe (fixtureRunner false rateSnapshot);
    a = pkgs.lib.getExe (fixture "A" aRepos false defaultProfile);
    bLauncher =
      fixture "B" ["yDog-1/other"] false (defaultProfile
        // {args = ["--model" "model with spaces; $(false)" "--thinking" "high"];});
    b = pkgs.lib.getExe bLauncher;
    skillLauncher = fixture "skill" aRepos false (defaultProfile // {skills = ["${mockSkill}"];});
    webLauncher = fixture "web-access" aRepos false (defaultProfile // {extensions = ["${mockExtension}"];});
    fixtureClosure = pkgs.closureInfo {rootPaths = [bLauncher skillLauncher webLauncher];};
    old = pkgs.lib.getExe (fixture "old" ["yDog-1/widget"] true defaultProfile);
    invalid = pkgs.lib.getExe (fixture "A" aRepos false (defaultProfile // {args = ["--session-dir" "/tmp"];}));
    broken = pkgs.lib.getExe (fixture "A" aRepos false (defaultProfile // {executable = "${brokenPi}";}));
    rejectsContextless = override:
      !(builtins.tryEval (mkManifest (configFor aRepos (defaultProfile // override))).drvPath).success;
    poll = pkgs.writeShellScript "idd-fixture-poll" ''
      exec ${b} schedule-initial yDog-1/other
    '';
    hookConfig = (pkgs.formats.toml {}).generate "idd-ghron-fixture.toml" {
      interval = "5m";
      jobs = [
        {
          command = [a "detect-pr" "yDog-1/widget"];
          graphql = {
            query_file = "${idd}/share/issue-dev/open-prs.graphql";
            connection = "repository.pullRequests";
            variables = {
              owner = "yDog-1";
              name = "widget";
            };
          };
        }
      ];
    };
    hookPoll = pkgs.writeShellScript "idd-ghron-fixture-poll" ''
      rc=0
      ${a} reconcile-issues yDog-1/widget || rc=1
      GH_TOKEN=fixture-ghron-token ${pkgs.lib.getExe inputs.ghron.packages.${system}.ghron} --once --config ${hookConfig} || rc=1
      if [[ ''${TEST_SCHEDULE_AFTER:-} == 1 ]]; then
        ${a} schedule-initial yDog-1/other || rc=1
      fi
      exit "$rc"
    '';
    src = pkgs.lib.fileset.toSource {
      root = ../tests;
      fileset = pkgs.lib.fileset.unions [../tests/idd-generation.py ../tests/idd-golden.py ../tests/issue-dev-autopilot.py];
    };
  in
    assert rejectsContextless {executable = builtins.unsafeDiscardStringContext "${mockPi}";};
    assert rejectsContextless {skills = [(builtins.unsafeDiscardStringContext "${mockSkill}")];};
    assert rejectsContextless {extensions = [(builtins.unsafeDiscardStringContext "${mockExtension}")];};
      pkgs.runCommand "idd-generation-handover" {
        inherit src;
        nativeBuildInputs = [pkgs.bash pkgs.git pkgs.openssl pkgs.python3];
      } ''
        grep -Fxq -- ${mockPi} ${fixtureClosure}/store-paths
        grep -Fxq -- ${mockSkill} ${fixtureClosure}/store-paths
        grep -Fxq -- ${mockExtension} ${fixtureClosure}/store-paths
        python3 -B "$src/idd-generation.py" ${a} ${b} ${poll} ${hookPoll} ${old} ${invalid} ${broken} ${pkgs.lib.getExe skillLauncher} ${pkgs.lib.getExe webLauncher} ${rateLauncher}
        touch "$out"
      '';

  idd-pi-resources =
    pkgs.runCommand "idd-pi-resources" {nativeBuildInputs = [pkgs.python3];} ''
      python3 -B ${../tests/idd-pi-resources.py} ${pkgs.lib.getExe pkgs.llm-agents.pi}
      touch "$out"
    '';

  idd-rate-wait = pkgs.runCommand "idd-rate-wait" {nativeBuildInputs = [pkgs.python3];} ''
    python3 -B ${../tests/idd-rate-wait.py} ${pkgs.lib.getExe pkgs.llm-agents.pi} ${../tests/idd-rate-wait-provider.mjs}
    touch "$out"
  '';

  idd-pstack-routing = import ../packages/idd/pstack-routing.nix {
    inherit pkgs;
    pi = pkgs.llm-agents.pi;
  };

  issue-dev = let
    inherit (self.homeConfigurations.ydog-1) config;
    inherit (config.xdg) configFile;
    package = self.packages.${system}.idd;
    launcherFor = args:
      import ../modules/home/ai/issue-dev/launcher.nix ({
          inherit pkgs;
          issueDevPackage = package;
          piPackage = config.programs.pi-coding-agent.package;
          stateDir = "${builtins.placeholder "out"}/fixture-state";
          legacyStateDir = "${builtins.placeholder "out"}/fixture-legacy";
        }
        // args);
    disabled = launcherFor {};
    selected = launcherFor {enablePstackRouting = true;};
    rateSelected = launcherFor {
      piLimitsWait = disabledRateWait // {enable = true;};
      # Same managed rate-wait executable wrapper, without the host's auth wrapper.
      piPackage = pkgs.llm-agents.pi;
    };
    corrupt = selection: command:
      selection.mkRunner (selection.snapshot.overrideAttrs (old: {
        buildCommand = old.buildCommand + "\n" + command;
      }));
    missingHook = corrupt selected ''rm "$out/pstack-routing.mjs"'';
    wrongHook = corrupt selected ''ln -sfn ${pkgs.writeText "wrong-routing.mjs" "// not the selected hook"} "$out/pstack-routing.mjs"'';
    wrongPi = corrupt selected ''ln -sfn ${pkgs.lib.getExe pkgs.llm-agents.pi} "$out/pstack-pi"'';
    unapprovedWait = corrupt selected ''substituteInPlace "$out/managed.json" --replace-fail ${selected.pstackExtension} ${rateSelected.rateWait.extension}'';
    wrongRatePi = corrupt rateSelected ''ln -sfn ${rateSelected.pi} "$out/rate-wait-pi"'';
    disabledRateWait = {
      enable = false;
      fallback-models = [];
      prefer-the-same-model = false;
    };
    rejectsRateWait = override:
      !(builtins.tryEval (launcherFor {piLimitsWait = disabledRateWait // override;}).repos).success;
    configNames = builtins.filter (pkgs.lib.hasPrefix "issue-dev/") (builtins.attrNames configFile);
  in
    assert rejectsRateWait {enable = "true";};
    assert !(builtins.tryEval
      (launcherFor {
        enablePstackRouting = true;
        piLimitsWait = disabledRateWait // {enable = true;};
      }).repos).success;
    assert rejectsRateWait {
      enable = true;
      fallback-models = [
        {
          provider = "fixture";
          modelname = "alternate";
        }
      ];
    };
    assert rejectsRateWait {
      enable = true;
      prefer-the-same-model = true;
    };
    assert configNames == ["issue-dev/managed.json" "issue-dev/prompts/implement.md" "issue-dev/prompts/review.md" "issue-dev/repos"];
    assert config.systemd.user.services.issue-dev-poll.Unit.ConditionPathExists == "${config.xdg.stateHome}/issue-dev-managed/enabled";
    assert config.systemd.user.services.issue-dev-project.Unit.ConditionPathExists == "${config.xdg.configHome}/issue-dev/project.json";
    assert config.systemd.user.services.issue-dev-project.Service.LoadCredential == "project-read-token:${config.xdg.configHome}/issue-dev/project-read-token";
    assert !(config.systemd.user.services.issue-dev-poll.Service ? LoadCredential);
      pkgs.runCommand "issue-dev-home-manager-integration" {
        nativeBuildInputs = [pkgs.python3];
      } ''
        GH_TOKEN= python3 - "${package}/share/issue-dev" "${configFile."ghron/config.toml".source}" "${configFile."issue-dev/repos".source}" <<'PY'
        import json
        import shlex
        import subprocess
        import sys
        import tempfile
        import tomllib
        from pathlib import Path

        runtime = Path(sys.argv[1])
        repos = Path(sys.argv[3]).read_text().splitlines()
        package_exe = "${pkgs.lib.getExe package}"
        service = Path("${pkgs.lib.head config.systemd.user.services.issue-dev-poll.Service.ExecStart}").read_text()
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
        assert f'exec {package_exe} _managed "$@"' in wrapper, runner
        exports = dict(arg.split("=", 1) for line in wrapper.splitlines() if line.startswith("export ")
                       for arg in shlex.split(line)[1:] if "=" in arg)
        assert exports["ISSUE_DEV_LAUNCHER"] == runner, runner
        snapshot = Path(exports["ISSUE_DEV_CONFIG"])
        assert snapshot.parent == Path("/nix/store"), snapshot
        assert snapshot / "repos" == Path(sys.argv[3]), snapshot
        assert Path(runner).parent.parent.joinpath("config").readlink() == snapshot, runner
        managed = json.loads((snapshot / "managed.json").read_text())
        assert managed["version"] == 1 and managed["repos"] == repos, managed
        assert managed["profiles"]["investigation"] == "status-only", managed

        # Check the configured resources without requiring the owner setting
        # to stay off forever. Exercise both modes independently below.
        approved_hook = Path("${selected.pstackExtension}")
        approved_pi = Path("${selected.pi}")

        approved_rate = Path("${rateSelected.rateWait.extension}")

        def check_resources(snapshot, profiles, mode):
            for role in ("implementation", "repair", "review"):
                profile = profiles[role]
                assert profile["skills"] == [], profile
                assert len(profile["extensions"]) == int(mode != "off" and role == "implementation"), profile
            for name, pair in (("pstack", ("pstack-routing.mjs", "pstack-pi")),
                               ("rate", ("rate-wait.ts", "rate-wait-pi"))):
                hook_link, pi_link = (snapshot / filename for filename in pair)
                if mode == name:
                    hook, exe = hook_link.readlink(), pi_link.readlink()
                    profile = profiles["implementation"]
                    assert profile["extensions"] == [str(hook)] and hook.is_file(), hook
                    assert profile["executable"] == str(exe), profile
                    assert hook == (approved_hook if mode == "pstack" else approved_rate), hook
                    if mode == "pstack":
                        assert exe == approved_pi, exe
                else:
                    assert not hook_link.is_symlink() and not pi_link.is_symlink(), snapshot

        profiles = managed["profiles"]
        mode = "rate" if (snapshot / "rate-wait.ts").is_symlink() else "pstack" if (snapshot / "pstack-routing.mjs").is_symlink() else "off"
        check_resources(snapshot, profiles, mode)
        assert exports["ISSUE_DEV_PROMPTS"] == str(snapshot / "prompts"), runner
        # Validate the installed snapshot with the real parser, but give the
        # binary a disposable disabled state and no credentials or tool PATH.
        with tempfile.TemporaryDirectory() as disabled:
            env = {key: exports[key] for key in ("ISSUE_DEV_CONFIG", "ISSUE_DEV_PROMPTS", "ISSUE_DEV_LAUNCHER")}
            env.update(ISSUE_DEV_STATE=disabled, HOME=disabled, PATH="")
            validation = subprocess.run([package_exe, "_managed", "schedule-initial", repos[0]],
                                        capture_output=True, text=True, env=env, timeout=10)
            assert validation.returncode == 0 and not list(Path(disabled).iterdir()), validation
        # Launch the same packaged wrapper with synthetic disabled state. It
        # parses the snapshot before checking enabled and never reaches GitHub or Pi.
        for exe, mode, rejected in (
            ("${pkgs.lib.getExe disabled.runner}", "off", False),
            ("${pkgs.lib.getExe selected.runner}", "pstack", False),
            ("${pkgs.lib.getExe rateSelected.runner}", "rate", False),
            ("${pkgs.lib.getExe missingHook}", "pstack", True),
            ("${pkgs.lib.getExe wrongHook}", "pstack", True),
            ("${pkgs.lib.getExe wrongPi}", "pstack", True),
            ("${pkgs.lib.getExe unapprovedWait}", "pstack", True),
            ("${pkgs.lib.getExe wrongRatePi}", "rate", True),
        ):
            root = Path(exe).parent.parent
            fixture = (root / "config").readlink()
            fixture_profiles = json.loads((fixture / "managed.json").read_text())["profiles"]
            if not rejected:
                check_resources(fixture, fixture_profiles, mode)
            with tempfile.TemporaryDirectory() as home:
                validation = subprocess.run([exe, "schedule-initial", repos[0]],
                                            capture_output=True, text=True, env={"HOME": home, "PATH": ""}, timeout=10)
                assert not validation.stdout and not list(Path(home).iterdir()), validation
            assert not (root / "fixture-state").exists(), root
            if rejected:
                assert validation.returncode == 1, validation
                assert "implementation profile: extensions: no managed Pi bundles are approved" in validation.stderr, validation
            else:
                assert validation.returncode == 0 and not validation.stderr, validation

        for role in ("implement", "review"):
            prompt = snapshot / "prompts" / f"{role}.md"
            assert prompt.is_file() and not prompt.is_symlink(), prompt
        assert exports["ISSUE_DEV_STATE"] == "${config.xdg.stateHome}/issue-dev-managed", exports["ISSUE_DEV_STATE"]
        assert exports["ISSUE_DEV_LEGACY_STATE"] == "${config.xdg.stateHome}/issue-dev", exports["ISSUE_DEV_LEGACY_STATE"]
        start = shlex.split(next(line for line in service.splitlines() if line.startswith("exec ")))
        assert start[:3] == ["exec", runner, "_poll"] and len(start) == 4, start
        poll = Path(start[3]).read_text()
        assert f"--once --config {config_path}" in poll, poll
        assert "project-sync" not in poll, poll
        assert shlex.split("${pkgs.lib.head config.systemd.user.services.issue-dev-project.Service.ExecStart}") == [runner, "project-sync", "${config.xdg.configHome}/issue-dev/project.json"]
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
        python3 -B ${../tests/idd-rate-wait-launch.py} ${rateSelected.snapshot} ${../tests/idd-pstack-provider.mjs}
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
