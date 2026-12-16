{lib, ...}: let
  settings = import ../../../../lib/desktop/hyprland.nix;
  luaString = builtins.toJSON;
  luaMonitors =
    "{\n"
    + lib.concatStringsSep "\n" (lib.mapAttrsToList (name: monitor: let
        fields =
          [
            "mode = ${luaString monitor.mode}"
            "output = ${luaString monitor.output}"
            "position = ${luaString monitor.position}"
            "scale = ${toString monitor.scale}"
          ]
          ++ lib.optional (monitor ? vrr) "vrr = ${toString monitor.vrr}";
      in
        "\t${name} = {\n\t\t"
        + lib.concatStringsSep ",\n\t\t" fields
        + ",\n\t},")
      settings.monitors)
    + "\n}";
  lua = builtins.replaceStrings ["local monitors = {}"] ["local monitors = ${luaMonitors}"] (builtins.readFile ./hyprland.lua);
in {
  xdg.configFile."hypr/hyprland.lua".text = lua;
}
