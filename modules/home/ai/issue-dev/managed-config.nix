# Operator-owned input. Home Manager freezes this as managed.json; it is not
# loaded from the repository being worked on or from a mutable XDG file.
{
  pi,
  pstackExtension,
}: let
  # Leave off until the owner separately confirms an implementation-only rollout.
  enablePstackRouting = false;
  defaultPi = {
    driver = "pi";
    executable = pi;
    args = [];
    skills = [];
    extensions = [];
  };
in {
  version = 1;
  repos = [
    "yDog-1/kelpi"
    "yDog-1/herdr-kt"
    "yDog-1/ghron"
    "yDog-1/nix-config"
  ];
  profiles = {
    implementation =
      defaultPi
      // {
        extensions =
          if enablePstackRouting
          then [pstackExtension]
          else [];
      };
    # Example: defaultPi // { args = [ "--thinking" "high" ]; }
    repair = defaultPi;
    review = defaultPi;
    investigation = "status-only";
  };
}
