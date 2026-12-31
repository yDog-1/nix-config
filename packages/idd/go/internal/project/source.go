package project

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"idd/internal/github"
)

var repoRefPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_.-]{1,100}$`)
var oidPattern = regexp.MustCompile(`^[a-f0-9]{40}$`)

func validRef(r Ref) bool {
	return idPattern.MatchString(r.ID) && r.Number > 0 && repoRefPattern.MatchString(r.Repository.NameWithOwner)
}

type login struct {
	Login string
	Type  string `json:"__typename"`
}
type label struct{ Name string }
type dependency struct {
	Ref
	State, StateReason string
}
type rawPR struct {
	Ref
	State, ReviewDecision, HeadRefName, HeadRefOid, BaseRefName string
	IsDraft                                                     *bool
	HeadRepository                                              *struct{ NameWithOwner string }
	Author                                                      *login
	StatusCheckRollup                                           *struct{ State string }
}

const prFields = refFields + ` state reviewDecision headRefName headRefOid baseRefName isDraft headRepository{nameWithOwner} author{login} statusCheckRollup{state}`

type rawIssue struct {
	Ref
	State, StateReason             string
	Author                         *login
	Parent                         *Ref
	Labels                         connection[label]
	SubIssues                      connection[Ref]
	BlockedBy                      connection[dependency]
	ClosedByPullRequestsReferences connection[rawPR]
}

const issueFields = refFields + ` state stateReason author{login __typename} parent{` + refFields + `} labels(first:20){` + paging + ` nodes{name}} subIssues(first:20){` + paging + ` nodes{` + refFields + `}} blockedBy(first:20){` + paging + ` nodes{` + refFields + ` state stateReason}} closedByPullRequestsReferences(first:20,includeClosedPrs:true){` + paging + ` nodes{` + prFields + `}}`

type Tracks struct{ Issues, PRs map[string][]int }

func (gh *GitHub) Snapshot(ctx context.Context, c Config, b Board, tracks Tracks) ([]Issue, map[string]rawPR, error) {
	allowed := map[string]bool{}
	rawIssues := map[string]rawIssue{}
	rawPulls := map[string]rawPR{}
	base := map[string]string{}
	byKey := map[string]string{}
	for _, repo := range c.Repos {
		allowed[strings.ToLower(repo)] = true
		owner, name, _ := strings.Cut(repo, "/")
		open, err := collect(nil, func(after any) (connection[rawIssue], error) {
			var data struct {
				Repository struct {
					NameWithOwner    string
					DefaultBranchRef *struct{ Name string }
					Issues           connection[rawIssue]
				}
			}
			err := gh.g.read(ctx, "open Issues", `query($owner:String!,$name:String!,$after:String){repository(owner:$owner,name:$name){nameWithOwner defaultBranchRef{name} issues(first:25,after:$after,states:[OPEN]){`+paging+` nodes{`+issueFields+`}}}}`, map[string]any{"owner": owner, "name": name, "after": after}, &data)
			r := data.Repository
			if err == nil && !strings.EqualFold(r.NameWithOwner, repo) {
				err = errors.New("requested managed repository could not be verified")
			}
			if r.DefaultBranchRef != nil {
				base[strings.ToLower(repo)] = r.DefaultBranchRef.Name
			}
			return r.Issues, err
		})
		if err != nil {
			return nil, nil, err
		}
		for _, i := range open {
			if !validRef(i.Ref) || !strings.EqualFold(i.Repository.NameWithOwner, repo) || i.State != "OPEN" || byKey[i.Key()] != "" {
				return nil, nil, errors.New("invalid or repeated open Issue")
			}
			rawIssues[i.ID] = i
			byKey[i.Key()] = i.ID
		}
		// Managed branch association is useful even before a closing link is
		// added. Other repository PRs are not automatically included.
		prs, err := collect(nil, func(after any) (connection[rawPR], error) {
			var data struct {
				Repository struct {
					NameWithOwner string
					PullRequests  connection[rawPR]
				}
			}
			err := gh.g.read(ctx, "open PRs", `query($owner:String!,$name:String!,$after:String){repository(owner:$owner,name:$name){nameWithOwner pullRequests(first:50,after:$after,states:[OPEN]){`+paging+` nodes{`+prFields+`}}}}`, map[string]any{"owner": owner, "name": name, "after": after}, &data)
			if err == nil && !strings.EqualFold(data.Repository.NameWithOwner, repo) {
				err = errors.New("cannot verify PR repository")
			}
			return data.Repository.PullRequests, err
		})
		if err != nil {
			return nil, nil, err
		}
		for _, p := range prs {
			if !validRef(p.Ref) || !strings.EqualFold(p.Repository.NameWithOwner, repo) || p.State != "OPEN" || rawPulls[p.ID].ID != "" {
				return nil, nil, errors.New("invalid or repeated open PR")
			}
			rawPulls[p.ID] = p
		}
	}
	// Project history is a membership hint only; it never supplies lifecycle.
	// Local journal directories are also history hints even if never projected.
	for _, i := range b.Items {
		r := i.Content.Ref
		if !allowed[strings.ToLower(r.Repository.NameWithOwner)] {
			continue
		}
		if i.Content.Type == "Issue" {
			if id := byKey[r.Key()]; id != "" && id != r.ID {
				return nil, nil, errors.New("tracked Issue ID changed")
			}
			if byKey[r.Key()] == "" {
				fresh, err := gh.issue(ctx, r.Repository.NameWithOwner, r.Number)
				if err != nil || fresh.ID != r.ID {
					return nil, nil, errors.New("tracked Issue unavailable or changed identity")
				}
				rawIssues[r.ID] = fresh
				byKey[r.Key()] = r.ID
			}
		} else if rawPulls[r.ID].ID == "" {
			fresh, err := gh.pull(ctx, r.Repository.NameWithOwner, r.Number)
			if err != nil || fresh.ID != r.ID {
				return nil, nil, errors.New("tracked PR unavailable or changed identity")
			}
			rawPulls[r.ID] = fresh
		}
	}
	pullByKey := map[string]string{}
	for _, p := range rawPulls {
		pullByKey[p.Key()] = p.ID
	}
	for _, repo := range c.Repos {
		for _, n := range tracks.Issues[repo] {
			if byKey[fmt.Sprintf("%s#%d", strings.ToLower(repo), n)] != "" {
				continue
			}
			i, err := gh.issue(ctx, repo, n)
			if err != nil {
				return nil, nil, err
			}
			rawIssues[i.ID] = i
			byKey[i.Key()] = i.ID
		}
		for _, n := range tracks.PRs[repo] {
			if _, ok := pullByKey[fmt.Sprintf("%s#%d", strings.ToLower(repo), n)]; ok {
				continue
			}
			p, err := gh.pull(ctx, repo, n)
			if err != nil {
				return nil, nil, err
			}
			rawPulls[p.ID] = p
			pullByKey[p.Key()] = p.ID
		}
	}
	for _, p := range rawPulls {
		if p.State != "OPEN" {
			continue
		}
		repo := p.Repository.NameWithOwner
		n, ok := managedBranch(p, base[strings.ToLower(repo)])
		if !ok || byKey[fmt.Sprintf("%s#%d", strings.ToLower(repo), n)] != "" {
			continue
		}
		i, err := gh.issue(ctx, repo, n)
		if err != nil {
			return nil, nil, err
		}
		rawIssues[i.ID] = i
		byKey[i.Key()] = i.ID
	}
	// Include a native parent of a selected Issue even if it is closed and
	// was never projected. One level is enough: the link itself is retained.
	for _, i := range slices.Collect(maps.Values(rawIssues)) {
		if i.Parent != nil && validRef(*i.Parent) && allowed[strings.ToLower(i.Parent.Repository.NameWithOwner)] && byKey[i.Parent.Key()] == "" {
			p, err := gh.issue(ctx, i.Parent.Repository.NameWithOwner, i.Parent.Number)
			if err != nil || p.ID != i.Parent.ID {
				return nil, nil, errors.New("native parent Issue unavailable")
			}
			rawIssues[p.ID] = p
			byKey[p.Key()] = p.ID
		}
	}
	related := map[string]rawPR{}
	issues := make([]Issue, 0, len(rawIssues))
	for _, ri := range rawIssues {
		i, prs, err := gh.expand(ctx, ri)
		if err != nil {
			return nil, nil, err
		}
		for _, p := range prs {
			if !validRef(p.Ref) {
				return nil, nil, errors.New("malformed native closing PR reference")
			}
			if !allowed[strings.ToLower(p.Repository.NameWithOwner)] {
				continue
			}
			if old, ok := rawPulls[p.ID]; ok && !samePR(old, p) {
				return nil, nil, errors.New("PR changed during enumeration; retry next reconciliation")
			}
			rawPulls[p.ID] = p
			related[p.ID] = p
			i.PRs = append(i.PRs, p.ID)
		}
		issues = append(issues, i)
	}
	index := map[string]int{}
	for j, i := range issues {
		index[i.Key()] = j
	}
	for j, i := range issues {
		if i.Parent == nil {
			continue
		}
		if pos, ok := index[i.Parent.Key()]; ok && issues[pos].ID == i.Parent.ID && issues[pos].QueueParent {
			issues[j].QueuedChild = slices.ContainsFunc(issues[pos].Children, func(r Ref) bool { return r.Key() == i.Key() && r.ID == i.ID })
		}
	}
	for id, p := range rawPulls {
		n, ok := managedBranch(p, base[strings.ToLower(p.Repository.NameWithOwner)])
		if !ok {
			continue
		}
		if j, ok := index[fmt.Sprintf("%s#%d", strings.ToLower(p.Repository.NameWithOwner), n)]; ok {
			related[id] = p
			if !slices.Contains(issues[j].PRs, id) {
				issues[j].PRs = append(issues[j].PRs, id)
			}
		}
	}
	gh.observeGrants(ctx, issues)
	return issues, related, nil
}

func (gh *GitHub) observeGrants(ctx context.Context, issues []Issue) {
	type observed struct {
		grant github.ParentGrant
		err   error
	}
	byParent := map[string]observed{}
	for j := range issues {
		i := &issues[j]
		if !i.Open || !i.QueuedChild || !i.queueLeaf || i.Approved || len(i.PRs) != 0 || !strings.EqualFold(i.Parent.Repository.NameWithOwner, i.Repository.NameWithOwner) {
			continue
		}
		g, seen := byParent[i.Parent.ID]
		if !seen {
			g.grant, g.err = gh.parentGrant(ctx, *i.Parent)
			byParent[i.Parent.ID] = g
		}
		i.QueueGrantUnknown = g.err != nil
		i.QueueApproved = !i.QueueGrantUnknown && slices.Contains(g.grant.Children, github.IssueIdentity{ID: i.ID, Number: github.Number(i.Number)})
	}
}

func managedBranch(p rawPR, branch string) (int, bool) {
	owner, _, _ := strings.Cut(p.Repository.NameWithOwner, "/")
	suffix, ok := strings.CutPrefix(p.HeadRefName, "issue-dev/issue-")
	n, err := strconv.Atoi(suffix)
	return n, ok && err == nil && n > 0 && int64(n) <= 2147483647 && strconv.Itoa(n) == suffix && p.Author != nil &&
		strings.EqualFold(p.Author.Login, owner) && branch != "" && p.BaseRefName == branch &&
		(p.HeadRepository != nil && strings.EqualFold(p.HeadRepository.NameWithOwner, p.Repository.NameWithOwner) || p.HeadRepository == nil && p.State != "OPEN")
}

func samePR(a, b rawPR) bool {
	return a.Key() == b.Key() && a.State == b.State && a.HeadRefOid == b.HeadRefOid && a.BaseRefName == b.BaseRefName && a.HeadRefName == b.HeadRefName
}

func (gh *GitHub) issue(ctx context.Context, repo string, n int) (rawIssue, error) {
	var data struct{ Repository struct{ Issue rawIssue } }
	err := gh.lookup(ctx, repo, n, "issue", issueFields, &data)
	i := data.Repository.Issue
	if err == nil && (!validRef(i.Ref) || i.Number != n || !strings.EqualFold(i.Repository.NameWithOwner, repo)) {
		err = errors.New("tracked Issue missing or inaccessible")
	}
	return i, err
}
func (gh *GitHub) pull(ctx context.Context, repo string, n int) (rawPR, error) {
	var data struct{ Repository struct{ PullRequest rawPR } }
	err := gh.lookup(ctx, repo, n, "pullRequest", prFields, &data)
	p := data.Repository.PullRequest
	if err == nil && (!validRef(p.Ref) || p.Number != n || !strings.EqualFold(p.Repository.NameWithOwner, repo)) {
		err = errors.New("tracked PR missing or inaccessible")
	}
	return p, err
}
func (gh *GitHub) lookup(ctx context.Context, repo string, n int, field, fields string, dst any) error {
	owner, name, _ := strings.Cut(repo, "/")
	return gh.g.read(ctx, "tracked "+field, `query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){`+field+`(number:$number){`+fields+`}}}`, map[string]any{"owner": owner, "name": name, "number": n}, dst)
}

func restOf[T any](ctx context.Context, gh *GitHub, id, field, extra, fields string, first connection[T]) ([]T, error) {
	return collect(&first, func(after any) (connection[T], error) {
		var data struct {
			Node struct{ Values connection[T] }
		}
		err := gh.g.read(ctx, "Issue "+field, `query($id:ID!,$after:String){node(id:$id){... on Issue{values:`+field+`(first:50,after:$after`+extra+`){`+paging+` nodes{`+fields+`}}}}}`, map[string]any{"id": id, "after": after}, &data)
		return data.Node.Values, err
	})
}

func (gh *GitHub) expand(ctx context.Context, r rawIssue) (Issue, []rawPR, error) {
	i := Issue{Ref: r.Ref, Open: r.State == "OPEN", CloseReason: r.StateReason, Parent: r.Parent}
	if (r.State != "OPEN" && r.State != "CLOSED") || r.Parent != nil && !validRef(*r.Parent) {
		return i, nil, errors.New("Issue state or parent relationship is incomplete")
	}
	labels, err := restOf(ctx, gh, r.ID, "labels", "", "name", r.Labels)
	if err != nil {
		return i, nil, err
	}
	i.Children, err = restOf(ctx, gh, r.ID, "subIssues", "", refFields, r.SubIssues)
	if err != nil {
		return i, nil, err
	}
	deps, err := restOf(ctx, gh, r.ID, "blockedBy", "", refFields+` state stateReason`, r.BlockedBy)
	if err != nil {
		return i, nil, err
	}
	prs, err := restOf(ctx, gh, r.ID, "closedByPullRequestsReferences", ",includeClosedPrs:true", prFields, r.ClosedByPullRequestsReferences)
	if err != nil {
		return i, nil, err
	}
	for _, ch := range i.Children {
		if !validRef(ch) {
			return i, nil, errors.New("incomplete native child relationship")
		}
	}
	for _, dep := range deps {
		if !validRef(dep.Ref) || (dep.State != "OPEN" && dep.State != "CLOSED") {
			return i, nil, errors.New("incomplete native dependency relationship")
		}
		i.Dependencies = append(i.Dependencies, dep.Ref)
		if dep.State == "CLOSED" && dep.StateReason == "COMPLETED" {
			i.CompletedDependencies = append(i.CompletedDependencies, dep.Ref)
		} else {
			i.UnresolvedDependency = true
		}
	}
	if r.Author != nil && r.Author.Type == "User" && strings.EqualFold(r.Author.Login, "yDog-1") {
		var ready, auto, investigate bool
		for _, l := range labels {
			switch l.Name {
			case "agent:ready":
				ready = true
			case "agent:autopilot":
				auto = true
			case "agent:investigate":
				investigate = true
			}
		}
		i.Approved = ready && !auto && !investigate
		i.QueueParent = i.Open && auto && !investigate
		i.queueLeaf = len(i.Children) == 0 && !auto && !investigate
		i.Investigation = investigate && !ready && !auto
		if investigate && (ready || auto) {
			i.Work = Evidence{Blocked, "conflicting owner requests"}
		}
	}
	return i, prs, nil
}
