{
  pkgs,
  pi,
}: let
  source = pkgs.fetchurl {
    url = "https://registry.npmjs.org/oira666_pi-limits-wait/-/oira666_pi-limits-wait-0.6.29.tgz";
    hash = "sha512-4VSyff9A8fjx9m4nK822gfdDScoPd84XUuQ1towcpcRGo/jZMCUmk44IbkL7IlBwYX76B9MIaaI08c/VCBZedQ==";
  };
  bundle = pkgs.runCommand "idd-pi-limits-wait-0.6.29" {} ''
    mkdir -p "$out"
    tar -xzf ${source} --strip-components=1 -C "$out"
    # Pin only the settings input. The extension's runtime, retry behavior and
    # entry point are upstream's; neither HOME nor Pi's agent dir is repointed.
    substituteInPlace "$out/src/settings.ts" --replace-fail \
      'const { config, loadedPaths, warnings } = readFallbackSettings(
          ctx.cwd,
          getAgentDir(),
          homedir(),
          typeof ctx.isProjectTrusted === "function" && ctx.isProjectTrusted(),
        );' \
      'const { config, loadedPaths, warnings } = {
          config: { "fallback-models": [], "prefer-the-same-model": false },
          loadedPaths: [] as string[], warnings: [] as string[],
        };'
  '';
in {
  extension = "${bundle}/src/index.ts";
  executable = "${pkgs.writeShellScript "idd-rate-wait-pi" ''
    set -e
    # In particular, never inherit the out-of-band "retry now" control path.
    unset "''${!PI_LIMITS_WAIT_@}"
    export PI_LIMITS_WAIT_DEFAULT_WAITING=true
    exec ${pi} "$@"
  ''}";
}
