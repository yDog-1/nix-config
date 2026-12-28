{
  lib,
  pkgs,
  ...
}: {
  home.packages = [pkgs.worktrunk];

  xdg.configFile."worktrunk/config.toml".text = ''
    # Preserve prepared commits and require a clean worktree before merging.
    [merge]
    squash = false
    commit = false
  '';

  # Must run after compinit so the dynamic wt completion can register itself.
  programs.zsh.initContent = lib.mkOrder 1500 ''
    eval "$(${pkgs.worktrunk}/bin/wt config shell init zsh)"
  '';
}
