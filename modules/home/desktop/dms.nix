{inputs, ...}: {
  imports = [inputs.dms.homeModules.default];

  programs.dank-material-shell = {
    enable = true;
    systemd.enable = true;
    # Leave settings unmanaged so DMS can write its GUI configuration.
    settings = {};
  };
}
