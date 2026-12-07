{
  inputs,
  pkgs,
  ...
}: let
  dmsPackage = inputs.dms.packages.${pkgs.system}.dms-shell.overrideAttrs (old: {
    postInstall =
      old.postInstall
      + ''
        patch -d $out/share/quickshell/dms -p1 < ${./dms-icon-theme-startup.patch}
      '';
  });
in {
  imports = [inputs.dms.homeModules.default];

  programs.dank-material-shell = {
    enable = true;
    package = dmsPackage;
    systemd.enable = true;
    # DMS settings are managed by the out-of-store layat symlink.
    settings = {};
  };
}
