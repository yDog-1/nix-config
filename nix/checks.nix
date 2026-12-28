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
    }) ["issue-dev.sh" "github.sh" "github.jq" "issue.graphql" "pr.graphql" "repos"]);
  in
    pkgs.runCommand "issue-dev-tests" {
      nativeBuildInputs = [pkgs.bash pkgs.coreutils pkgs.git pkgs.gnugrep pkgs.jq pkgs.python3 pkgs.util-linux];
      CONTROLLER = "${runtime}/issue-dev.sh";
      SNAPSHOT_CONFIG = runtime;
    } ''
      python3 - "${runtime}/repos" "${configFile."ghron/config.toml".source}" <<'PY'
      import sys
      import tomllib
      from pathlib import Path

      repos = Path(sys.argv[1]).read_text().splitlines()
      config = tomllib.loads(Path(sys.argv[2]).read_text())
      expected = [(kind, repo) for repo in repos for kind in ("issue", "pr")]
      commands = [job["command"] for job in config["jobs"]]
      actual = [tuple(command[2:4]) for command in commands]
      assert expected and actual == expected, (expected, actual)
      for job, (kind, repo) in zip(config["jobs"], expected, strict=True):
          assert job["query"].split()[:2] == [f"repo:{repo}", f"is:{kind}"], job
      print("issue-dev generated repository config passed")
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
