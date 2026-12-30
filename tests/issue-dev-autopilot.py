"""Initial scheduler integration: real controller/git, fixture GitHub/Core/Pi."""
import fcntl
import hashlib
import json
import os
import re
import select
import shutil
import signal
import subprocess as sp
import sys
import tempfile
import time
from pathlib import Path

OWNER = dict(__typename="User", login="yDog-1")
REPO, OTHER = "yDog-1/widget", "yDog-1/other"
WAIT_MARKER = "<!-- issue-dev:status:initial-reservation -->"
INVESTIGATION_MARKER = "<!-- issue-dev:status:investigation -->"


def read(path):
    return json.loads(path.read_text())


def write(path, value):
    tmp = path.with_name(f"{path.name}.{os.getpid()}")
    tmp.write_text(json.dumps(value))
    tmp.replace(path)


def conn(nodes):
    return dict(totalCount=len(nodes), pageInfo=dict(hasNextPage=False, endCursor="end" if nodes else None), nodes=nodes)


def label(name):
    return dict(name=name)


def issue(repo, number, parent=None, *, labels=(), state="OPEN", author=OWNER):
    return dict(id=f"{repo}-{number}", number=number, state=state,
                stateReason="COMPLETED" if state == "CLOSED" else None,
                closedAt="2026-01-01T00:00:00Z" if state == "CLOSED" else None,
                author=author, repository=dict(nameWithOwner=repo, id=repo),
                url=f"https://github.com/{repo}/issues/{number}",
                parent=dict(id=f"{repo}-{parent}", number=parent, repository=dict(nameWithOwner=repo)) if parent else None,
                body="", editor=None, lastEditedAt=None, includesCreatedEdit=False,
                userContentEdits=edit_history([]), labels=conn(list(map(label, labels))),
                subIssues=conn([]), blockedBy=conn([]),
                closedByPullRequestsReferences=conn([]))


def edit_history(nodes):
    history = conn(nodes)
    history["pageInfo"]["hasPreviousPage"] = False
    return history


def model_file(repo):
    return Path(os.environ["MOCK_ROOT"], repo.split("/")[1] + ".json")


def model(repo):
    return read(model_file(repo))


def change_pr(repo, number, state, *, close=False, linked=True, closed_at="2026-01-01T00:00:00Z"):
    data = model(repo)
    pr = dict(number=number + 100, state=state, author=OWNER, baseRefName="main",
              headRefName=f"issue-dev/issue-{number}", headRepository=dict(nameWithOwner=repo), isDraft=True,
              closedAt=closed_at if state == "CLOSED" else None, headRefOid=f"{number:040x}")
    data["prs"] = [p for p in data["prs"] if p["number"] != pr["number"]] + [pr]
    target = data["issues"][str(number)]
    target["closedByPullRequestsReferences"] = conn([
        dict(number=pr["number"], state=state, repository=dict(nameWithOwner=repo))] if linked else [])
    if close:
        target.update(state="CLOSED", stateReason="COMPLETED", closedAt=closed_at)
    if number == 1 and close:
        data["issues"]["2"]["blockedBy"] = conn([target])
    write(model_file(repo), data)


def log(name, value):
    with Path(os.environ["MOCK_ROOT"], name).open("a") as f:
        f.write(json.dumps(value) + "\n")


def merge_receipts(repo, number):
    job = Path(os.environ["XDG_STATE_HOME"], "issue-dev", "jobs", repo, f"pr-{number}")
    return [read(path) for path in sorted(job.glob("*.event.merge"))]


def check_graphql_args(args, query, fields):
    # Validate flags and fields as well as the recognized query name. In
    # particular, never interpret a request with an added method as a read.
    if query == "pr.graphql" and args[-1] == "--include":
        args = args[:-1]
    expected = {"query": "-F"}
    assert fields["query"].startswith("@/"), fields
    if query == "issue-abandon-command.graphql":
        expected.update(id="-F")
        assert fields["id"], fields
    else:
        expected.update(owner="-f", name="-f")
        assert f'{fields["owner"]}/{fields["name"]}' in {REPO, OTHER}, fields
        if query not in {"initial-queue.graphql", "initial-prs.graphql", "investigation-queue.graphql"}:
            expected.update(number="-F")
            assert re.fullmatch(r"[1-9][0-9]{0,9}", fields["number"]), fields
        if query in {"issue.graphql", "issue-abandon.graphql"}:
            expected.update(head="-f")
            assert fields["head"] == f'issue-dev/issue-{fields["number"]}', fields
    assert fields.keys() == expected.keys(), args
    assert len(args) == 2 * len(expected) and all(
        expected[value.split("=", 1)[0]] == flag for flag, value in zip(args[::2], args[1::2], strict=True)
    ), args


def gh(args):
    golden = os.environ.get("GOLDEN_FIXTURE")
    if args[:2] == ["api", "graphql"]:
        fields = dict(arg.split("=", 1) for arg in args[2:] if "=" in arg)
        query = Path(fields["query"]).name
        if golden:
            check_graphql_args(args[2:], query, fields)
        if query == "issue-abandon-command.graphql":
            node = None
            for path in Path(os.environ["MOCK_ROOT"]).glob("comments-*"):
                _, widget, number = path.name.split("-")
                for comment in read(path):
                    if comment.get("node_id") == fields["id"]:
                        node = dict(__typename="IssueComment", id=comment["node_id"], body=comment["body"],
                                    createdAt=comment["created_at"], lastEditedAt=None, includesCreatedEdit=False,
                                    isMinimized=comment.get("minimized", False), author=OWNER,
                                    issue=dict(id=f"yDog-1/{widget}-{number}"))
            print(json.dumps(dict(data=dict(node=node))))
            return
        repo = f'{fields["owner"]}/{fields["name"]}'
        data = model(repo)
        issues = data["issues"]
        node = dict(nameWithOwner=repo, defaultBranchRef=dict(name="main"))
        number = fields.get("number")
        if query == "initial-queue.graphql":
            for key, name in [("ready", "agent:ready"), ("parents", "agent:autopilot")]:
                node[key] = conn([dict(number=i["number"]) for i in issues.values()
                                  if i["state"] == "OPEN" and label(name) in i["labels"]["nodes"]])
        elif query == "investigation-queue.graphql":
            node["issues"] = conn([dict(number=i["number"]) for i in issues.values()
                                   if label("agent:investigate") in i["labels"]["nodes"]])
            if os.environ.get("WRONG_INVESTIGATION_REPO"):
                node["nameWithOwner"] = OTHER
            if os.environ.get("INCOMPLETE_INVESTIGATION_QUEUE"):
                node["issues"]["pageInfo"]["hasNextPage"] = True
        elif query == "pr.graphql" and os.environ.get("GOLDEN_FIXTURE"):
            log("pr-reads", [repo, int(number)])
            remaining = int(os.environ.get("PR_BUSY_READS", "0"))
            if remaining and len((Path(os.environ["MOCK_ROOT"]) / "pr-reads").read_text().splitlines()) <= remaining:
                print('HTTP/2.0 503 Service Unavailable\nRetry-After: 0\n\n{}')
                sys.exit(1)
            pr = next((p for p in data["prs"] if p["number"] == int(number)), None)
            if (pr and (new_head := os.environ.get("MERGE_CHANGED_HEAD"))
                    and any(receipt["status"] == "proposed" for receipt in merge_receipts(repo, number))):
                # Only the post-proposal read sees the changed revision. Pi
                # and the start observer have already completed by this point.
                pr["headRefOid"] = new_head
                pr["commits"]["nodes"][0]["commit"]["oid"] = new_head
                log("changed-pr-reads", [repo, int(number), new_head])
            node["pullRequest"] = pr
        elif query == "initial-prs.graphql":
            node["pullRequests"] = conn([pr for pr in data["prs"] if pr["state"] == "OPEN"])
            if data.get("incomplete_prs"):
                node["pullRequests"]["pageInfo"]["hasNextPage"] = True
        elif query in {"autopilot-parent.graphql", "issue.graphql", "issue-dependencies.graphql", "issue-abandon.graphql"}:
            mutation = os.environ.get("CHECKOUT_RACE")
            tree = Path(os.environ["XDG_STATE_HOME"], "issue-dev", "worktrees", repo, "issue-1", ".git")
            if mutation and tree.exists():
                if mutation == "parent":
                    issues["50"]["labels"] = conn([])
                elif mutation == "dependencies":
                    issues["1"]["blockedBy"] = conn([issue(repo, 80)])
                write(model_file(repo), data)
            node["issue"] = issues.get(number)
            if query in {"issue.graphql", "issue-abandon.graphql"}:
                node["branchPRs"] = conn([pr for pr in data["prs"] if pr["headRefName"] == fields["head"]])
            if query == "issue-abandon.graphql" and data.get("abandon_api_failure"):
                print(json.dumps({"errors": [{"message": "mock unavailable"}]}))
                return
        else:
            raise AssertionError(args)
        print(json.dumps(dict(data=dict(repository=node))))
    elif args == ["api", "user", "--jq", ".login"]:
        print("yDog-1")
    elif args[:3] == ["api", "--paginate", "--slurp"]:
        if golden:
            assert len(args) == 4 and re.fullmatch(r"repos/yDog-1/(widget|other)/issues/[1-9][0-9]*/comments", args[-1]), args
        parts = args[-1].split("/")
        file = Path(os.environ["MOCK_ROOT"], f"comments-{parts[2]}-{parts[4]}")
        print(json.dumps([read(file) if file.exists() else []]))
    elif args[:3] == ["api", "--method", "PUT"] and os.environ.get("GOLDEN_FIXTURE"):
        # No Git or GitHub mutation: even a confirmed response is synthetic.
        outcome = os.environ.get("MERGE_RESPONSE")
        endpoint = os.environ.get("MERGE_ENDPOINT", "")
        sha = os.environ.get("MERGE_SHA", "")
        assert outcome in {"confirmed", "ambiguous"}, args
        assert re.fullmatch(r"repos/yDog-1/(widget|other)/pulls/[1-9][0-9]*/merge", endpoint), args
        assert re.fullmatch(r"[0-9a-f]{40}", sha), args
        assert args[3:] == [endpoint, "-f", f"sha={sha}", "-f", "merge_method=squash"], args
        _, owner, repo, _, number, _ = endpoint.split("/")
        receipts = [[receipt["status"], receipt["head"]] for receipt in merge_receipts(f"{owner}/{repo}", number)]
        log("merge-requests", dict(args=args[2:], receipts=receipts))
        if outcome == "ambiguous":
            sys.exit("mock connection lost after merge request")
        print('{"merged":true}')
    elif args[:2] == ["api", "--method"]:
        method, endpoint, flag, body = args[2:]
        if golden:
            assert flag == "-f" and body.startswith("body="), args
            tail = {"POST": r"[1-9][0-9]*/comments", "PATCH": r"comments/[1-9][0-9]*"}[method]
            assert re.fullmatch(r"repos/yDog-1/(widget|other)/issues/" + tail, endpoint), args
            log("writes", [method, endpoint, body.removeprefix("body=")])
        parts = endpoint.split("/")
        repo = parts[2]
        stamp = "2026-01-02T00:00:00Z"
        if method == "POST":
            number = int(parts[4])
            if body.endswith(INVESTIGATION_MARKER) and os.environ.get("DROP_INVESTIGATION_POST"):
                log("dropped-investigation-post", number)
                sys.exit("mock connection dropped before comment creation")
            file = Path(os.environ["MOCK_ROOT"], f"comments-{repo}-{number}")
            comments = read(file) if file.exists() else []
            existing = [c["id"] for path in file.parent.glob("comments-*") for c in read(path)]
            comments.append(dict(id=max(existing, default=1000) + 1, body=body[5:],
                                 created_at=stamp, updated_at=stamp, user=dict(type="User", login="yDog-1")))
        else:
            assert method == "PATCH"
            comment_id = int(parts[-1])
            (file, comment), = [(path, c) for path in Path(os.environ["MOCK_ROOT"]).glob(f"comments-{repo}-*")
                                 for c in read(path) if c["id"] == comment_id]
            number = int(file.name.rsplit("-", 1)[-1])
            comments = [dict(c, body=body[5:]) if c["id"] == comment["id"] else c for c in read(file)]
        write(file, comments)
        log("status", [repo, number, body])
        if method == "POST" and body.endswith(INVESTIGATION_MARKER) and os.environ.get("LOSE_INVESTIGATION_RESPONSE"):
            sys.exit("mock connection lost after GitHub created investigation status")
        if (method == "POST" and body.endswith(WAIT_MARKER)
                and os.environ.get("LOSE_WAIT_POST_RESPONSE") == f"{repo}/{number}"):
            log("lost-comment-response", [repo, number, comments[-1]["id"]])
            sys.exit("mock connection lost after GitHub created the comment")
    else:
        raise AssertionError(args)


def mock(name, args):
    if name == "gh":
        try:
            gh(args)
        except Exception:
            # Record parser errors and unknown operations even if the caller
            # suppresses stderr and ignores the return code. Scripted API
            # failures use SystemExit and do not go through this path.
            if os.environ.get("GOLDEN_FIXTURE"):
                log("unexpected-gh", args)
            raise
    elif name == "ghq":
        assert args == ["root"]
        print(Path(os.environ["MOCK_ROOT"], "ghq"))
    elif name == "hc":
        if args[0] == "ls":
            assert "--json" in args and any(arg.startswith("herdr.tab=") for arg in args)
            print(os.environ.get("MOCK_ACTIVE_TERMINALS", '{"terminals":[]}'))
            return
        separator = args.index("--")
        command = args[separator + 1:]
        if os.environ.get("GOLDEN_FIXTURE"):
            log("core", args[:separator])
            assert command[0] == os.environ["ISSUE_DEV_BIN"], command
        log("queued", command)
        if not os.environ.get("QUEUE_ONLY"):
            os.execvp(command[0], command)
    elif name == "git":
        if os.environ.get("GOLDEN_FIXTURE") and "push" in args:
            log("unexpected-git", args)
            sys.exit(2)
        if os.environ.get("FAIL_FETCH") and "fetch" in args:
            sys.exit(1)
        git = os.environ["REAL_GIT"]
        os.execv(git, [git, *args])
    else:
        assert name == "pi"
        golden = os.environ.get("GOLDEN_FIXTURE")
        cwd = os.getcwd()
        if golden:
            log("pi-invocations", dict(argv=args, cwd=cwd))
        try:
            prompt = args[-1]
            if golden and prompt.startswith("Review "):
                _, repo, _, number, *_ = prompt.split()
            else:
                _, _, repo, _, number, *_ = prompt.split()
            number = int(number.removeprefix("#"))
            if golden:
                head = sp.check_output(["git", "rev-parse", "--verify", "HEAD"], text=True).strip()
                assert re.fullmatch(r"[0-9a-f]{40}", head), head
                log("pi-revisions", head)
            log("starts", [repo, number, prompt])
            log("sessions", [args[args.index("--session-dir") + 1], args[args.index("--session-id") + 1], cwd])
        except Exception as error:
            if golden:
                log("unexpected-pi", type(error).__name__)
            raise
        if os.environ.get("HOLD_PI"):
            print(f"MOCK PI STARTED {os.getpgrp()} {os.getpid()}", flush=True)
            signal.pause()
        elif os.environ.get("RECLOSE_PR_AT"):
            change_pr(repo, number, "CLOSED", closed_at=os.environ["RECLOSE_PR_AT"])
            sys.exit(1)
        elif os.environ.get("GOLDEN_FIXTURE"):
            if result := os.environ.get("PI_RESULT"):
                print(result)
            sys.exit(int(os.environ.get("PI_EXIT", "0")))
        elif not os.environ.get("NO_PR"):
            change_pr(repo, number, "OPEN")


def init(repo):
    issues = [issue(repo, 1, 50), issue(repo, 2, 50), issue(repo, 3, 50), issue(repo, 4, 50),
              issue(repo, 5, 51), issue(repo, 6, 50, author=dict(__typename="User", login="other")),
              issue(repo, 7, 50), issue(repo, 50, labels=["agent:autopilot"]),
              issue(repo, 51, labels=["agent:autopilot"]), issue(repo, 60)]
    a, b = issues[-3:-1]
    a["body"] = "## Issue-dev autopilot\n```issue-dev\n- #7: repo-only\n- #6: repo-only\n- #2: repo-only\n- #1: repo-only\n```\n\n#4 requires a real device.\n- #3: repo-only"
    b["body"] = "## Issue-dev autopilot\n```issue-dev\n- #5: repo-only\n```"
    # #7 is approved in text, but GitHub doesn't list it as a direct child.
    a["subIssues"] = conn([*issues[:4], issues[5]])
    b["subIssues"] = conn([issues[4]])
    issues[1]["blockedBy"] = conn([issues[0]])
    bot = dict(number=901, state="OPEN", headRefName="issue-dev/issue-901", author=dict(__typename="Bot", login="dependabot"),
               headRepository=dict(nameWithOwner=repo))
    unrelated = dict(bot, number=902, author=OWNER, headRefName="some-other-work")
    write(model_file(repo), dict(issues={str(i["number"]): i for i in issues}, prs=[bot, unrelated]))


def setup(root):
    state_home = root / "state-home"
    state = state_home / "issue-dev"
    config_home = root / "config-home"
    config = config_home / "issue-dev"
    os.environ.update(MOCK_ROOT=str(root), XDG_STATE_HOME=str(state_home), XDG_CONFIG_HOME=str(config_home),
                      HOME=str(root), GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=str(root / "gitconfig"),
                      GIT_ALLOW_PROTOCOL="file")
    config.mkdir(parents=True)
    (config / "repos").write_text(f"{REPO}\n{OTHER}\n")
    (config / "implement.md").write_text("Implement the fixture issue.\n")
    state.mkdir(parents=True)
    (state / "enabled").touch()
    package = Path(os.environ["ISSUE_DEV_BIN"])
    bin_dir = root / "bin"
    bin_dir.mkdir()
    bash = shutil.which("bash")
    assert bash
    real_git = shutil.which("git")
    assert real_git
    os.environ["REAL_GIT"] = real_git
    for name in ["gh", "ghq", "hc", "pi", "git"]:
        exe = bin_dir / name
        exe.write_text(f'#!{bash}\nexec "{sys.executable}" "{Path(__file__).resolve()}" {name} "$@"\n')
        exe.chmod(0o700)
    os.environ.update(PATH=f'{bin_dir}:{os.environ["PATH"]}')

    def git(*args):
        sp.run(["git", *map(str, args)], check=True, timeout=10, capture_output=True)

    remote = root / "remote"
    git("init", "-b", "main", remote)
    git("-C", remote, "-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "--allow-empty", "-m", "base")
    for repo in [REPO, OTHER]:
        url = f"https://github.com/{repo}.git"
        git("config", "--global", "--add", f"url.{remote.as_uri()}.insteadOf", url)
        (root / "ghq/github.com/yDog-1").mkdir(parents=True, exist_ok=True)
        git("clone", url, root / "ghq/github.com" / repo)
        init(repo)

    return state, package, git


def test(root):
    state, package, git = setup(root)

    def run(*args, status=0, stdin="", **env):
        proc = sp.run([package, *args], env=os.environ | env, input=stdin, timeout=25, capture_output=True, text=True)
        assert proc.returncode == status, (args, proc.returncode, proc.stdout, proc.stderr)

    def logs(name):
        path = root / name
        return [json.loads(line) for line in path.read_text().splitlines()] if path.exists() else []

    def starts():
        return [tuple(entry[:2]) for entry in logs("starts")]

    def schedule(repo=REPO, **kw):
        run("schedule-initial", repo, **kw)

    def reconcile(repo=REPO, **kw):
        run("reconcile-issues", repo, **kw)

    def edit(fn, repo=REPO):
        data = model(repo)
        fn(data)
        write(model_file(repo), data)

    def journal(repo, number):
        key = hashlib.sha256(b"initial").hexdigest()
        return state / "jobs" / repo / f"issue-{number}/{key}.event"

    def reservation_comments(number):
        path = root / f"comments-other-{number}"
        return [c for c in read(path) if c["body"].endswith(WAIT_MARKER)] if path.exists() else []

    def wait_after_lost_post(number, blocker, *, parent=None):
        queued_before, starts_before = logs("queued"), starts()
        losses_before = logs("lost-comment-response")
        schedule(OTHER, LOSE_WAIT_POST_RESPONSE=f"other/{number}")
        waits = reservation_comments(number)
        assert len(waits) == 1, f"GitHub should have accepted one waiting POST for #{number}: {waits}"
        wait = waits[0]
        assert logs("lost-comment-response") == losses_before + [["other", number, wait["id"]]]
        assert wait["user"] == dict(type="User", login=OWNER["login"])
        assert "リポジトリの予約待ち" in wait["body"] and f"Issue #{blocker} の初回実装予約" in wait["body"]
        if parent is not None:
            assert f"親 Issue #{parent}（autopilot）" in wait["body"]

        # schedule starts a fresh process; the accepted comment is still on GitHub.
        schedule(OTHER)
        assert reservation_comments(number) == waits, f"fresh poll changed the accepted wait for #{number}"
        assert logs("queued") == queued_before and starts() == starts_before, "waiting must not dispatch a worker or Pi"
        return wait

    def assert_wait_cleared(number, wait):
        comments = reservation_comments(number)
        assert len(comments) == 1, f"expected one reservation comment for #{number}, got {comments}"
        assert (comments[0]["id"], comments[0]["user"]) == (wait["id"], wait["user"])
        assert "待機を終了" in comments[0]["body"] and "リポジトリの予約待ち" not in comments[0]["body"], comments

    run("detect-pr", REPO, status=2, stdin="not JSON\n")

    # A separate, fail-closed investigation preflight must not dispatch or
    # reserve an implementation slot, even for an approved autopilot child.
    original = model(REPO)
    def investigation_issues(data):
        child = issue(REPO, 201, 250, labels=["agent:investigate"])
        conflict = issue(REPO, 205, labels=["agent:investigate", "agent:ready"])
        wrong_owner = issue(REPO, 206, labels=["agent:investigate"], author=dict(__typename="User", login="other"))
        pending = issue(REPO, 207, labels=["agent:investigate"])
        pending["blockedBy"] = conn([issue(REPO, 80)])
        parent = issue(REPO, 250, labels=["agent:autopilot"])
        parent.update(body="## Issue-dev autopilot\n```issue-dev\n- #201: repo-only\n```", subIssues=conn([child]))
        data["issues"].update({str(i["number"]): i for i in [child, conflict, wrong_owner, pending, parent]})
    edit(investigation_issues)

    def investigation_comments(number):
        path = root / f"comments-widget-{number}"
        return [c for c in read(path) if c["body"].endswith(INVESTIGATION_MARKER)] if path.exists() else []

    run("schedule-investigations", "yDog-1/not-allowlisted", status=2)
    run("schedule-investigations", REPO, status=1, WRONG_INVESTIGATION_REPO="1")
    run("schedule-investigations", REPO, status=1, INCOMPLETE_INVESTIGATION_QUEUE="1")
    run("verify-autopilot", REPO, "250", "201", status=1)
    run("detect", "issue", REPO, "205")
    run("run", "issue", REPO, "205")
    assert not logs("status")
    run("schedule-investigations", REPO, status=1, LOSE_INVESTIGATION_RESPONSE="1")
    blocked, = investigation_comments(201)
    assert "sandbox-unavailable" in blocked["body"] and "完了" not in blocked["body"]
    run("schedule-investigations", REPO)
    assert investigation_comments(201) == [blocked]
    conflict, = investigation_comments(205)
    assert "label-conflict" in conflict["body"] and not investigation_comments(206)
    run("schedule-investigations", REPO)
    pending, = investigation_comments(207)
    assert "前提Issueの確認待ち" in pending["body"]
    edit(lambda data: data["issues"]["207"].update(blockedBy=conn([])))
    run("schedule-investigations", REPO)
    unblocked, = investigation_comments(207)
    assert unblocked["id"] == pending["id"] and "sandbox-unavailable" in unblocked["body"]
    edit(lambda data: data["issues"].update({str(n): issue(REPO, n, labels=["agent:investigate"]) for n in [208, 209]}))
    run("schedule-investigations", REPO, status=1, DROP_INVESTIGATION_POST="1")
    assert not investigation_comments(209), "a failed POST still consumes this poll's write budget"
    run("schedule-investigations", REPO)
    assert logs("dropped-investigation-post") == [208] and not investigation_comments(208)
    assert len(investigation_comments(209)) == 1, "an unresolved delivery must not hide later candidates"
    run("schedule-investigations", REPO, status=1)
    assert not investigation_comments(208)

    # With independent proof that the original POST never created a comment,
    # the operator can supply the status marker on the same Issue. Adopt its
    # ID and update it without removing the receipt or making another POST.
    receipt = state / "jobs" / REPO / "investigation-208" / "create-attempted"
    assert receipt.is_file()
    placeholder = dict(blocked, id=2008, body=f"Investigation status recovery\n\n{INVESTIGATION_MARKER}")
    write(root / "comments-widget-208", [placeholder])
    run("schedule-investigations", REPO)
    recovered, = investigation_comments(208)
    assert recovered["id"] == 2008 and recovered["body"] == blocked["body"] and receipt.is_file()
    status_updates = logs("status")
    run("schedule-investigations", REPO)
    assert logs("status") == status_updates

    if os.environ.get("IDD_NATIVE_RECEIPTS") != "1":
        # Disable exactly after creation of the local receipt and before POST.
        # The fixture injects this only into its controller's shell environment.
        edit(lambda data: data["issues"].update({"210": issue(REPO, 210, labels=["agent:investigate"])}))
        run("schedule-investigations", REPO, **{
            "BASH_FUNC_touch%%": '() { command touch "$@" && command rm "$XDG_STATE_HOME/issue-dev/enabled"; }'
        })
        cancelled_receipt = receipt.parent.with_name("investigation-210") / receipt.name
        assert not (state / "enabled").exists(), "the cancellation hook must run"
        assert not cancelled_receipt.exists() and not investigation_comments(210)
        assert logs("status") == status_updates
        (state / "enabled").touch()
        run("schedule-investigations", REPO)
        assert len(investigation_comments(210)) == 1 and cancelled_receipt.is_file()

    else:
        # Native receipt cancellation is covered by the Go regression test.
        edit(lambda data: data["issues"].update({"210": issue(REPO, 210, labels=["agent:investigate"])}))
        run("schedule-investigations", REPO)
        cancelled_receipt = receipt.parent.with_name("investigation-210") / receipt.name
        assert len(investigation_comments(210)) == 1 and cancelled_receipt.is_file()

    # A prefix of unchanged requests cannot monopolize the scan, even in a
    # fresh controller process. A different repo uses its own scan position.
    edit(lambda data: data.update(issues={str(n): issue(REPO, n, labels=["agent:investigate"])
                                         for n in range(400, 411)}))
    for n in range(400, 410):
        write(root / f"comments-widget-{n}", [dict(blocked, id=3000 + n)])
    run("schedule-investigations", REPO)
    assert not investigation_comments(410)
    assert (state / "jobs" / REPO / "investigations/cursor").read_text().strip() == "407"
    other_original = model(OTHER)
    edit(lambda data: data["issues"].update({"410": issue(OTHER, 410, labels=["agent:investigate"])}), repo=OTHER)
    run("schedule-investigations", OTHER)
    assert len(read(root / "comments-other-410")) == 1
    write(model_file(OTHER), other_original)
    run("schedule-investigations", REPO)
    assert len(investigation_comments(410)) == 1
    assert not starts() and not logs("queued") and not (state / "worktrees").exists()
    assert not list((state / "jobs").rglob("*.event")) and model(REPO)["prs"] == original["prs"]
    write(model_file(REPO), original)
    # The existing implementation scenarios below continue with the same
    # state directories, including the investigation status receipts.

    # Exercise the literal copyable Markdown example, including formatting
    # inserted by the documentation formatter, through the normal scheduler.
    docs = Path(os.environ.get("AUTOPILOT_DOC", Path(__file__).resolve().parents[1] / "docs/issue-dev.md"))
    example = docs.read_text().split("````markdown\n", 1)[1].split("````", 1)[0]
    original = model(REPO)
    documented_parent = issue(REPO, 50, labels=["agent:autopilot"])
    documented_children = [issue(REPO, n, 50) for n in [100, 101, 102]]
    documented_parent.update(body=example, subIssues=conn(documented_children))
    write(model_file(REPO), dict(issues={str(i["number"]): i for i in [documented_parent, *documented_children]}, prs=[]))
    schedule(QUEUE_ONLY="1")
    approved = logs("queued")[-1]
    assert approved[4] == "101" and approved[-1] == "50"

    # A third party adds a lower-numbered real child, without changing the
    # author's identity. Neither fresh selection nor a queued job may proceed.
    outsider = dict(__typename="User", login="outside-editor")
    outside_edit = dict(id="edit-outsider", editedAt="2026-01-02T01:00:00Z", deletedAt=None, editor=outsider)
    owner_edit = dict(id="edit-owner", editedAt="2026-01-02T02:00:00Z", deletedAt=None, editor=OWNER)
    expanded = example.replace("- #101: repo-only", "- #100: repo-only\n- #101: repo-only")
    edit(lambda d: d["issues"]["50"].update(body=expanded, editor=outsider, lastEditedAt=outside_edit["editedAt"],
                                            includesCreatedEdit=True, userContentEdits=edit_history([outside_edit])))
    before = logs("queued")
    run(*approved[1:])
    schedule()
    assert starts() == [] and logs("queued") == before
    # An unrelated owner edit does not make the third-party change trusted.
    edit(lambda d: d["issues"]["50"].update(editor=OWNER, lastEditedAt=owner_edit["editedAt"],
                                            userContentEdits=edit_history([owner_edit, outside_edit])))
    schedule()
    assert starts() == [] and logs("queued") == before
    edit(lambda d: d["issues"]["50"].pop("userContentEdits"))
    schedule(status=1)
    assert starts() == [] and logs("queued") == before
    # A GitHub-verified owner-only history can authorize an edited list.
    edit(lambda d: d["issues"]["50"].update(userContentEdits=edit_history([owner_edit])))
    schedule(QUEUE_ONLY="1")
    assert logs("queued")[-1][4] == "100"
    write(model_file(REPO), original)

    # A pre-existing draft with no local journal/closing link still occupies the slot.
    change_pr(REPO, 60, "OPEN", linked=False)
    schedule()
    assert starts() == []
    edit(lambda d: d.update(prs=[pr for pr in d["prs"] if pr["number"] != 160]))

    # Incomplete inventories can't authorize starts.
    edit(lambda d: d.update(incomplete_prs=True))
    schedule(status=1)
    edit(lambda d: d.update(incomplete_prs=False))
    edit(lambda d: d["issues"]["50"]["subIssues"]["pageInfo"].update(hasNextPage=True))
    schedule(status=1)
    edit(lambda d: d["issues"]["50"]["subIssues"]["pageInfo"].update(hasNextPage=False))
    assert starts() == []

    # An autopilot parent is never a manual initial candidate, even when
    # agent:ready was also applied. Its approved child is still selectable.
    edit(lambda d: d["issues"]["50"].update(labels=conn([label("agent:autopilot"), label("agent:ready")])))
    run("run", "issue", REPO, "50")
    assert starts() == [], "agent:ready must not launch an autopilot parent"
    schedule(QUEUE_ONLY="1")
    queued_child = logs("queued")[-1]
    assert queued_child[4] == "1" and queued_child[-1] == "50"
    edit(lambda d: d["issues"]["50"].update(labels=conn([label("agent:autopilot")])))

    # If the selected child becomes a parent, neither the queued child nor a
    # grandchild named in the original parent's approval can start.
    original = model(REPO)
    nested = model(REPO)
    issues = nested["issues"]
    issues["7"]["parent"]["id"] = issues["1"]["id"]
    issues["7"]["parent"]["number"] = 1
    issues["1"]["subIssues"] = conn([issues["7"]])
    issues["51"]["labels"] = conn([])
    write(model_file(REPO), nested)
    run(*queued_child[1:])
    before = logs("queued")
    schedule()
    assert starts() == [] and logs("queued") == before
    assert not list((state / "jobs").rglob("*.event"))
    write(model_file(REPO), original)

    # Authorization or dependencies can change after the worker has its slot
    # and prepared a checkout. Neither invalidation consumes an attempt.
    schedule(CHECKOUT_RACE="parent")
    assert starts() == [] and not list((state / "jobs").rglob("*.event"))
    edit(lambda d: d["issues"]["50"].update(labels=conn([label("agent:autopilot")])))
    git("-C", root / "ghq/github.com" / REPO, "worktree", "remove", state / "worktrees" / REPO / "issue-1")
    schedule(CHECKOUT_RACE="dependencies")
    assert starts() == [] and not list((state / "jobs").rglob("*.event"))
    edit(lambda d: d["issues"]["1"].update(blockedBy=conn([])))

    # Two already-queued dispatches contend. Hold the first Pi, attempt a
    # concurrent scheduler and a manually ready worker, then kill it hard.
    schedule(QUEUE_ONLY="1")
    schedule(QUEUE_ONLY="1")
    first, second = logs("queued")[-2:]
    assert first == second and first[0] == str(package)
    with sp.Popen(first, text=True, stdout=sp.PIPE, stderr=sp.STDOUT,
                  env=os.environ | {"HOLD_PI": "1"}, start_new_session=True) as worker:
        pi_group, pidfds = None, []
        try:
            # Wait for one explicit Pi handshake, not for any remote state.
            assert select.select([worker.stdout], [], [], 15)[0]
            for line in worker.stdout:
                if line.startswith("MOCK PI STARTED "):
                    pi_group, pi_pid = map(int, line.split()[-2:])
                    pidfds = [os.pidfd_open(pid) for pid in (pi_pid, pi_group)]
                    break
            else:
                raise AssertionError("first worker exited before Pi started")
            edit(lambda d: d["issues"]["60"].update(labels=conn([label("agent:ready")])))
            schedule()
            run(*second[1:])
            run("run", "issue", REPO, "60")
            schedule(OTHER)
            assert starts() == [(REPO, 1), (OTHER, 1)]
        finally:
            os.killpg(worker.pid, signal.SIGKILL)
            # GNU timeout puts Pi in a separate group, which still holds the
            # repository lock after the controller dies. End both explicitly.
            if pi_group is not None:
                os.killpg(pi_group, signal.SIGKILL)
            for fd in pidfds:
                assert select.select([fd], [], [], 5)[0]
                os.close(fd)
    reconcile()
    schedule()
    assert starts() == [(REPO, 1), (OTHER, 1)]
    assert "結果を記録せず終了" in read(root / "comments-widget-1")[0]["body"]
    assert "autopilot parent #50" in logs("starts")[0][2]
    edit(lambda d: d["issues"]["60"].update(labels=conn([])))

    # GitHub evidence recovers an interrupted worker. A draft/open PR and
    # then a merged PR with an OPEN Issue each keep both parents serialized.
    change_pr(REPO, 1, "OPEN")
    reconcile()
    before = logs("status")
    reconcile()
    assert logs("status") == before
    schedule()
    change_pr(REPO, 1, "MERGED")
    reconcile()
    schedule()
    assert starts() == [(REPO, 1), (OTHER, 1)]
    change_pr(REPO, 1, "MERGED", close=True, linked=False)
    reconcile()
    schedule()
    assert starts() == [(REPO, 1), (OTHER, 1)]
    change_pr(REPO, 1, "MERGED", close=True)
    reconcile()
    schedule()
    schedule()
    assert starts() == [(REPO, 1), (OTHER, 1), (REPO, 2)]

    # Closing without merging is not progress. It needs the same trusted retry
    # as manual work, and a revoked parent cannot authorize that retry.
    change_pr(REPO, 2, "CLOSED")
    reconcile()
    schedule()
    assert "マージされずに終了" in read(root / "comments-widget-2")[0]["body"]
    edit(lambda d: d["issues"]["50"].update(labels=conn([])))
    run("retry-issue", REPO, "2", status=1)
    edit(lambda d: d["issues"]["50"].update(labels=conn([label("agent:autopilot")])))
    run("retry-issue", REPO, "2")
    schedule(status=1, FAIL_FETCH="1")
    reconcile()
    # The old closed PR #102 must not consume the remaining retry budget.
    receipt = journal(REPO, 2).read_text().split()
    assert receipt[:3] == ["1", "started", "exited"] and receipt[-1] == "explicit"
    assert json.loads(receipt[-2]) == ["102@2026-01-01T00:00:00Z"]
    # Even the same PR number is a new closure if it was reopened and closed again.
    schedule(status=1, RECLOSE_PR_AT="2026-01-02T00:00:00Z")
    reconcile()
    assert journal(REPO, 2).read_text().split()[1:3] == ["blocked", "pr-closed"]
    schedule()
    assert starts() == [(REPO, 1), (OTHER, 1), (REPO, 2), (REPO, 2)]
    run("retry-issue", REPO, "2")
    schedule()
    assert starts() == [(REPO, 1), (OTHER, 1), (REPO, 2), (REPO, 2), (REPO, 2)]
    change_pr(REPO, 2, "MERGED", close=True)
    reconcile()
    schedule()
    assert starts()[-1] == (REPO, 5)
    assert not any(number in {3, 4, 6, 7, 50, 51, 60} for _, number in starts())
    change_pr(OTHER, 1, "MERGED", close=True)
    edit(lambda d: d["issues"]["60"].update(labels=conn([label("agent:ready")])), OTHER)
    reconcile(OTHER)
    # A journal-less ready Issue can already have an old closed PR. Capture
    # it before fetch and keep the remaining budget after a transient failure.
    change_pr(OTHER, 60, "CLOSED")
    assert not journal(OTHER, 60).exists()
    schedule(OTHER, status=1, FAIL_FETCH="1")
    reconcile(OTHER)
    receipt = journal(OTHER, 60).read_text().split()
    assert receipt[:3] == ["1", "started", "exited"] and receipt[-1] == "ordinary"
    assert json.loads(receipt[-2]) == ["160@2026-01-01T00:00:00Z"]

    # The baseline itself is not permission to pass a separate reservation.
    edit(lambda d: d["issues"].update({"61": issue(OTHER, 61)}), OTHER)
    journal(OTHER, 61).parent.mkdir(parents=True)
    journal(OTHER, 61).write_text(f"1 blocked no-associated-pr {61:032x} - 0\n")
    before = starts()
    schedule(OTHER)
    run("run", "issue", OTHER, "60")
    assert starts() == before and journal(OTHER, 60).read_text().split() == receipt
    change_pr(OTHER, 61, "MERGED", close=True)
    reconcile(OTHER)
    schedule(OTHER)
    assert starts()[-1] == (OTHER, 60) and "autopilot parent" not in logs("starts")[-1][2]
    assert journal(OTHER, 60).read_text().split()[0] == "2"
    change_pr(OTHER, 60, "MERGED", close=True)
    reconcile(OTHER)

    # The old per-Issue scheduler could leave two blocked journals. Neither
    # authorization nor the ability to advance can be inferred from age.
    for n in [62, 63]:
        edit(lambda d: d["issues"].update({str(n): issue(OTHER, n, labels=["agent:ready"])}), OTHER)
        journal(OTHER, n).parent.mkdir(parents=True)
        journal(OTHER, n).write_text(f"1 blocked no-associated-pr {n:032x} - 0\n")
    legacy = journal(OTHER, 63).read_text()
    before = starts()
    schedule(OTHER)
    assert starts() == before
    journal(OTHER, 63).write_text(legacy.replace("no-associated-pr", "github-unavailable"))
    run("retry-issue", OTHER, "62", status=1)
    journal(OTHER, 63).write_text(legacy)
    run("retry-issue", OTHER, "62")
    run("retry-issue", OTHER, "63", status=1)
    schedule(OTHER)
    schedule(OTHER)
    assert starts() == before + [(OTHER, 62)] and journal(OTHER, 63).read_text() == legacy
    change_pr(OTHER, 62, "MERGED", close=True)
    reconcile(OTHER)
    assert journal(OTHER, 63).read_text().split()[1:4] == legacy.split()[1:4]
    schedule(OTHER)
    assert starts() == before + [(OTHER, 62)]
    run("retry-issue", OTHER, "63")
    schedule(OTHER)
    assert starts() == before + [(OTHER, 62), (OTHER, 63)]
    # Reuse an old layout without resetting or adopting another worktree.
    change_pr(OTHER, 63, "MERGED", close=True)
    reconcile(OTHER)
    edit(lambda d: d["issues"].update({"64": issue(OTHER, 64, labels=["agent:ready"])}), OTHER)
    change_pr(OTHER, 64, "OPEN")  # a linked, unmerged Draft
    record = journal(OTHER, 64)
    record.parent.mkdir()
    legacy = f"2 blocked no-associated-pr {64:032x} - 0\n"
    record.write_text(legacy)
    (record.parent / "owned").touch()
    tree = state / "worktrees" / OTHER / "issue-64"
    git("-C", root / "ghq/github.com" / OTHER, "worktree", "add", "-b", "issue-dev/issue-64", tree, "main")
    dirty = tree / "local-edit"
    dirty.write_text("staged work\n")
    git("-C", tree, "add", dirty)
    dirty.write_text("more local work\n")
    git_state = sp.check_output(["git", "-C", tree, "status", "--porcelain"])
    assert git_state == b"AM local-edit\n"
    session_dir = state / "sessions" / OTHER / "issue-64"
    session_dir.mkdir(parents=True)
    session_id = "yDog-1-other-issue-64"
    history = session_dir / f"2026-01-01T00-00-00-000Z_{session_id}.jsonl"
    history.write_text(json.dumps(dict(type="session", id=session_id)) + "\n")
    history_before = history.read_bytes()
    before = starts()
    schedule(OTHER)
    run("retry-issue", OTHER, "64", status=1)
    assert starts() == before and record.read_text() == legacy
    change_pr(OTHER, 64, "CLOSED")
    schedule(OTHER)
    assert starts() == before and record.read_text() == legacy

    with (state / "jobs" / OTHER / "initial.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        schedule(OTHER)
        run("retry-issue", OTHER, "64", status=1)
        assert starts() == before and record.read_text() == legacy
    run("retry-issue", OTHER, "64")
    assert starts() == before and record.read_text().split()[:2] == ["0", "started"]
    schedule(OTHER)
    schedule(OTHER)
    assert starts() == before + [(OTHER, 64)] and record.read_text().split()[:2] == ["1", "done"]
    assert logs("sessions")[-1] == [str(session_dir), session_id, str(tree)]
    assert history.read_bytes() == history_before and dirty.read_text() == "more local work\n"
    assert sp.check_output(["git", "-C", tree, "status", "--porcelain"]) == git_state
    change_pr(OTHER, 64, "MERGED", close=True)
    reconcile(OTHER)
    edit(lambda d: d["issues"].update({"77": issue(OTHER, 77),
                                      "79": issue(OTHER, 79, labels=["agent:ready"]),
                                      "80": issue(OTHER, 80, labels=["agent:ready"])}), OTHER)
    change_pr(OTHER, 77, "CLOSED", close=True)

    def abandon_fixture(d):
        for parent in ("50", "51"):
            d["issues"][parent]["labels"] = conn([])
        d["issues"]["77"].update(stateReason="NOT_PLANNED")
        d["issues"]["79"]["blockedBy"] = conn([d["issues"]["77"]])

    edit(abandon_fixture, OTHER)
    record = journal(OTHER, 77)
    record.parent.mkdir()
    nonce = f"{77:032x}"
    stop_stamp, command_stamp = "2026-01-02T00:00:00Z", "2026-01-03T00:00:00Z"
    comment_file = root / "comments-other-77"
    stopped = dict(id=2000, body=f"Stopped\n\n<!-- issue-dev:blocked:{nonce} -->\n<!-- issue-dev:status:initial -->",
                   created_at=stop_stamp, updated_at=stop_stamp, user=dict(type="User", login="yDog-1"))
    write(comment_file, [stopped])
    record.write_text(f"2 blocked pr-closed {nonce} 2000 0\n")
    record_before = record.read_bytes()
    attempt_log = record.with_name(record.stem + "-attempt-2.log")
    attempt_log.write_bytes(b"recorded attempt output\n")
    unmerged_tree = state / "worktrees" / OTHER / "issue-77"
    git("-C", root / "ghq/github.com" / OTHER, "worktree", "add", "-b", "issue-dev/issue-77", unmerged_tree, "main")
    (unmerged_tree / "uncommitted").write_text("preserve this work\n")
    before = starts()
    wait_comment = wait_after_lost_post(80, 77)
    assert not journal(OTHER, 80).exists()
    reconcile(OTHER)
    stopped = read(comment_file)[0]
    assert "/agent abandon" in stopped["body"] and "#177" in stopped["body"]
    assert record.read_bytes() == record_before

    def abandonment_command(*, login="yDog-1", minimized=False):
        write(comment_file, [stopped, dict(id=3000, node_id="abandon-77", body="/agent abandon",
                                          created_at=command_stamp, updated_at=command_stamp,
                                          minimized=minimized, user=dict(type="User", login=login))])

    abandonment_command(login="outsider")
    reconcile(OTHER)
    schedule(OTHER)
    assert starts() == before
    abandonment_command(minimized=True)
    reconcile(OTHER)
    schedule(OTHER)
    assert starts() == before
    abandonment_command()
    edit(lambda d: d["issues"]["77"].update(stateReason="COMPLETED"), OTHER)
    reconcile(OTHER)
    schedule(OTHER)
    assert starts() == before, "the actual legacy closure reason requires an explicit Not planned close"
    edit(abandon_fixture, OTHER)
    with (record.parent / "lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        reconcile(OTHER)
        schedule(OTHER)
        assert starts() == before
    edit(lambda d: d.update(abandon_api_failure=True), OTHER)
    reconcile(OTHER, status=1)
    schedule(OTHER)
    assert starts() == before
    edit(lambda d: d.pop("abandon_api_failure"), OTHER)
    change_pr(OTHER, 77, "OPEN")
    reconcile(OTHER)
    schedule(OTHER)
    assert starts() == before and record.read_bytes() == record_before
    opened = read(root / "comments-other-80")
    assert len(opened) == 1 and opened[0]["id"] == wait_comment["id"]
    assert "Open" in opened[0]["body"] and "/agent abandon" not in opened[0]["body"]
    change_pr(OTHER, 77, "CLOSED")
    pr_dir = state / "jobs" / OTHER / "pr-177"
    pr_dir.mkdir(exist_ok=True)
    with (pr_dir / "reconcile.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        reconcile(OTHER)
        schedule(OTHER)
        assert starts() == before
    reconcile(OTHER, MOCK_ACTIVE_TERMINALS='{"terminals":[{"name":"queued-worker"}]}')
    schedule(OTHER)
    assert starts() == before
    queue = pr_dir / "repair-queued"
    queue.write_text(f"{'0' * 64} {int(time.time())}\n")
    reconcile(OTHER)
    schedule(OTHER)
    assert starts() == before
    queue.unlink()

    with sp.Popen([package, "reconcile-issues", OTHER], stdout=sp.PIPE, stderr=sp.PIPE) as concurrent:
        reconcile(OTHER)
        out, err = concurrent.communicate(timeout=25)
        assert concurrent.returncode == 0, (out, err)
    reconcile(OTHER)
    assert starts() == before, "abandonment must not launch any worker"
    terminal = read(comment_file)[0]
    assert "放棄済み" in terminal["body"] and "#177" in terminal["body"]
    write(comment_file, [terminal])
    terminal_writes = len(logs("status"))
    reconcile(OTHER)
    assert len(logs("status")) == terminal_writes, "restart must not repost the terminal notice"
    assert record.read_bytes() == record_before
    assert attempt_log.read_bytes() == b"recorded attempt output\n"
    assert (unmerged_tree / "uncommitted").read_text() == "preserve this work\n"
    run("retry-issue", OTHER, "77", status=1)

    old_bin = os.environ.get("OLD_ISSUE_DEV_BIN")
    if old_bin:
        (state / "enabled").unlink()
        proc = sp.run([old_bin, "schedule-initial", OTHER], timeout=25, capture_output=True, text=True)
        assert proc.returncode == 0, (proc.stdout, proc.stderr)
        assert record.read_bytes() == record_before and starts() == before
        (state / "enabled").touch()

    queued_before = len(logs("queued"))
    schedule(OTHER)
    schedule(OTHER)
    assert starts() == before + [(OTHER, 80)]
    assert_wait_cleared(80, wait_comment)
    dependent_journal = journal(OTHER, 79)
    assert not dependent_journal.exists(), ("abandonment cannot fulfill Blocked by", dependent_journal.read_text())
    change_pr(OTHER, 80, "MERGED", close=True)
    reconcile(OTHER)
    schedule(OTHER)
    assert starts() == before + [(OTHER, 80)]
    assert [command[3:5] for command in logs("queued")[queued_before:]] == [[OTHER, "80"]]
    assert record.read_bytes() == record_before

    # A short legacy journal can prove a returned run, but a started journal
    # or a mismatched start receipt is not a completed result.
    edit(lambda d: d["issues"].update({"85": issue(OTHER, 85),
                                      "88": issue(OTHER, 88, labels=["agent:ready"])}), OTHER)
    change_pr(OTHER, 85, "CLOSED", close=True)
    legacy_done = journal(OTHER, 85)
    legacy_done.parent.mkdir()
    receipt = legacy_done.with_name("initial-start")
    receipt.write_text(f"{legacy_done.stem} 1 -\n")
    legacy_done.write_text("1 done\n")
    reconcile(OTHER)
    assert legacy_done.read_text() == "1 done\n" and receipt.read_text() == f"{legacy_done.stem} 1 -\n"
    edit(lambda d: d["issues"]["85"].update(stateReason="NOT_PLANNED"), OTHER)
    receipt.write_text(f"{legacy_done.stem} 2 -\n")
    legacy_done.write_text("1 started\n")
    legacy_notice = root / "comments-other-85"
    reconcile(OTHER)
    assert not legacy_notice.exists() and legacy_done.read_text() == "1 started\n"
    legacy_done.write_text("1 done\n")
    reconcile(OTHER)
    assert not legacy_notice.exists() and receipt.read_text() == f"{legacy_done.stem} 2 -\n"
    receipt.write_text(f"{legacy_done.stem} 1 -\n")
    reconcile(OTHER)
    old_notice = read(legacy_notice)[0]
    assert "#185" in old_notice["body"] and "/agent abandon" in old_notice["body"]
    write(legacy_notice, [old_notice, dict(id=4000, node_id="abandon-85", body="/agent abandon",
                                          created_at=command_stamp, updated_at=command_stamp,
                                          user=dict(type="User", login="yDog-1"))])
    reconcile(OTHER)
    assert legacy_done.read_text() == "1 done\n" and receipt.read_text() == f"{legacy_done.stem} 1 -\n"
    assert starts() == before + [(OTHER, 80)]
    change_pr(OTHER, 85, "OPEN")
    schedule(OTHER)
    assert starts() == before + [(OTHER, 80)]
    change_pr(OTHER, 85, "CLOSED", closed_at="2026-01-04T00:00:00Z")
    schedule(OTHER)
    assert starts() == before + [(OTHER, 80), (OTHER, 88)]

    change_pr(OTHER, 88, "MERGED", close=True)
    reconcile(OTHER)

    # Repeat through a real parent grant, with neither child labeled agent:ready.
    blocker = issue(OTHER, 89, state="CLOSED")
    blocker["stateReason"] = "NOT_PLANNED"
    dependent = issue(OTHER, 90, 92)
    independent = issue(OTHER, 91, 92)
    parent = issue(OTHER, 92, labels=["agent:autopilot"])
    parent.update(body="## Issue-dev autopilot\n```issue-dev\n- #90: repo-only\n- #91: repo-only\n```",
                  subIssues=conn([dependent, independent]))
    dependent["blockedBy"] = conn([blocker])
    edit(lambda d: d["issues"].update({str(i["number"]): i for i in [blocker, dependent, independent, parent]}), OTHER)
    change_pr(OTHER, 89, "CLOSED")
    parent_blocker_record = journal(OTHER, 89)
    parent_blocker_record.parent.mkdir()
    parent_blocker_record.write_text(f"2 blocked pr-closed {89:032x} - 0\n")
    queued_before, before = len(logs("queued")), starts()
    child_wait = wait_after_lost_post(91, 89, parent=92)

    reconcile(OTHER)
    parent_blocker_comments = root / "comments-other-89"
    notice, = read(parent_blocker_comments)
    assert "/agent abandon" in notice["body"] and "#189" in notice["body"]
    write(parent_blocker_comments, [notice, dict(id=5000, node_id="abandon-89", body="/agent abandon",
                                               created_at=command_stamp, updated_at=command_stamp,
                                               user=dict(type="User", login=OWNER["login"]))])
    reconcile(OTHER)
    terminal, _ = read(parent_blocker_comments)
    assert "放棄済み" in terminal["body"] and "#189" in terminal["body"]
    assert len(logs("queued")) == queued_before and starts() == before, "reconcile must not launch a worker or Pi"

    schedule(OTHER)
    schedule(OTHER)
    assert starts() == before + [(OTHER, 91)], logs("starts")[len(before):]
    assert "autopilot parent #92" in logs("starts")[-1][2]
    assert_wait_cleared(91, child_wait)
    change_pr(OTHER, 91, "MERGED", close=True)
    reconcile(OTHER)
    schedule(OTHER)
    assert starts() == before + [(OTHER, 91)], "abandonment did not fulfill #90's dependency"
    assert [command[3:5] for command in logs("queued")[queued_before:]] == [[OTHER, "91"]]

    edit(lambda d: d["issues"]["77"].update(state="OPEN", stateReason="REOPENED", closedAt=None,
                                            labels=conn([label("agent:ready")])), OTHER)
    run("retry-issue", OTHER, "77", status=1)
    run("run", "issue", OTHER, "77")
    assert starts() == before + [(OTHER, 91)] and record.read_bytes() == record_before
    print("issue-dev autopilot, legacy state, and abandonment integration passed")


if __name__ == "__main__":
    if len(sys.argv) > 1:
        mock(sys.argv[1], sys.argv[2:])
    else:
        with tempfile.TemporaryDirectory() as directory:
            test(Path(directory))
