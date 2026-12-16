{
  lib,
  pkgs,
  ...
}: let
  settings = import ../../lib/desktop/hyprland.nix;
  cursorPackage = pkgs.${settings.cursor.packageName};
  hiddenHyprlandSession = pkgs.writeText "dms-greeter-hidden-hyprland.desktop" ''
    [Desktop Entry]
    Hidden=true
  '';
  greeterSessionDir = "/var/lib/dms-greeter/.local/share/wayland-sessions";
  luaString = builtins.toJSON;
  monitorConfig =
    lib.mapAttrsToList (_: monitor: let
      fields =
        [
          "mode = ${luaString monitor.mode}"
          "output = ${luaString monitor.output}"
          "position = ${luaString monitor.position}"
          "scale = ${toString monitor.scale}"
        ]
        ++ lib.optional (monitor ? vrr) "vrr = ${toString monitor.vrr}";
    in "hl.monitor({ ${lib.concatStringsSep ", " fields} })")
    settings.monitors;
  greeterConfig = lib.concatStringsSep "\n" ([
      "hl.env(\"DMS_RUN_GREETER\", \"1\")"
      "hl.config({ misc = { disable_hyprland_logo = true }, cursor = { default_monitor = ${luaString settings.monitors.primary.output} } })"
    ]
    ++ monitorConfig
    ++ [
      "hl.env(\"XCURSOR_THEME\", ${luaString settings.cursor.name})"
      "hl.env(\"XCURSOR_SIZE\", ${luaString (toString settings.cursor.size)})"
      "hl.env(\"XCURSOR_PATH\", ${luaString "${cursorPackage}/share/icons"})"
      "hl.exec_cmd(\"hyprctl setcursor ${settings.cursor.name} ${toString settings.cursor.size}\")"
    ]);
in {
  systemd.tmpfiles.settings."10-dms-greeter" = {
    "/var/lib/dms-greeter/.local".d = {
      user = "dms-greeter";
      group = "dms-greeter";
      mode = "0750";
    };
    "/var/lib/dms-greeter/.local/share".d = {
      user = "dms-greeter";
      group = "dms-greeter";
      mode = "0750";
    };
    "${greeterSessionDir}".d = {
      user = "dms-greeter";
      group = "dms-greeter";
      mode = "0750";
    };
    "${greeterSessionDir}/hyprland.desktop"."L+".argument = "${hiddenHyprlandSession}";
  };

  services = {
    displayManager.dux-greeter = {
      enable = true;
      compositor.name = "hyprland";
      compositor.customConfig = greeterConfig;
      configHome = "/home/ydog-1";
    };
    xserver.xkb = {
      layout = "jp";
      variant = "";
    };
    gvfs.enable = true;
    gnome.gnome-keyring.enable = true;
    tumbler.enable = true;
    udisks2.enable = true;
  };

  programs = {
    dconf.enable = true;
    dux-files = {
      enable = true;
      portal.enable = true;
    };
    kdeconnect.enable = true;
    zsh.enable = true;
    hyprland = {
      enable = true;
      withUWSM = true;
      xwayland.enable = true;
    };
  };

  security.wrappers.Hyprland.enable = false;

  xdg.portal = {
    enable = true;
    extraPortals = with pkgs; [
      xdg-desktop-portal-gtk
    ];
    config.common = {
      default = ["hyprland" "gtk"];
      "org.freedesktop.impl.portal.FileChooser" = ["dfiles" "gtk"];
    };
  };
}
