{
  lib,
  buildGoModule,
  bash,
  bubblewrap,
  coreutils,
  gnugrep,
  jq,
  python3,
  util-linux,
  git,
}:
buildGoModule {
  pname = "idd";
  version = "0.1.0";
  src = ./go;
  vendorHash = null;
  subPackages = ["cmd/issue-dev"];
  nativeCheckInputs = [bash git jq python3 util-linux];
  checkPhase = ''
    runHook preCheck
    IDD_TEST_RUNTIME=${./runtime} go test ./...
    runHook postCheck
  '';
  postBuild = ''
    CGO_ENABLED=0 go build -trimpath -o idd-investigator-worker ./cmd/idd-investigator-worker
  '';
  postInstall = ''
    install -Dm755 idd-investigator-worker "$out/libexec/idd-investigator-worker"
    ln -s ${lib.getExe bubblewrap} "$out/libexec/idd-bwrap"
    data="$out/share/issue-dev"
    mkdir -p "$data"
    cp --no-preserve=mode ${./runtime}/*.graphql \
      ${./runtime}/{github.jq,github.sh,ci-infra.sh,go-adapter.sh,initial-abandon.sh,status.sh,repairs.sh,repair-policy.py,start-pi.py} "$data/"
    for query in pr open-prs; do
      cat ${./runtime}/"$query.graphql" ${./runtime}/pr-fields.graphql > "$data/$query.graphql"
    done
    mv "$out/bin/issue-dev" "$out/bin/.issue-dev-go"
    cat > "$out/bin/issue-dev" <<EOF
    #!${lib.getExe bash}
    export PATH=${lib.makeBinPath [bash coreutils gnugrep jq python3 util-linux]}:"\$PATH"
    unset GH_TOKEN GITHUB_TOKEN GH_REPO GH_DEBUG
    export ISSUE_DEV_LAUNCHER="\''${ISSUE_DEV_LAUNCHER:-\$0}"
    exec "$out/bin/.issue-dev-go" "\$@"
    EOF
    chmod +x "$out/bin/issue-dev"
  '';
  meta.mainProgram = "issue-dev";
}
