{
  config,
  inputs,
  issueDevPackage,
  lib,
  pkgs,
  ...
}: let
  ghron = inputs.ghron.packages.${pkgs.stdenv.hostPlatform.system}.ghron;
  stateDir = "${config.xdg.stateHome}/issue-dev-managed";
  projectConfig = "${config.xdg.configHome}/issue-dev/project.json";
  projectReadCredential = "${config.xdg.configHome}/issue-dev/project-read-token";
  piPackage = config.programs.pi-coding-agent.package;
  pi = lib.getExe piPackage;
  pstackBundle = import ../../../../packages/idd/pstack-routing.nix {
    inherit pkgs;
    pi = piPackage.iddRoutingPi or (throw "managed pstack requires the reviewed Pi wrapper");
  };
  pstackExtension = "${pstackBundle}/pstack-routing.mjs";
  managedConfig = import ./managed-config.nix {inherit pi pstackExtension;};
  inherit (managedConfig) repos;
  manifest = import ../../../../packages/idd/managed-manifest.nix {inherit pkgs;} managedConfig;
  repoFile = pkgs.writeText "issue-dev-repos" (lib.concatLines repos);
  snapshot = pkgs.runCommand "issue-dev-config" {} ''
    mkdir -p "$out/prompts"
    cp ${manifest} "$out/managed.json"
    cp ${repoFile} "$out/repos"
    cp ${./implement.md} "$out/prompts/implement.md"
    cp ${./review.md} "$out/prompts/review.md"
    ${lib.optionalString (managedConfig.profiles.implementation.extensions == [pstackExtension]) ''
      ln -s ${pstackExtension} "$out/pstack-routing.mjs"
      ln -s ${pi} "$out/pstack-pi"
    ''}
  '';

  runner =
    (pkgs.writeShellScriptBin "issue-dev" ''
      export PATH=${lib.makeBinPath [
        config.programs.pi-coding-agent.package
        pkgs.git
        pkgs.gh
        pkgs.ghq
        pkgs.herdr-core
        pkgs.nix
      ]}:"$PATH"
      unset GH_TOKEN GITHUB_TOKEN GH_REPO GH_DEBUG NIX_DAEMON_SOCKET_PATH
      export ISSUE_DEV_CONFIG=${snapshot}
      export ISSUE_DEV_PROMPTS=${snapshot}/prompts
      export ISSUE_DEV_STATE=${lib.escapeShellArg stateDir}
      export ISSUE_DEV_LEGACY_STATE=${lib.escapeShellArg "${config.xdg.stateHome}/issue-dev"}
      # Nix substitutes this script's own output path at build time. $0 may
      # still name a profile link that activation repoints after Bash opens us.
      export ISSUE_DEV_LAUNCHER=${builtins.placeholder "out"}/bin/issue-dev
      exec ${lib.getExe issueDevPackage} _managed "$@"
    '').overrideAttrs (old: {
      checkPhase =
        old.checkPhase
        + ''
          ln -s ${snapshot} "$out/config"
        '';
    });

  # Keep the runtime config in the store. The XDG links below are for
  # inspection, not inputs to a poll or worker already in flight.
  ghronConfig = (pkgs.formats.toml {}).generate "ghron-config.toml" {
    interval = "5m";
    jobs = map jobFor repos;
  };
  pollBody = pkgs.writeShellScript "issue-dev-poll-body" ''
    set -euo pipefail
    unset GH_TOKEN GITHUB_TOKEN GH_DEBUG
    export GH_HOST=github.com GH_PROMPT_DISABLED=1
    gh=${lib.getExe pkgs.gh}
    token=$("$gh" auth token --hostname github.com)
    rc=0
    for repo in ${lib.escapeShellArgs repos}; do
      ${lib.getExe runner} reconcile-issues "$repo" || rc=1
      ${lib.getExe runner} schedule-initial "$repo" || rc=1
    done
    GH_TOKEN="$token" ${lib.getExe ghron} --once --config ${ghronConfig} || rc=1
    unset token
    for repo in ${lib.escapeShellArgs repos}; do
      ${lib.getExe runner} reap "$repo" || rc=1
    done
    for repo in ${lib.escapeShellArgs repos}; do
      ${lib.getExe runner} schedule-investigations "$repo" || rc=1
    done
    exit "$rc"
  '';
  poll = pkgs.writeShellScript "issue-dev-poll" ''
    exec ${lib.getExe runner} _poll ${pollBody}
  '';
  openPRs = "${issueDevPackage}/share/issue-dev/open-prs.graphql";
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
    "ghron/config.toml".source = ghronConfig;
    "issue-dev/repos".source = "${snapshot}/repos";
    "issue-dev/managed.json".source = "${snapshot}/managed.json";
    "issue-dev/prompts/implement.md".source = "${snapshot}/prompts/implement.md";
    "issue-dev/prompts/review.md".source = "${snapshot}/prompts/review.md";
  };

  systemd.user = {
    services = {
      issue-dev-poll = {
        Unit = {
          Description = "Detect Issue-driven Pi work with ghron";
          ConditionPathExists = "${stateDir}/enabled";
        };
        Service = {
          Type = "oneshot";
          # The oneshot owns only the poll. Herdr launches workers outside
          # this service; ordinary timer/service replacement never owns them.
          ExecStart = poll;
          TimeoutStartSec = "4min";
          UMask = "0077";
        };
      };

      # Separate schedule, credentials, and exit status: a board outage cannot
      # change any dispatch gate or consume the execution poll's time budget.
      issue-dev-project = {
        Unit = {
          Description = "Plan the optional idd ProjectV2 read model";
          ConditionPathExists = projectConfig;
        };
        Service = {
          Type = "oneshot";
          ExecStart = "${lib.getExe runner} project-sync ${lib.escapeShellArg projectConfig}";
          # Workers share this UID. This credential must have no write scope.
          LoadCredential = "project-read-token:${projectReadCredential}";
          UnsetEnvironment = "IDD_PROJECT_READ_TOKEN_FILE";
          TimeoutStartSec = "4min";
          UMask = "0077";
        };
      };
    };

    timers = {
      issue-dev-project = {
        Unit.Description = "Refresh the optional idd ProjectV2 read model";
        Timer = {
          OnStartupSec = "2min";
          OnUnitInactiveSec = "5min";
        };
        Install.WantedBy = ["timers.target"];
      };

      issue-dev-poll = {
        Unit.Description = "Check GitHub for Issue-driven Pi work every five minutes";
        Timer = {
          OnStartupSec = "1min";
          OnUnitInactiveSec = "5min";
        };
        Install.WantedBy = ["timers.target"];
      };
    };
  };
}
