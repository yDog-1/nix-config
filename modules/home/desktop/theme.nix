{
  config,
  pkgs,
  ...
}: let
  catppuccin = import ../../../lib/style/catppuccin-colors.nix;
  hyprland = import ../../../lib/desktop/hyprland.nix;
  python = pkgs.python313;
  catppuccinPython = python.pkgs.catppuccin.overridePythonAttrs (_: {
    doCheck = false;
    pythonImportsCheck = [];
  });
  gtkTheme =
    (pkgs.catppuccin-gtk.override {
      python3 = python;
      accents = [catppuccin.accent];
      variant = catppuccin.flavor;
    })
    .overrideAttrs (_: {
      # Work around catppuccin/python and catppuccin/gtk issues with newer matplotlib/Python.
      nativeBuildInputs = [
        pkgs.gtk3
        pkgs.sassc
        pkgs.git
        (python.withPackages (_: [catppuccinPython]))
      ];
    });
  iconTheme = pkgs.catppuccin-papirus-folders.override {
    inherit (catppuccin) accent flavor;
  };
  kvantumTheme = pkgs.catppuccin-kvantum.override {
    inherit (catppuccin) accent;
    variant = catppuccin.flavor;
  };
  qtctSettings.Appearance = {
    icon_theme = config.gtk.iconTheme.name;
    custom_palette = true;
    color_scheme_path = "${config.xdg.dataHome}/color-schemes/DankMatugen.colors";
  };
in {
  home.packages = [
    kvantumTheme
  ];

  home.pointerCursor = {
    enable = true;
    gtk.enable = true;
    x11.enable = true;
    name = hyprland.cursor.name;
    package = pkgs.${hyprland.cursor.packageName};
    size = hyprland.cursor.size;
  };

  gtk = {
    enable = true;
    theme = {
      name = "catppuccin-mocha-mauve-standard";
      package = gtkTheme;
    };

    iconTheme = {
      name = "Papirus-Dark";
      package = iconTheme;
    };

    gtk4 = {
      theme = config.gtk.theme;
      extraConfig = {
        gtk-application-prefer-dark-theme = 1;
      };
    };

    gtk3.extraConfig = {
      gtk-application-prefer-dark-theme = 1;
    };
  };

  qt = {
    enable = true;
    platformTheme.name = "qtct";
    style.name = "kvantum";
    qt5ctSettings = qtctSettings;
    qt6ctSettings = qtctSettings;
  };

  xdg.configFile."Kvantum/kvantum.kvconfig".text = ''
    [General]
    theme=catppuccin-mocha-mauve
  '';

  dconf.settings."org/gnome/desktop/interface" = {
    color-scheme = "prefer-dark";
    gtk-theme = config.gtk.theme.name;
    icon-theme = config.gtk.iconTheme.name;
  };
}
