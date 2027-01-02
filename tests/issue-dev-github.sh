#!/usr/bin/env bash
set -euo pipefail

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
runtime_dir=${SNAPSHOT_CONFIG:-$root/packages/idd/runtime}
repo=yDog-1/widget
source "$runtime_dir/github.sh"

gh() {
  if [[ -v post_calls ]]; then
    ((post_calls += 1))
    [[ $# == 6 && $1 == api && $2 == --method && $3 == POST &&
       $4 == repos/yDog-1/widget/issues/42/comments && $5 == -f && $6 == "body=$body" ]] || return 2
    printf 'private comment response\n'
    printf 'private diagnostic\n' >&2
    return "$post_status"
  fi
  if [[ $# == 4 && $1 == api && $2 == --paginate && $3 == --slurp &&
        $4 == repos/yDog-1/widget/issues/42/comments ]]; then
    printf '%s\n' "$fixture"
    if ((list_status)); then printf 'private diagnostic\n' >&2; fi
    return "$list_status"
  fi
  [[ $1 == api && $2 == graphql && $3 == -F && $4 == query=@* ]] || return 2
  [[ -s ${4#query=@} ]] || return 2
  printf '%s\n' "$fixture"
}

assert_pr() {
  local scenario=$1 output candidate
  output=$(pr_snapshot 87 "${check_policy:-null}") || { printf 'FAIL [%s]: snapshot failed\n' "$scenario" >&2; exit 1; }
  jq -e ".number == 87 and ($2)" <<< "$output" >/dev/null || {
    printf 'FAIL [%s]: %s\n' "$scenario" "$output" >&2
    exit 1
  }
  candidate=$(jq -c '.data.repository.pullRequest' <<< "$fixture" | pr_candidate_snapshot "${check_policy:-null}") || {
    printf 'FAIL [%s]: raw candidate snapshot failed\n' "$scenario" >&2
    exit 1
  }
  jq -e --argjson fresh "$output" '. == $fresh' <<< "$candidate" >/dev/null || {
    printf 'FAIL [%s]: candidate %s differs from fresh snapshot %s\n' "$scenario" "$candidate" "$output" >&2
    exit 1
  }
}

pr=$(jq -n '
  def conn($nodes): {pageInfo:{hasNextPage:false},nodes:$nodes};
  def owner: {__typename:"User",login:"yDog-1"};
  ("a" * 40) as $head |
  {data:{repository:{defaultBranchRef:{name:"main"},pullRequest:{
    number:87,repository:{nameWithOwner:"yDog-1/widget",defaultBranchRef:{name:"main",target:{oid:("b" * 40)}}},
    author:owner,state:"OPEN",isDraft:false,headRefOid:$head,
    headRefName:"issue-dev/issue-42",baseRefName:"main",baseRefOid:("b" * 40),
    headRepository:{nameWithOwner:"yDog-1/widget"},mergeable:"MERGEABLE",mergeStateStatus:"CLEAN",reviewDecision:null,
    labels:conn([]), closingIssuesReferences:conn([{number:42,state:"OPEN",author:owner,repository:{nameWithOwner:"yDog-1/widget"}}]),
    commits:{nodes:[{commit:{oid:$head,committedDate:"2026-01-01T00:00:00Z",statusCheckRollup:{
      state:"SUCCESS",contexts:conn([{__typename:"CheckRun",status:"COMPLETED",conclusion:"SUCCESS"}])}}}]},
    comments:conn([]), reviewThreads:conn([])
  }}}}')

fixture=$pr
assert_pr 'managed PR ready' '.trusted and .issue == 42 and .linkedIssue == 42 and .issueState == "OPEN" and .mergeReady and .repair == null and .review != null and
  .repairEvidence == {failedChecks:[],passedChecks:[]}'
original_review=$(pr_snapshot 87 | jq -r .review)

workflow_pr=$(jq '.data.repository.pullRequest |= (
  {number,headRefOid,repository} as $pr |
  .commits.nodes[0].commit.statusCheckRollup.contexts.nodes[0] |= (.name = "build" | .checkSuite = {
    app:{databaseId:15368,slug:"github-actions"}, workflowRun:{event:"pull_request",workflow:{id:"W_ci"}},
    matchingPullRequests:{pageInfo:{hasNextPage:false},nodes:[$pr]}
  })
)' <<< "$pr")
fixture=$workflow_pr
assert_pr 'required check retains exact workflow, mode and PR association' '.reviewChecks == [
  {workflow:"W_ci",mode:"pull_request",job:"build",outcome:"success",prMatched:true}]'
fixture=$(jq '.data.repository.pullRequest.commits.nodes[0].commit.statusCheckRollup.contexts.nodes[0].checkSuite.workflowRun.event = "workflow_dispatch"' <<< "$workflow_pr")
assert_pr 'success from the same workflow/job in another mode is not PR evidence' '.reviewChecks == [
  {workflow:"W_ci",mode:"workflow_dispatch",job:"build",outcome:"success",prMatched:false}]'
fixture=$(jq '.data.repository.pullRequest.commits.nodes[0].commit.statusCheckRollup.contexts.nodes[0].checkSuite.matchingPullRequests.pageInfo.hasNextPage = true' <<< "$workflow_pr")
assert_pr 'partially listed associations are not proof' '.reviewChecks[0].prMatched == false'
fixture=$(jq '.data.repository.pullRequest.commits.nodes[0].commit.statusCheckRollup.contexts.nodes[0].checkSuite.matchingPullRequests.nodes[0].repository.nameWithOwner = "other/widget"' <<< "$workflow_pr")
assert_pr 'an unrelated PR is not proof' '.reviewChecks[0].prMatched == false'

mixed_policy='{"Reason":"","Rules":[
  {"Class":"required","Workflow":"W_ci","Mode":"pull_request","Job":"build"},
  {"Class":"required","Workflow":"W_ci","Mode":"pull_request","Job":"tests"},
  {"Class":"supplemental","Workflow":"W_ci","Mode":"push","Job":"build"},
  {"Class":"release","Workflow":"W_release","Mode":"workflow_dispatch","Job":"build"}]}'
mixed=$(jq '.data.repository.pullRequest |= (
  .id = "PR_fixture" | .repository.id = "R_fixture" | .createdAt = "2026-01-01T00:00:00Z"
  | {id,number,headRefOid,headRefName,repository} as $pr
  | def job($workflow; $mode; $name; $outcome):
      {__typename:"CheckRun",id:([$workflow,$mode,$name] | join("_")),name:$name,status:"COMPLETED",conclusion:$outcome,checkSuite:{
        app:{id:"A_actions",databaseId:15368,slug:"github-actions"},repository:$pr.repository,
        commit:{oid:$pr.headRefOid},branch:{name:$pr.headRefName},
        workflowRun:{id:($workflow + "_" + $mode),runAttempt:1,createdAt:"2026-01-01T00:01:00Z",event:$mode,workflow:{id:$workflow}},
        matchingPullRequests:{totalCount:1,pageInfo:{hasNextPage:false},nodes:[$pr]}}};
    .commits.nodes[0].commit.statusCheckRollup |= (.state = "FAILURE" | .contexts.totalCount = 4 | .contexts.nodes = [
      job("W_ci";"pull_request";"build";"SUCCESS"), job("W_ci";"pull_request";"tests";"SUCCESS"),
      job("W_ci";"push";"build";"FAILURE"), job("W_release";"workflow_dispatch";"build";"FAILURE")]))' <<< "$pr")
fixture=$mixed
check_policy='{"Reason":"policy-missing"}'
assert_pr 'no local policy: legacy aggregate gate' '.review == null and .repair != null and .ordinaryCI.blockers == ["policy-missing"]'
check_policy='{"Reason":"policy-invalid"}'
assert_pr 'invalid policy does not relax ordinary CI' '.review == null and .repair != null and .ordinaryCI.blockers == ["policy-invalid"]'
check_policy=$mixed_policy
assert_pr 'same display name across modes and workflows; merge and release remain blocked' '
  .review != null and .repair == null and (.mergeReady | not) and .ordinaryCI ==
  {blockers:[],release:"not-passing",supplemental:["failure"]} and .repairEvidence ==
  {failedChecks:[],passedChecks:(["build","tests" | ["RequiredActionsJob","W_ci","pull_request",.] | tojson])}'
ordinary_review=$(pr_snapshot 87 "$check_policy" | jq -r .review)
mutate_mixed() {
  fixture=$(jq ".data.repository.pullRequest.commits.nodes[0].commit.statusCheckRollup |= ($1)" <<< "$mixed")
}
mutate_mixed 'del(.contexts.nodes[3]) | .contexts.totalCount -= 1 | .contexts.nodes[2].conclusion = "SUCCESS" | .state = "SUCCESS"'
assert_pr 'passing rehearsal is not missing release evidence' '.review != null and .repair == null and .ordinaryCI.release == "not-passing"'
mutate_mixed '.contexts.nodes[0].conclusion = "FAILURE"'
assert_pr 'required terminal failure requests repair' '.review == null and .repair != null and
  .ordinaryCI.blockers == ["required-check-failure"] and .repairEvidence.failedChecks == [(["RequiredActionsJob","W_ci","pull_request","build"] | tojson)]'
mutate_mixed 'del(.contexts.nodes[0]) | .contexts.totalCount -= 1 | .contexts.nodes |= map(.conclusion="SUCCESS") | .state="SUCCESS"'
assert_pr 'green rollup cannot stand in for missing required job' '.review == null and .repair == null and (.mergeReady | not)
  and .ordinaryCI.blockers == ["required-check-missing"]'
mutate_mixed '.contexts.nodes[0].conclusion = "SKIPPED"'
assert_pr 'skipped required job never passes' '.review == null and .repair == null and .ordinaryCI.blockers == ["required-check-neutral"]'
mutate_mixed '.contexts.nodes[0] |= (.status="QUEUED" | .conclusion=null)'
assert_pr 'queued required job never passes' '.review == null and .repair == null and .ordinaryCI.blockers == ["required-check-pending"]'
mutate_mixed '.contexts.nodes[2].checkSuite.workflowRun.event = "Pull_Request"'
assert_pr 'unknown event is not supplemental' '.review == null and .repair != null and .ordinaryCI.blockers == ["unclassified-check"]'
mutate_mixed '.contexts.nodes[2].checkSuite.app.databaseId = 100'
assert_pr 'unknown provider is not supplemental' '.review == null and .repair != null and .ordinaryCI.blockers == ["unknown-provider"]'
mutate_mixed '.contexts.nodes[0].checkSuite.commit.oid = ("b" * 40)'
assert_pr 'required suite must belong to exact head' '.review == null and (.ordinaryCI.blockers | index("run-association-unverified")) != null'
mutate_mixed '.contexts.nodes[0].checkSuite.repository.id = "R_other"'
assert_pr 'required suite must belong to exact repository' '.review == null and (.ordinaryCI.blockers | index("run-association-unverified")) != null'
for change in '.id="PR_other"' '.number += 1' '.headRefOid=("c"*40)' '.repository.id="R_other"'; do
  mutate_mixed ".contexts.nodes[0].checkSuite.matchingPullRequests.nodes[0] |= ($change)"
  assert_pr "wrong PR association: $change" '.review == null and (.ordinaryCI.blockers | index("pr-association-unverified")) != null'
done
mutate_mixed '.contexts.nodes[0].checkSuite.matchingPullRequests.totalCount = 2'
assert_pr 'partial PR association' '.review == null and (.ordinaryCI.blockers | index("pr-association-unverified")) != null'
mutate_mixed '.contexts.nodes[0].checkSuite.workflowRun.createdAt = "2025-12-01T00:00:00Z"'
assert_pr 'run that predates PR is stale' '.review == null and (.ordinaryCI.blockers | index("pr-association-unverified")) != null'
mutate_mixed '.contexts.nodes += [.contexts.nodes[0] | .id="old-job"] | .contexts.totalCount += 1'
assert_pr 'duplicate exact job identity is ambiguous' '.review == null and (.ordinaryCI.blockers | index("duplicate-check")) != null'
mutate_mixed '.contexts.nodes[0].checkSuite.workflowRun.id += "_other_run"'
assert_pr 'cannot assemble required jobs across workflow runs' '.review == null and .ordinaryCI.blockers == ["ambiguous-required-run"]'
# Only the first job was replaced; both now report the same current runAttempt.
mutate_mixed '.contexts.nodes[0].id += "_rerun" | .contexts.nodes[:2] |= map(.checkSuite.workflowRun.runAttempt = 2)'
assert_pr 'partial rerun with plausible green jobs has no attempt membership proof' '.review == null and .repair == null and
  .ordinaryCI.blockers == ["required-rerun-attempt-unverified"] and .repairEvidence.passedChecks == []'
fixture=$(jq '.data.repository.pullRequest.commits.nodes[0].commit.statusCheckRollup.contexts.nodes[1].conclusion = "FAILURE"' <<< "$fixture")
assert_pr 'unverified earlier-attempt failure cannot spend repair budget' '.review == null and .repair == null and .repairEvidence.failedChecks == []'
mutate_mixed '.contexts.nodes[3] |= (.conclusion = "SUCCESS" | .checkSuite.workflowRun.runAttempt = 2)'
assert_pr 'release rerun is not passing evidence and does not block ordinary review' '.review != null and .repair == null and
  .ordinaryCI.release == "rerun-attempt-unverified"'
mutate_mixed '.contexts.nodes[:2] |= map(.id += "_fresh" | .checkSuite.workflowRun.id += "_fresh")'
assert_pr 'a fresh complete first attempt on the same HEAD can pass' '.review != null and .repair == null'
[[ $(pr_snapshot 87 "$check_policy" | jq -r .review) == "$ordinary_review" ]]
for change in '.contexts.pageInfo.hasNextPage = true' '.contexts.totalCount += 1' 'del(.contexts.totalCount)'; do
  mutate_mixed "$change"
  assert_pr "incomplete CI inventory: $change" '.review == null and .repair == null and .ordinaryCI.blockers == ["inventory-incomplete"]'
done
unset check_policy

fixture=$(jq '.data.repository.pullRequest.headRepository.nameWithOwner = "elsewhere/widget" |
  .data.repository.pullRequest.labels.nodes = [{name:"agent:review"}]' <<< "$pr")
assert_pr 'fork cannot opt into trusted review' '(.trusted | not) and .review == null and (.mergeReady | not) and (has("repairEvidence") | not)'
fixture=$(jq '.data.repository.pullRequest.state = "CLOSED"' <<< "$pr")
pr_snapshot 87 | jq -e 'has("repairEvidence") | not' >/dev/null
fixture=$(jq '.data.repository.pullRequest.closingIssuesReferences.nodes[0].state = "CLOSED"' <<< "$pr")
assert_pr 'closed linked issue blocks merge' '.issueState == "CLOSED" and (.mergeReady | not)'
fixture=$(jq '.data.repository.pullRequest |= (.headRefName = "manual-branch" | .labels.nodes = [{name:"agent:review"}])' <<< "$pr")
assert_pr 'opt-in PR has context but no managed issue' '.trusted and .linkedIssue == 42 and .issue == null'
fixture=$(jq '.data.repository.pullRequest.closingIssuesReferences.nodes |= (. + [.[0] | .number = 43])' <<< "$fixture")
assert_pr 'opt-in PR with ambiguous closing references has no issue context' '.trusted and .linkedIssue == null and .issue == null'

feedback=$(jq '.data.repository.pullRequest.reviewThreads.nodes = [{id:"t",isResolved:false,comments:{
  pageInfo:{hasNextPage:false},nodes:[{id:"c",body:"<!-- issue-dev:review -->\nHandle empty input",createdAt:"2026-01-02T00:00:00Z",
  lastEditedAt:null,isMinimized:false,state:"SUBMITTED",author:{__typename:"User",login:"yDog-1"},replyTo:null}]
}}]' <<< "$pr")
fixture=$feedback
assert_pr 'unanswered feedback' '.repair != null and (.mergeReady | not)'
[[ $(pr_snapshot 87 | jq -r .review) == "$original_review" ]]

answered=$(jq '.data.repository.pullRequest |= (
  .headRefOid = ("c" * 40) | .commits.nodes[0].commit |= (.oid = ("c" * 40) | .committedDate = "2026-01-03T00:00:00Z") |
  .reviewThreads.nodes[0].comments.nodes |= (. + [.[0] | .id="reply" | .createdAt="2026-01-04T00:00:00Z" |
    .replyTo={id:"c"} | .body="<!-- issue-dev:implementation --> Fixed on the new head"])
)' <<< "$feedback")
fixture=$answered
assert_pr 'answered feedback needs re-review, not a second repair' '.repair == null and .review != null and (.mergeReady | not)'

answered_review=$(pr_snapshot 87 | jq -c .review)
fixture=$(jq '.data.repository.pullRequest.reviewThreads.nodes[0] |=
  (.isResolved = true | .resolvedBy = {__typename:"User",login:"YDOG-1"})' <<< "$answered")
assert_pr 'same-account closure permits merge but earns no repair progress' '.mergeReady and .repair == null and
  .repairEvidence == {failedChecks:[],passedChecks:[]}'
[[ $(pr_snapshot 87 | jq -c .review) == "$answered_review" ]]
snapshot_with_resolver=$(pr_snapshot 87)
fixture=$(jq 'del(.data.repository.pullRequest.reviewThreads.nodes[0].resolvedBy)' <<< "$fixture")
[[ $(pr_snapshot 87) == "$snapshot_with_resolver" ]]
fixture=$(jq '.data.repository.pullRequest.reviewThreads.nodes[0].isResolved = false' <<< "$fixture")
assert_pr 'reopened finding blocks merge' '(.mergeReady | not)'

fixture=$(jq '.data.repository.pullRequest.reviewThreads.nodes[0].comments.nodes[1].author.login = "someone-else"' <<< "$answered")
assert_pr 'untrusted reply cannot retire trusted feedback' '.repair != null'
fixture=$(jq '.data.repository.pullRequest.reviewThreads.nodes[0].comments.nodes |= (. + [.[0] | .id="later" |
  .replyTo={id:"c"} | .createdAt="2026-01-05T00:00:00Z" | .body="Please also handle whitespace"])' <<< "$answered")
assert_pr 'new feedback after reply can request repair' '.repair != null'

fixture=$(jq '.data.repository.pullRequest.commits.nodes[0].commit.statusCheckRollup = null' <<< "$feedback")
assert_pr 'comment-only repair with no CI' '.repair != null and .review == null and (.mergeReady | not) and
  .repairEvidence.failedChecks == [] and .repairEvidence.passedChecks == []'
fixture=$(jq '.data.repository.pullRequest.mergeStateStatus = "BEHIND"' <<< "$pr")
assert_pr 'required base update needs repair' '.repair != null and .review == null and (.mergeReady | not)'
original_repair=$(pr_snapshot 87 | jq -r .repair)
fixture=$(jq '.data.repository.pullRequest.repository.defaultBranchRef.target.oid = ("d" * 40)' <<< "$fixture")
assert_pr 'base repair uses current tip' '.prBaseOid == ("b" * 40) and .baseOid == ("d" * 40) and .repair != null'
[[ $(pr_snapshot 87 | jq -r .repair) != "$original_repair" ]]
fixture=$(jq '.data.repository.pullRequest.baseRefOid = ("d" * 40) | .data.repository.pullRequest.mergeStateStatus = "CLEAN"' <<< "$pr")
assert_pr 'stale PR base cannot authorize merge' '(.mergeReady | not) and .baseOid == ("b" * 40)'
fixture=$(jq '.data.repository.pullRequest.baseRefName = "other"' <<< "$pr")
assert_pr 'default tip cannot stand in for another branch' '(.trusted | not) and .baseOid == null and .repair == null and .review == null'
fixture=$(jq '.data.repository.pullRequest.isDraft = true' <<< "$feedback")
assert_pr 'draft feedback is not an implicit repair request' '.repair == null and .review == null and (.mergeReady | not)'
fixture=$(jq '.data.repository.pullRequest |= (.isDraft = true | .comments.nodes = [
  {id:"fix",body:"/agent fix",createdAt:"2026-01-03T00:00:00Z",lastEditedAt:null,isMinimized:false,
   author:{__typename:"User",login:"yDog-1"}}])' <<< "$pr")
assert_pr 'draft can opt into repair' '.repair != null and .review == null and (.mergeReady | not)'

fixture=$(jq '.data.repository.pullRequest.commits.nodes[0].commit.statusCheckRollup |=
  (.state="FAILURE" | .contexts.nodes[0].conclusion="FAILURE")' <<< "$pr")
assert_pr 'terminal CI failure' '.repair != null and .review == null and (.mergeReady | not)'
first_failure=$(pr_snapshot 87 | jq -r .repair)
fixture=$(jq '.data.repository.pullRequest.commits.nodes[0].commit.statusCheckRollup.contexts.nodes[0].id = "rerun"' <<< "$fixture")
[[ $(pr_snapshot 87 | jq -r .repair) == "$first_failure" ]]
fixture=$(jq '.data.repository.pullRequest.isDraft = true' <<< "$fixture")
assert_pr 'draft failing CI is not an implicit repair request' '.repair == null and .review == null and (.mergeReady | not)'

fixture=$(jq '.data.repository.pullRequest.commits.nodes[0].commit.statusCheckRollup |= (
  def run($app; $name; $conclusion): {__typename:"CheckRun",name:$name,status:"COMPLETED",conclusion:$conclusion,checkSuite:{app:{id:$app}}};
  def ctx($actor; $name; $state): {__typename:"StatusContext",context:$name,state:$state,creator:{id:$actor}};
  .state="FAILURE" | .contexts.nodes = [
    run("app-a"; "lint"; "FAILURE"), run("app-b"; "lint"; "SUCCESS"), run("app-a"; "old-name"; "FAILURE"),
    run("app-a"; "duplicate"; "FAILURE"), run("app-a"; "duplicate"; "FAILURE"),
    run("app-a"; "overlap"; "SUCCESS"), (run("app-a"; "overlap"; null) | .status="QUEUED"),
    run("app-a"; "neutral"; "NEUTRAL"), run("app-a"; "cancelled"; "CANCELLED"),
    run("app-a"; "unknown-provider"; "SUCCESS"), run(null; "unknown-provider"; "FAILURE"),
    ctx("actor"; "legacy"; "FAILURE"), ctx("actor"; "errored"; "ERROR"), ctx(null; "no-creator"; "SUCCESS")])' <<< "$pr")
assert_pr 'only identified, unambiguous App check failures and successes' '.repairEvidence == {
  failedChecks: ([["CheckRun","app-a","lint"],["CheckRun","app-a","old-name"]] | map(tojson)),
  passedChecks: ([["CheckRun","app-b","lint"]] | map(tojson))}'
fixture=$(jq '.data.repository.pullRequest.commits.nodes[0].commit.statusCheckRollup |= (
  .state="SUCCESS" | .contexts.nodes |= map(select(.checkSuite.app.id == "app-a" and (.name == "lint" or .name == "old-name")) |
    .id=("rerun-" + .name) | .conclusion="SUCCESS" | if .name == "old-name" then .name="renamed" else . end))' <<< "$fixture")
assert_pr 'a rerun can pass under the same identity, a renamed check cannot' '.repairEvidence.failedChecks == [] and
  .repairEvidence.passedChecks == ([["CheckRun","app-a","lint"],["CheckRun","app-a","renamed"]] | map(tojson)) and .repair == null'

fixture=$(jq '.data.repository.pullRequest.commits.nodes[0].commit.statusCheckRollup |= (
  .state="FAILURE" | .contexts.nodes=[{__typename:"StatusContext",context:"legacy",state:"FAILURE",creator:{id:"owner"}}])' <<< "$pr")
assert_pr 'commit status failure requests repair but earns no evidence' '.repair != null and .review == null and (.mergeReady | not) and
  .repairEvidence == {failedChecks:[],passedChecks:[]}'
fixture=$(jq '.data.repository.pullRequest.commits.nodes[0].commit.statusCheckRollup |=
  (.state="SUCCESS" | .contexts.nodes[0].state="SUCCESS")' <<< "$fixture")
assert_pr 'commit status success permits merge but earns no evidence' '.repair == null and .review != null and .mergeReady and
  .repairEvidence == {failedChecks:[],passedChecks:[]}'

fixture=$(jq '.data.repository.pullRequest.commits.nodes[0].commit.statusCheckRollup |=
  (.state="FAILURE" | .contexts.nodes=[])' <<< "$pr")
assert_pr 'aggregate red without check observations is not evidence' '.repairEvidence.failedChecks == [] and .repairEvidence.passedChecks == []'

assert_unavailable() {
  local output
  if output=$(pr_snapshot 87 2>&1) || [[ -n $output ]]; then
    printf 'FAIL: expected a silent snapshot failure\n' >&2
    exit 1
  fi
}
fixture=$(jq '.data.repository.pullRequest.reviewThreads.pageInfo.hasNextPage = true' <<< "$pr")
assert_unavailable
fixture=$(jq '.data.repository.pullRequest.commits.nodes[0].commit.statusCheckRollup.contexts.pageInfo.hasNextPage = true' <<< "$pr")
assert_unavailable
fixture=$(jq '.errors = [{message:"private API error"}]' <<< "$pr")
assert_unavailable
for mutation in 'del(.repository)' 'del(.repository.defaultBranchRef)' 'del(.repository.defaultBranchRef.target)' \
  '.repository.defaultBranchRef.target.oid = "bad"' '.repository.nameWithOwner = "elsewhere/widget"' 'del(.number)'; do
  fixture=$(jq ".data.repository.pullRequest |= ($mutation)" <<< "$pr")
  assert_unavailable
done

node=$(jq -c '.data.repository.pullRequest' <<< "$pr")
assert_bad_candidate() {
  local scenario=$1 output
  if output=$(pr_candidate_snapshot <<< "$2" 2>/dev/null) || [[ -n $output ]]; then
    printf 'FAIL [%s]: expected candidate rejection, got <%s>\n' "$scenario" "$output" >&2
    exit 1
  fi
}
assert_bad_candidate 'invalid JSON' '{'
assert_bad_candidate 'two nodes' "$node"$'\n'"$node"
assert_bad_candidate 'response envelope instead of a node' "$pr"
for mutation in 'del(.number)' '.number = "87"' '.number = 1.5' '.number = 0' '.number = -1' \
  '.number = 10000000000' '.state = "MERGED"' '.state = "CLOSED"' \
  'del(.repository)' 'del(.repository.defaultBranchRef)' 'del(.repository.defaultBranchRef.target)' \
  '.repository.defaultBranchRef.target.oid = "bad"' '.repository.nameWithOwner = "elsewhere/widget"' \
  '.reviewThreads.pageInfo.hasNextPage = true'; do
  assert_bad_candidate "$mutation" "$(jq -c "$mutation" <<< "$node")"
done
for number in 1 9999999999; do
  jq -c --argjson number "$number" '.number = $number' <<< "$node" | pr_candidate_snapshot |
    jq -e --argjson number "$number" '.number == $number' >/dev/null || {
      printf 'FAIL: rejected valid candidate number %s\n' "$number" >&2
      exit 1
    }
done

fixture=$(jq -n '
  def conn($nodes): {totalCount:($nodes | length),pageInfo:{hasNextPage:false},nodes:$nodes};
  {data:{repository:{nameWithOwner:"yDog-1/widget",defaultBranchRef:{name:"main"},
    issue:{id:"i42",number:42,state:"OPEN",stateReason:null,parent:null,subIssues:{totalCount:0},author:{__typename:"User",login:"ydog-1"},
    labels:conn([{name:"agent:ready"}]),closedByPullRequestsReferences:conn([{number:87,state:"OPEN",repository:{nameWithOwner:"yDog-1/widget"}}])},
    branchPRs:conn([{number:87,state:"MERGED",headRefName:"issue-dev/issue-42",baseRefName:"main",
      headRepository:{nameWithOwner:"yDog-1/widget"},author:{__typename:"User",login:"ydog-1"}}])}}}')
issue_snapshot 42 | jq -e '.eligible and .hasPR and .base == "main"' >/dev/null
[[ $(merged_pr_for_issue 42) == 87 && -z $(merged_pr_for_issue 43) ]]
merged=$fixture
fixture=$(jq '.data.repository.branchPRs |= (.nodes = [] | .totalCount = 0)' <<< "$fixture")
issue_snapshot 42 | jq -e '.hasPR' >/dev/null
fixture=$(jq '.data.repository.issue.closedByPullRequestsReferences.nodes[0].state = "CLOSED"' <<< "$fixture")
issue_snapshot 42 | jq -e '.hasPR | not' >/dev/null
merged=$(jq '.data.repository.issue |= (.state = "CLOSED" | .stateReason = "COMPLETED" |
  .closedByPullRequestsReferences.nodes[0].state = "MERGED")' <<< "$merged")
fixture=$merged
issue_snapshot 42 | jq -e '.implementation == "complete" and (.eligible | not)' >/dev/null
for mutation in '.issue.stateReason = "NOT_PLANNED"' '.issue.closedByPullRequestsReferences.nodes[0].number = 88' \
  '.issue.closedByPullRequestsReferences.nodes[0].repository.nameWithOwner = "other/widget"'; do
  fixture=$(jq ".data.repository |= ($mutation)" <<< "$merged")
  issue_snapshot 42 | jq -e '.implementation == "merged"' >/dev/null
done
fixture=$(jq '.data.repository.branchPRs.nodes[0].baseRefName = "not-main"' <<< "$merged")
issue_snapshot 42 | jq -e '.implementation == "none"' >/dev/null

parent_fixture=$(jq -n '
  def conn($nodes): {totalCount:($nodes | length),pageInfo:{hasNextPage:false},nodes:$nodes};
  def author: {__typename:"User",login:"yDog-1"};
  def child($n): {id:"id\($n)",number:$n,state:"OPEN",author:author,repository:{nameWithOwner:"yDog-1/widget"}};
  {data:{repository:{nameWithOwner:"yDog-1/widget",issue:{id:"p",number:50,state:"OPEN",author:author,
    body:"## Issue-dev autopilot\n```issue-dev\n- #4: repo-only\n- #3: repo-only\n- #2: repo-only\n- #1: repo-only\n```",
    editor:null,lastEditedAt:null,includesCreatedEdit:false,
    userContentEdits:(conn([]) | .pageInfo.hasPreviousPage = false),
    labels:conn([{name:"agent:autopilot"}]),subIssues:conn([child(4), child(1),
      (child(2) | .repository.nameWithOwner = "yDog-1/another"),
      (child(3) | .author.login = "another"), child(5)])}}}}')
fixture=$parent_fixture
_issue_dev_snapshot autopilot-parent 50 | jq -e '[.children[].number] == [1,4]' >/dev/null
for mutation in '.state = "CLOSED"' '.author.__typename = "Bot"' '.labels.nodes[0].name = "agent:ready"' \
  '.body |= "quoted text\n" + .' '.body |= sub("#4";"#1")' '.body |= sub("repo-only";"real-device")'; do
  fixture=$(jq ".data.repository.issue |= ($mutation)" <<< "$parent_fixture")
  _issue_dev_snapshot autopilot-parent 50 | jq -e '.children == []' >/dev/null
done
for mutation in '.subIssues.pageInfo.hasNextPage = true' '.subIssues.totalCount += 1' '.number = 52' \
  '.userContentEdits.pageInfo.hasNextPage = true' '.userContentEdits.totalCount += 1' 'del(.editor)'; do
  fixture=$(jq ".data.repository.issue |= ($mutation)" <<< "$parent_fixture")
  if _issue_dev_snapshot autopilot-parent 50; then
    printf 'FAIL: incomplete parent snapshot accepted: %s\n' "$mutation" >&2
    exit 1
  fi
done

empty=$(jq -cn '{data:{repository:{issue:{number:42,repository:{nameWithOwner:"yDog-1/widget"},
  blockedBy:{nodes:[],totalCount:0,pageInfo:{hasNextPage:false,endCursor:null}}}}}}')
fixture=$empty
issue_dependencies 42 | jq -e '.ready and .complete and .links == []' >/dev/null
fixture=$(jq '.data.repository.issue |= (.parent = {state:"OPEN"} | .subIssues = {nodes:[{state:"OPEN"}]})' <<< "$empty")
issue_dependencies 42 | jq -e '.ready and .complete' >/dev/null
for mutation in 'del(.blockedBy)' 'del(.blockedBy.nodes)' '.blockedBy.nodes = null' \
  '.blockedBy.totalCount = 1' 'del(.blockedBy.totalCount)' 'del(.blockedBy.pageInfo.hasNextPage)' \
  'del(.blockedBy.pageInfo.endCursor)' '.blockedBy.nodes = [null]'; do
  fixture=$(jq ".data.repository.issue |= ($mutation)" <<< "$empty")
  issue_dependencies 42 | jq -e '.ready == false and .complete == false' >/dev/null
done
complete=$(jq '.data.repository.issue.blockedBy |= (.totalCount = 1 | .pageInfo.endCursor="end" | .nodes =
  [{id:"issue-a",number:42,repository:{id:"repo-a",nameWithOwner:"other/repo"},
    url:"https://github.com/other/repo/issues/42",state:"CLOSED",stateReason:"COMPLETED"}])' <<< "$empty")
fixture=$complete
issue_dependencies 42 | jq -e '.ready and .complete and .links == []' >/dev/null
for reason in NOT_PLANNED DUPLICATE; do
  fixture=$(jq --arg reason "$reason" '.data.repository.issue.blockedBy.nodes[0].stateReason = $reason' <<< "$complete")
  issue_dependencies 42 | jq -e '(.ready | not) and .complete and (.links | length == 1)' >/dev/null
done
for mutation in 'del(.nodes[0].repository.id)' 'del(.nodes[0].stateReason)' 'del(.nodes[0].state)' \
  '.nodes[0].url = "https://elsewhere.example"' '.nodes += [.nodes[0]] | .totalCount = 2'; do
  fixture=$(jq ".data.repository.issue.blockedBy |= ($mutation)" <<< "$complete")
  issue_dependencies 42 | jq -e '.ready == false and .complete == false' >/dev/null
done
for mutation in '.errors = [{message:"not authorized"}]' '.data.repository.issue = null' \
  '.data.repository.issue.number = 41' '.data.repository.issue.repository.nameWithOwner = "other/repo"'; do
  fixture=$(jq "$mutation" <<< "$complete")
  if output=$(issue_dependencies 42 2>&1) || [[ -n $output ]]; then
    printf 'FAIL: dependency response not rejected: %s\n' "$mutation" >&2
    exit 1
  fi
done

pages=$(jq -n '[
  [{id:267875,created_at:"2026-01-02T03:04:05Z",updated_at:"2026-01-02T03:04:05Z",
    body:"first\ncomment",author_association:"OWNER",user:{type:"User",login:"yDog-1",id:123}}],
  [{id:267876,created_at:"2026-01-02T03:04:06Z",updated_at:"2026-01-02T03:04:06Z",body:"",user:null},
   {id:267877,created_at:"2026-01-02T03:04:07Z",updated_at:"2026-01-02T03:04:08Z",
    body:"edited bot comment",user:{type:"Bot",login:"widget[bot]"}}]
]')
list_status=0
fixture=$pages
output=$(issue_comments 42) || { printf 'FAIL: valid comment pages rejected\n' >&2; exit 1; }
[[ $output == "$(jq -c '.[0] + .[1]' <<< "$pages")" ]]
fixture='[[]]'
[[ $(issue_comments 42) == '[]' ]]

assert_comments_unavailable() {
  local output
  if output=$(issue_comments 42 2>&1) || [[ -n $output ]]; then
    printf 'FAIL [%s]: expected silent issue comments failure, got <%s>\n' "$1" "$output" >&2
    exit 1
  fi
}
for fixture in '' '[]' '[[{' '[[]] [[]]' '{"message":"private API error"}' '[[],null]'; do
  assert_comments_unavailable "invalid pages: $fixture"
done
for mutation in '. = null' 'del(.id)' '.id = 0' '.id = -1' '.id = 1.5' '.id = "267877"' '.id = 267875' \
  '.created_at = null' '.created_at = "yesterday"' '.created_at = "2026-02-30T03:04:07Z"' \
  'del(.updated_at)' '.updated_at = 42' '.updated_at = "yesterday"' '.updated_at = "2026-02-30T03:04:08Z"' \
  'del(.body)' '.body = 42' 'del(.user)' '.user = "widget[bot]"' '.user = {}' \
  '.user.type = null' '.user.login = 42'; do
  fixture=$(jq ".[1][1] |= ($mutation)" <<< "$pages")
  assert_comments_unavailable "$mutation"
done
fixture=$pages
list_status=23
assert_comments_unavailable 'failed request after receiving valid pages'

body=$'@comment.txt\nwith spaces, = signs, and trailing newlines\n\n'
for post_status in 0 23; do
  actual_status=0
  output=$(
    post_calls=0 status=0
    post_issue_comment 42 "$body" 2>&1 || status=$?
    [[ $post_calls == 1 ]] || exit 99
    exit "$status"
  ) || actual_status=$?
  if [[ $actual_status != "$post_status" || -n $output ]]; then
    printf 'FAIL: expected one silent POST returning %s, got %s and <%s>\n' "$post_status" "$actual_status" "$output" >&2
    exit 1
  fi
done

printf 'issue-dev GitHub snapshots and comments passed\n'
