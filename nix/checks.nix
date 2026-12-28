{
  inputs,
  pkgs,
  self,
  system,
}: {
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

  issue-dev = let
    inherit (self.homeConfigurations.ydog-1.config.xdg) configFile;
    runtime = pkgs.linkFarm "issue-dev-runtime" (map (name: {
      inherit name;
      path = configFile."issue-dev/${name}".source;
    }) ["issue-dev.sh" "pr-stops.sh" "status.sh" "start-pi.py" "github.sh" "github.jq" "issue.graphql" "issue-dependencies.graphql" "pr.graphql" "pr-comments.graphql" "repos"]);
  in
    pkgs.runCommand "issue-dev-tests" {
      nativeBuildInputs = [pkgs.bash pkgs.coreutils pkgs.git pkgs.gnugrep pkgs.jq pkgs.python3 pkgs.util-linux];
      CONTROLLER = "${runtime}/issue-dev.sh";
      SNAPSHOT_CONFIG = runtime;
    } ''
      GH_TOKEN= python3 - "${runtime}" "${configFile."ghron/config.toml".source}" <<'PY'
      import subprocess
      import sys
      import tomllib
      from pathlib import Path

      runtime = Path(sys.argv[1])
      repos = (runtime / "repos").read_text().splitlines()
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
      assert repos and len(jobs) == 2 * len(repos), (repos, jobs)
      single_pr = (runtime / "pr.graphql").read_text()
      spread = "...IssueDevPullRequest"
      fragment = "fragment IssueDevPullRequest on PullRequest"
      assert spread in single_pr and fragment in single_pr
      for repo, issue, pr in zip(repos, jobs[::2], jobs[1::2], strict=True):
          runner = issue["command"][0]
          assert Path(runner).is_absolute() and Path(runner).name == "issue-dev", runner
          issue_query = Path(issue["graphql"]["query_file"])
          variables = dict(zip(("owner", "name"), repo.split("/"), strict=True))
          assert issue == {
              "command": [runner, "detect-issue", repo],
              "graphql": {
                  "query_file": str(issue_query),
                  "connection": "repository.issues",
                  "variables": variables,
              },
          }, issue
          assert issue_query.is_absolute() and issue_query.is_file(), issue_query
          assert 'createdBy: "yDog-1", labels: ["agent:ready"]' in issue_query.read_text()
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
          assert query.is_absolute() and query.is_file(), query
          batch = query.read_text()
          assert spread in batch and fragment in batch
          assert batch.partition(fragment)[2] == single_pr.partition(fragment)[2], query
      print("issue-dev generated repository config and PR queries passed")
      PY
      bash ${../tests/issue-dev-github.sh}
      bash ${../tests/issue-dev.sh}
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
