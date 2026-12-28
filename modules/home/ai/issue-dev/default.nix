{
  config,
  inputs,
  lib,
  pkgs,
  ...
}: let
  ghron = inputs.ghron.packages.${pkgs.stdenv.hostPlatform.system}.ghron;
  configDir = "${config.xdg.configHome}/issue-dev";
  stateDir = "${config.xdg.stateHome}/issue-dev";
  repos = [
    "yDog-1/kelpi"
    "yDog-1/herdr-kt"
    "yDog-1/ghron"
    "yDog-1/nix-config"
  ];

  runner = pkgs.writeShellScriptBin "issue-dev" ''
    export PATH=${lib.makeBinPath [
      config.programs.pi-coding-agent.package
      pkgs.coreutils
      pkgs.git
      pkgs.gh
      pkgs.ghq
      pkgs.gnugrep
      pkgs.herdr-core
      pkgs.jq
      pkgs.python3
      pkgs.util-linux
    ]}:"$PATH"
    unset GH_TOKEN GITHUB_TOKEN GH_REPO GH_DEBUG
    export ISSUE_DEV_CONFIG=${lib.escapeShellArg configDir}
    export ISSUE_DEV_STATE=${lib.escapeShellArg stateDir}
    export ISSUE_DEV_LAUNCHER="$0"
    if [[ ( ''${1:-} == run || ''${1:-} == retry-issue || ''${1:-} == reconcile-issues || ''${1:-} == schedule-initial ) && -f "$ISSUE_DEV_STATE/enabled" ]]; then
      if [[ $(GH_HOST=github.com GH_PROMPT_DISABLED=1 gh api user --jq .login 2>/dev/null) != yDog-1 ]]; then
        echo "issue-dev: $1 requires the yDog-1 GitHub CLI account" >&2
        exit 1
      fi
    fi
    exec ${lib.getExe pkgs.bash} "$ISSUE_DEV_CONFIG/issue-dev.sh" "$@"
  '';

  poll = pkgs.writeShellScript "issue-dev-poll" ''
    set -euo pipefail
    unset GH_TOKEN GITHUB_TOKEN GH_DEBUG
    export GH_HOST=github.com GH_PROMPT_DISABLED=1
    gh=${lib.getExe pkgs.gh}
    if [[ $("$gh" api user --jq .login) != yDog-1 ]]; then
      echo 'issue-dev: active GitHub CLI account must be yDog-1' >&2
      exit 1
    fi
    token=$("$gh" auth token --hostname github.com)
    rc=0
    for repo in ${lib.escapeShellArgs repos}; do
      ${lib.getExe runner} reconcile-issues "$repo" || rc=1
      ${lib.getExe runner} schedule-initial "$repo" || rc=1
    done
    GH_TOKEN="$token" ${lib.getExe ghron} --once --config ${lib.escapeShellArg "${config.xdg.configHome}/ghron/config.toml"} || rc=1
    unset token
    for repo in ${lib.escapeShellArgs repos}; do
      ${lib.getExe runner} reap "$repo" || rc=1
    done
    exit "$rc"
  '';
  prQuery = query: pkgs.writeText (baseNameOf query) (builtins.readFile query + builtins.readFile ./support/pr-fields.graphql);
  openPRs = prQuery ./support/open-prs.graphql;
  jobFor = repo: {
    command = [(lib.getExe runner) "detect-pr" repo];
    graphql = {
      query_file = "${openPRs}";
      connection = "repository.pullRequests";
      variables = {
        owner = lib.head (lib.splitString "/" repo);
        name = lib.last (lib.splitString "/" repo);
      };
    };
  };
in {
  assertions = [
    {
      assertion =
        repos
        != []
        && lib.all (repo: builtins.match "yDog-1/[A-Za-z0-9_][A-Za-z0-9_.-]*" repo != null) repos
        && lib.allUnique (map lib.toLower repos);
      message = "issue-dev repos must be a non-empty list of unique yDog-1/REPO names";
    }
  ];

  home.packages = [ghron runner];

  xdg.configFile = {
    "ghron/config.toml".source = (pkgs.formats.toml {}).generate "ghron-config.toml" {
      interval = "5m";
      jobs = map jobFor repos;
    };
    "issue-dev/repos".text = lib.concatLines repos;
    "issue-dev/issue-dev.sh".source = ./support/issue-dev.sh;
    "issue-dev/pr-stops.sh".source = ./support/pr-stops.sh;
    "issue-dev/status.sh".source = ./support/status.sh;
    "issue-dev/initial.sh".source = ./support/initial.sh;
    "issue-dev/initial-queue.graphql".source = ./support/initial-queue.graphql;
    "issue-dev/initial-prs.graphql".source = ./support/initial-prs.graphql;
    "issue-dev/autopilot-parent.graphql".source = ./support/autopilot-parent.graphql;
    "issue-dev/start-pi.py".source = ./support/start-pi.py;
    "issue-dev/github.sh".source = ./support/github.sh;
    "issue-dev/github.jq".source = ./support/github.jq;
    "issue-dev/issue.graphql".source = ./support/issue.graphql;
    "issue-dev/issue-dependencies.graphql".source = ./support/issue-dependencies.graphql;
    "issue-dev/pr.graphql".source = prQuery ./support/pr.graphql;
    "issue-dev/pr-comments.graphql".source = ./support/pr-comments.graphql;
  };

  systemd.user.services.issue-dev-poll = {
    Unit = {
      Description = "Detect Issue-driven Pi work with ghron";
      ConditionPathExists = "${stateDir}/enabled";
    };
    Service = {
      Type = "oneshot";
      ExecStart = poll;
      TimeoutStartSec = "4min";
      UMask = "0077";
    };
  };

  systemd.user.timers.issue-dev-poll = {
    Unit.Description = "Check GitHub for Issue-driven Pi work every five minutes";
    Timer = {
      OnStartupSec = "1min";
      OnUnitInactiveSec = "5min";
    };
    Install.WantedBy = ["timers.target"];
  };
}
