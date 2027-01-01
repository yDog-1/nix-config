"""Packaged verification CLI acceptance, run only in the offline IDD guest."""

import hashlib
import json
import os
import re
import shlex
import subprocess
import sys
from pathlib import Path
from tempfile import TemporaryDirectory

REPO = "yDog-1/verification-fixture"
OWNER, NAME = REPO.split("/")
ACTOR = {"__typename": "User", "login": OWNER, "id": "U_fixture"}
STAMP = "2027-01-01T00:00:00Z"


def mock_github(root, args):
    request = json.loads((root / "request.json").read_text())
    n = request["number"]
    endpoint = f"repos/{REPO}/issues/{n}/comments"
    comment = root / "published.json"
    published = json.loads(comment.read_text()) if comment.exists() else None

    def record(event):
        with (root / "events").open("a") as log:
            print(event, file=log)

    def node(body, ident):
        return dict(id=ident, body=body, author=ACTOR, createdAt=STAMP,
                    isMinimized=False, includesCreatedEdit=False, lastEditedAt=None)

    def page(nodes):
        return dict(totalCount=len(nodes), nodes=nodes,
                    pageInfo=dict(hasNextPage=False, endCursor="cursor" if nodes else None))

    key = dict(id="R_fixture", nameWithOwner=REPO)
    variables = ["-f", f"owner={OWNER}", "-f", f"name={NAME}", "-F", f"number={n}"]
    if args[:3] == ["api", "graphql", "-f"] and args[4:] == variables:
        # The mock's authoritative comment is independent of the CLI's local file.
        graph_comment = (root / "owner-comment").read_text()
        nodes = [node(graph_comment, request["request_id"])]
        if published:
            nodes.append(node(published["body"], "IC_published"))
        revision = request["revision"]
        if (root / "stale").exists():
            revision = "f" * 40
        target = dict(id=request["target_id"], number=n, state="OPEN", author=ACTOR, comments=page(nodes))
        repo = dict(key, owner=ACTOR, defaultBranchRef=dict(name="main", target=dict(oid=revision)))
        if request["kind"] == "pr" and args[3].startswith("query=query PRInvestigation("):
            target.update(headRefOid=revision, baseRefOid=request["base"], baseRefName="main",
                          isCrossRepository=False, headRepository=key)
            repo["defaultBranchRef"]["target"]["oid"] = request["base"]
            repo["pullRequest"] = target
            record("verify-pr")
        elif request["kind"] == "issue" and args[3].startswith("query=query IssueVerification("):
            repo["issue"] = target
            record("verify-issue")
        else:
            record("unexpected")
            return 2
        print(json.dumps(dict(data=dict(viewer=dict(id=ACTOR["id"], login=OWNER), repository=repo))))
        return 0
    if (request["kind"] == "issue" and args[:3] == ["api", "graphql", "-F"]
            and args[4:] == variables and args[3].endswith("/issue-dependencies.graphql")):
        target = dict(number=n, repository=key, blockedBy=page([]))
        print(json.dumps(dict(data=dict(repository=dict(issue=target)))))
        record("dependencies")
        return 0
    if args == ["api", "--paginate", "--slurp", endpoint]:
        record(f"read {endpoint} {published['id'] if published else 'no-report'}")
        original = dict(id=7000 + n, body=(root / "owner-comment").read_text(),
                        created_at=STAMP, updated_at=STAMP, user=dict(login=OWNER, type="User"))
        print(json.dumps([[original, published] if published else [original]]))
        return 0
    if (len(args) == 6 and args[:5] == ["api", "--method", "POST", endpoint, "-f"]
            and args[5].startswith("body=") and published is None):
        body = args[5].removeprefix("body=")
        comment.write_text(json.dumps(dict(id=9000 + n, body=body, created_at=STAMP, updated_at=STAMP,
                                           user=dict(login=OWNER, type="User"))))
        record(f"post {endpoint}")
        # The POST response is lost. Only a separate comment listing can prove delivery.
        return 1
    record("unexpected")
    return 2


def test_cli(launcher, kind):
    with TemporaryDirectory(prefix=f"idd-verification-{kind}-") as tmp:
        root = Path(tmp)
        config, state, home, bin_dir, repo = (root / p for p in ("config", "state", "home", "bin", "repo"))
        for path in (config, state, home, bin_dir, repo):
            path.mkdir(mode=0o700)
        env = dict(PATH=f"{bin_dir}:{os.environ['PATH']}", HOME=str(home), LANG="C",
                   ISSUE_DEV_CONFIG=str(config), ISSUE_DEV_STATE=str(state), GIT_CONFIG_NOSYSTEM="1",
                   GIT_CONFIG_GLOBAL="/dev/null", XDG_CONFIG_HOME=str(home / ".config"))
        (config / "repos").write_text(REPO + "\n")
        (state / "enabled").touch()
        gh = bin_dir / "gh"
        gh.write_text("#!/bin/sh\nexec " + shlex.join([sys.executable, __file__, "--mock-gh", str(root)]) + ' "$@"\n')
        gh.chmod(0o700)

        def git(*args):
            return subprocess.check_output(["git", "-C", str(repo), *args], env=env, text=True, timeout=10).strip()

        def commit(message):
            git("-c", "user.name=Synthetic", "-c", "user.email=fixture@example.invalid", "commit", "-qm", message)
            return git("rev-parse", "HEAD")

        git("init", "-qb", "main", "--object-format=sha1")
        git("-c", "user.name=Synthetic", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "base")
        base = git("rev-parse", "HEAD")
        if kind == "pr":
            git("switch", "-qc", "fixture-pr")
        fixture_path = "tests/verification.json"
        (repo / "tests").mkdir()

        def compact(value):
            return json.dumps(value, separators=(",", ":"))

        fixture = compact(dict(
            replies=[dict(after_ticks=0, status=200,
                          body=compact(dict(request_id=f"fixture-{i:02}", lease="synthetic-lease"))) for i in range(1, 19)],
            refusal=dict(after_ticks=1, status=403,
                         body=compact(dict(request_id="refusal-control", error="policy_denied"))),
        )) + "\n"
        (repo / fixture_path).write_text(fixture)
        git("add", fixture_path)
        head = commit("synthetic fixture")
        digest = hashlib.sha256(fixture.encode()).hexdigest()
        number = 24 if kind == "issue" else 25
        request = dict(kind=kind, repo=REPO, number=number, target_id=f"TARGET_{number}", request_id=f"IC_{number}",
                       attempt_key="a" * 32, revision=head, base_ref="main", profile="synthetic-fixtures-v1",
                       categories="fixture-coverage,refusal-behavior", evidence_path=fixture_path, fixture_sha256=digest)
        if kind == "pr":
            request["base"] = base
        (root / "request.json").write_text(json.dumps(request))
        revision = f"{head} {base}" if kind == "pr" else head
        (root / "owner-comment").write_text(
            f"/agent verify-{kind} {REPO} #{number} {revision} synthetic-fixtures-v1 "
            f"fixture-coverage,refusal-behavior {'a' * 32} {fixture_path} {digest}"
        )
        approval = root / "verification.json"
        approval.touch(mode=0o600)

        def verify(pins, enabled=True):
            approval.write_text(json.dumps(dict(version=1, enabled=enabled, request=pins, git_dir=str(repo / ".git"))))
            return subprocess.run([launcher, "verify-evidence", REPO, str(approval)], env=env,
                                  capture_output=True, text=True, timeout=40)

        assert verify(request, enabled=False).returncode == 2
        assert not (root / "events").exists(), "a GitHub comment alone must not start the CLI"
        unauthorized = verify(dict(request, request_id="IC_unapproved"))
        assert unauthorized.returncode == 1 and "request not admitted" in unauthorized.stderr, unauthorized
        (root / "stale").touch()
        stale = verify(request)
        assert stale.returncode == 1 and "request not admitted" in stale.stderr, stale
        (root / "stale").unlink()
        journals = state / "verification-reports"
        assert not (root / "published.json").exists() and not list(journals.glob("*.json"))

        result = verify(request)
        assert result.returncode == 0 and "delivery=delivered outcome=pass" in result.stdout, result
        event_log = (root / "events").read_text().splitlines()
        endpoint = f"repos/{REPO}/issues/{number}/comments"
        assert f"verify-{kind}" in event_log and "unexpected" not in event_log, event_log
        post = f"post {endpoint}"
        assert event_log.count(post) == 1
        assert f"read {endpoint} no-report" in event_log[:event_log.index(post)], event_log
        receipt_read = f"read {endpoint} {9000 + number}"
        assert receipt_read in event_log[event_log.index(post) + 1 :], event_log

        report = json.loads((root / "published.json").read_text())["body"]
        label = "PR" if kind == "pr" else "Issue"
        assert f"{label} #{number} · revision `{head}`" in report
        assert f"request `IC_{number}`" in report and f"/blob/{head}/{fixture_path}" in report
        assert f"SHA-256 `{digest}`" in report and "`refusal-control`: `known-refusal`" in report
        assert len(re.findall(r"^- `fixture-\d\d`: `pass`$", report, re.M)) == 18
        if kind == "pr":
            assert f"· base `{base}`" in report
        (journal,) = journals.glob("*.json")
        durable = journal.read_bytes()
        record = json.loads(durable)
        assert record["comment_id"] == 9000 + number and record["post_attempts"] == 1
        assert record["validation"] == "valid" and record["approval"]["Revision"] == head
        assert record["issue_id"] == request["target_id"]
        marker = f"<!-- issue-dev:verification-report:v1:{kind}:{head}:{hashlib.sha256(request['request_id'].encode()).hexdigest()}"
        assert re.fullmatch(r"[0-9a-f]{32}", record["receipt"])
        assert report.endswith(f"{marker}:{record['receipt']} -->")

        again = verify(request)
        assert again.returncode == 0 and again.stdout == result.stdout, again
        assert journal.read_bytes() == durable and (root / "events").read_text().splitlines().count(post) == 1
        assert git("rev-parse", "HEAD") == head and git("status", "--porcelain") == ""
        assert not (state / "jobs").exists() and not (state / "investigation-reports").exists()
        print(f"PASS: TestPackagedVerificationCLI/{kind} (authorized target, publication, read-back, durable receipt)")


if __name__ == "__main__":
    if sys.argv[1] == "--mock-gh":
        sys.exit(mock_github(Path(sys.argv[2]), sys.argv[3:]))
    _, launcher, kind = sys.argv
    assert kind in ("issue", "pr")
    test_cli(launcher, kind)
