{
  config,
  pkgs,
  ...
}: let
  migrateCliphist = pkgs.writeShellApplication {
    name = "migrate-cliphist-to-dms";
    runtimeInputs = [config.programs.dank-material-shell.package pkgs.coreutils];
    text = ''
      database="''${XDG_CACHE_HOME:-$HOME/.cache}/cliphist/db"
      migrated="''${XDG_STATE_HOME:-$HOME/.local/state}/dms/cliphist-migrated"
      [ -e "$migrated" ] && exit 0
      [ -s "$database" ] || exit 0
      dms clipboard cliphist-migrate "$database"
      mkdir -p "$(dirname "$migrated")"
      touch "$migrated"
    '';
  };
  clipboardHistory = pkgs.writeShellApplication {
    name = "clipboard-history";
    runtimeInputs = [
      config.programs.rofi.finalPackage
      config.programs.dank-material-shell.package
      pkgs.jq
    ];
    text = ''
      history="$(dms clipboard history --json)"
      if [ "$(printf '%s' "$history" | jq 'length')" -eq 0 ]; then
        exit 0
      fi

      selection="$(printf '%s' "$history" | jq -r '.[] | "\(.id)\t\(.preview)"' | rofi -dmenu -no-custom -p Clipboard)" || exit 0
      [ -n "$selection" ] || exit 0

      id="''${selection%%"$(printf '\t')"*}"
      dms clipboard get "$id" --copy
    '';
  };
in {
  systemd.user.services.dms.Service.ExecStartPre = ["${migrateCliphist}/bin/migrate-cliphist-to-dms"];
  home.packages = [clipboardHistory];
}
