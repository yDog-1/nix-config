{inputs, ...}: {
  imports = [inputs.dms.homeModules.default];

  programs.dank-material-shell = {
    enable = true;
    systemd.enable = true;
    # DMS settings are managed by the out-of-store layat symlink.
    settings = {};
  };
}
