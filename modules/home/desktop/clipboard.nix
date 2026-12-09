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
in {
  systemd.user.services.dms.Service.ExecStartPre = ["${migrateCliphist}/bin/migrate-cliphist-to-dms"];
}
