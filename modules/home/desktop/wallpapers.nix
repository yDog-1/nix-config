{pkgs, ...}: let
  wallpapers = import ./wallpaper-sources.nix;
in {
  home.file = builtins.listToAttrs (map
    (wallpaper: {
      name = "Pictures/Wallpapers/${wallpaper.name}";
      value.source = pkgs.fetchurl {
        inherit (wallpaper) url hash;
      };
    })
    wallpapers);
}
