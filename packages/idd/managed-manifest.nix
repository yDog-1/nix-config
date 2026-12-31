# A syntactically valid store path is not enough: the launcher GC root must
# retain every configured executable, skill, and extension after admission.
{pkgs}: config: let
  inherit (pkgs) lib;
  roles = ["implementation" "repair" "review"];
  resources =
    lib.concatMap (role: let
      profile = config.profiles.${role};
    in
      [profile.executable] ++ profile.skills ++ profile.extensions)
    roles;
  rootOf = path: let
    parts = builtins.match "(/nix/store/[0-9a-z]{32}-[A-Za-z0-9+._?=-]+)(/.*)?" (builtins.unsafeDiscardStringContext path);
  in
    if !builtins.isString path || !builtins.hasContext path
    then throw "managed IDD resource paths must carry Nix string context (use a Nix path or package interpolation, not a literal store path)"
    else if parts == null
    then throw "managed IDD resource paths must be absolute Nix store paths"
    else builtins.head parts;
  roots = lib.unique (map rootOf resources);
  manifest = pkgs.writeText "issue-dev-managed-input.json" (builtins.toJSON config);
  closure = pkgs.closureInfo {rootPaths = [manifest];};
  check = root: ''
    if ! grep -Fxq -- ${lib.escapeShellArg root} ${closure}/store-paths; then
      echo 'managed IDD resource is outside the manifest closure' >&2
      exit 1
    fi
  '';
in
  # Check context on each field before deduplication could hide a bad value.
  builtins.deepSeq (map rootOf resources) (pkgs.runCommand "issue-dev-managed.json" {nativeBuildInputs = [pkgs.gnugrep];} ''
    ${lib.concatMapStrings check roots}
    cp ${manifest} "$out"
  '')
