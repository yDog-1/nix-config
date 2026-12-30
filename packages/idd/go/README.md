# IDD implementation and tests

The Nix package `idd` installs `issue-dev`. Go owns dispatch, worker lifetime,
locking, and journal transitions. The GitHub CLI adapters use the existing
GraphQL queries and `github.jq` normalizer. The repair budget uses the existing
`repair-policy.py`.

The package reads state in place. It does not convert or clear records. The same
nonblocking `flock` files protect both implementations. An unrecognized journal
is not permission to start again. An unconfirmed merge request keeps its `sent`
receipt, so a later process cannot send the same request again.

Run these checks without activating Home Manager:

```sh
(cd packages/idd/go && go test -race ./... && go vet ./...)
nix build --no-link .#idd
nix build --no-link .#checks.x86_64-linux.idd-golden \
  .#checks.x86_64-linux.issue-dev-standalone .#checks.x86_64-linux.issue-dev
```

The golden check runs the frozen transcripts against the Bash reference and the
Go package. It also passes Bash-written journals, queued dispatches, and write
receipts to Go in temporary state directories. The tests use fake GitHub and
Pi commands. They do not read or modify the host's IDD state.
