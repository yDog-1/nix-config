{
  pkgs,
  pi,
}: let
  exe = pkgs.lib.getExe pi;
in
  pkgs.runCommand "idd-pstack-routing" {nativeBuildInputs = [pkgs.python3];} ''
    mkdir -p "$out"
    cp ${./pstack-routing.mjs} "$out/pstack-routing.mjs"
    python3 -B ${../../tests/idd-pstack-routing.py} ${exe} "$out/pstack-routing.mjs" ${../../tests/idd-pstack-provider.mjs}
  ''
