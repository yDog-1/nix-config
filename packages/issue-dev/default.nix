{
  lib,
  runCommand,
  bash,
  coreutils,
  gnugrep,
  jq,
  python3,
  util-linux,
}:
runCommand "issue-dev" {
  meta.mainProgram = "issue-dev";
} ''
  data="$out/share/issue-dev"
  mkdir -p "$out/bin" "$data"
  cp --no-preserve=mode ${./runtime}/* "$data/"
  for query in pr open-prs; do
    cat ${./runtime}/"$query.graphql" ${./runtime}/pr-fields.graphql > "$data/$query.graphql"
  done
  cat > "$out/bin/issue-dev" <<EOF
  #!${lib.getExe bash}
  export PATH=${lib.makeBinPath [coreutils gnugrep jq python3 util-linux]}:"\$PATH"
  unset GH_TOKEN GITHUB_TOKEN GH_REPO GH_DEBUG
  export ISSUE_DEV_LAUNCHER="\''${ISSUE_DEV_LAUNCHER:-\$0}"
  exec ${lib.getExe bash} "$data/issue-dev.sh" "\$@"
  EOF
  chmod +x "$out/bin/issue-dev"
''
