{pkgs, ...}: {
  services = {
    displayManager.dux-greeter = {
      enable = true;
      compositor.name = "hyprland";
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
