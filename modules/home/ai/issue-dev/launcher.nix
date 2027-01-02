{
  pkgs,
  issueDevPackage,
  piPackage,
  stateDir,
  legacyStateDir,
  enablePstackRouting ? false,
  # No ambient or upstream settings may enable a model/provider substitute.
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
  managedConfig = assert lib.assertMsg (piLimitsWait
    == {
      enable = false;
      fallback-models = [];
      prefer-the-same-model = false;
    }) ''
    Managed Pi must keep pi-limits-wait 0.6.29 disabled with fallback-models = []
    and prefer-the-same-model = false. The package reads ambient fallback
    settings and cannot restrict waiting and retrying to confirmed rate-limit
    rejections; it also retries uncertain transport failures.
  '';
    import ./managed-config.nix {inherit pi pstackExtension enablePstackRouting;};
  inherit (managedConfig) repos;
  manifest = import ../../../../packages/idd/managed-manifest.nix {inherit pkgs;} managedConfig;
  repoFile = pkgs.writeText "issue-dev-repos" (lib.concatLines repos);
  snapshot = pkgs.runCommand "issue-dev-config" {} ''
    mkdir -p "$out/prompts"
    cp ${manifest} "$out/managed.json"
    cp ${repoFile} "$out/repos"
    cp ${./implement.md} "$out/prompts/implement.md"
    cp ${./review.md} "$out/prompts/review.md"
    ${lib.optionalString (managedConfig.profiles.implementation.extensions == [pstackExtension]) ''
      ln -s ${pstackExtension} "$out/pstack-routing.mjs"
      ln -s ${pi} "$out/pstack-pi"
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
  inherit mkRunner pi pstackExtension repos snapshot;
  runner = mkRunner snapshot;
}
