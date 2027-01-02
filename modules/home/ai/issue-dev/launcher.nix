{
  pkgs,
  issueDevPackage,
  piPackage,
  stateDir,
  legacyStateDir,
  enablePstackRouting ? false,
  # Implementation-only; no ambient settings may enable a substitute.
  piLimitsWait ? {
    enable = false;
    fallback-models = [];
    prefer-the-same-model = false;
  },
}: let
  inherit (pkgs) lib;
  pi = lib.getExe piPackage;
  pstackBundle = import ../../../../packages/idd/pstack-routing.nix {
    inherit pkgs;
    pi = piPackage.iddRoutingPi or (throw "managed pstack requires the reviewed Pi wrapper");
  };
  pstackExtension = "${pstackBundle}/pstack-routing.mjs";
  rateWait = import ../../../../packages/idd/rate-wait.nix {inherit pkgs pi;};
  managedConfig =
    assert lib.assertMsg (builtins.isBool (piLimitsWait.enable or null)
      && piLimitsWait
      == {
        inherit (piLimitsWait) enable;
        fallback-models = [];
        prefer-the-same-model = false;
      }) "Managed Pi rate waiting requires fallback-models = [] and prefer-the-same-model = false.";
    assert lib.assertMsg (!(piLimitsWait.enable && enablePstackRouting))
    "Select at most one managed implementation extension.";
      import ./managed-config.nix {
        inherit pi pstackExtension enablePstackRouting rateWait;
        enableRateWait = piLimitsWait.enable;
      };
  inherit (managedConfig) repos;
  manifest = import ../../../../packages/idd/managed-manifest.nix {inherit pkgs;} managedConfig;
  repoFile = pkgs.writeText "issue-dev-repos" (lib.concatLines repos);
  snapshot = pkgs.runCommand "issue-dev-config" {} ''
    mkdir -p "$out/prompts"
    cp ${manifest} "$out/managed.json"
    cp ${repoFile} "$out/repos"
    cp ${./implement.md} "$out/prompts/implement.md"
    cp ${./review.md} "$out/prompts/review.md"
    ${lib.optionalString enablePstackRouting ''
      ln -s ${pstackExtension} "$out/pstack-routing.mjs"
      ln -s ${pi} "$out/pstack-pi"
    ''}
    ${lib.optionalString piLimitsWait.enable ''
      ln -s ${rateWait.extension} "$out/rate-wait.ts"
      ln -s ${rateWait.executable} "$out/rate-wait-pi"
    ''}
  '';
  mkRunner = snapshot:
    (pkgs.writeShellScriptBin "issue-dev" ''
      export PATH=${lib.makeBinPath [piPackage pkgs.git pkgs.gh pkgs.ghq pkgs.herdr-core pkgs.nix]}:"$PATH"
      unset GH_TOKEN GITHUB_TOKEN GH_REPO GH_DEBUG NIX_DAEMON_SOCKET_PATH
      export ISSUE_DEV_CONFIG=${snapshot}
      export ISSUE_DEV_PROMPTS=${snapshot}/prompts
      export ISSUE_DEV_STATE=${lib.escapeShellArg stateDir}
      export ISSUE_DEV_LEGACY_STATE=${lib.escapeShellArg legacyStateDir}
      # $0 can still name a profile link that activation repointed. Nix
      # substitutes the immutable launcher path into the script at build time.
      export ISSUE_DEV_LAUNCHER=${builtins.placeholder "out"}/bin/issue-dev
      exec ${lib.getExe issueDevPackage} _managed "$@"
    '').overrideAttrs (old: {
      checkPhase = old.checkPhase + ''ln -s ${snapshot} "$out/config"'';
    });
in {
  inherit mkRunner pi pstackExtension rateWait repos snapshot;
  runner = mkRunner snapshot;
}
