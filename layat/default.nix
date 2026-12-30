{
  inputs,
  pkgs,
}: checkoutRoot:
inputs.layat.lib.mkManifest {
  inherit pkgs;
  root = inputs.layat.lib.homeRoot;
  entries = import ./ydog-1 {inherit checkoutRoot inputs pkgs;};
}
