{
  config,
  lib,
  pkgs,
  ...
}: {
  programs.java.enable = true;

  home.packages = [
    pkgs.android-studio
    pkgs.kotlin-language-server
  ];

  xdg.configFile."uwsm/env".text = lib.mkAfter ''
    export JAVA_HOME=${lib.escapeShellArg config.home.sessionVariables.JAVA_HOME}
  '';
}
