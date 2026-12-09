{
  config,
  pkgs,
  ...
}: {
  xdg.desktopEntries.dms-system-monitor = {
    name = "DMS System Monitor";
    comment = "View system and process telemetry";
    exec = "${config.programs.dank-material-shell.package}/bin/dms ipc call processlist open";
    icon = "utilities-system-monitor";
    categories = ["System" "Monitor"];
  };

  xdg.desktopEntries.reboot-to-firmware = {
    name = "UEFI設定へ再起動";
    comment = "UEFI設定画面へ再起動します";
    exec = "${pkgs.ghostty}/bin/ghostty --working-directory=${config.home.homeDirectory} --gtk-single-instance=false --quit-after-last-window-closed=true --command=\"/run/wrappers/bin/sudo ${pkgs.systemd}/bin/systemctl reboot --firmware-setup\"";
    icon = "system-reboot";
    terminal = false;
    categories = ["System"];
    settings.Keywords = "UEFI;BIOS;firmware;";
  };
}
