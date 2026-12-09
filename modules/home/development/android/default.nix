{
  config,
  lib,
  pkgs,
  ...
}: let
  androidenv = pkgs.androidenv.override {licenseAccepted = true;};
  sdk =
    (androidenv.composeAndroidPackages {
      includeEmulator = true;
      includeSystemImages = true;
      includeNDK = false;
      systemImageTypes = ["google_apis_ps16k"];
      abiVersions = ["x86_64"];
    }).androidsdk;
  androidHome = "${sdk}/libexec/android-sdk";
  sdkVariables = {
    ANDROID_HOME = androidHome;
    ANDROID_SDK_ROOT = androidHome; # Legacy tools expect both paths to match.
  };
  guiVariables = sdkVariables // {inherit (config.home.sessionVariables) JAVA_HOME;};
in {
  programs.java.enable = true;

  home.packages = [
    (pkgs.android-studio.withSdk sdk)
    sdk
    pkgs.kotlin-language-server
  ];

  home.sessionVariables = sdkVariables;
  xdg.configFile."uwsm/env".text = lib.mkAfter (lib.concatStrings (
    lib.mapAttrsToList (name: value: "export ${name}=${lib.escapeShellArg value}\n") guiVariables
  ));
}
