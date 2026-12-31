package project

import (
	"fmt"
	"slices"
	"strings"
)

type Ref struct {
	ID         string
	Number     int
	Repository struct{ NameWithOwner string }
}

func (r Ref) Key() string {
	return strings.ToLower(r.Repository.NameWithOwner) + "#" + fmt.Sprint(r.Number)
}
func (r Ref) URL(pull bool) string {
	kind := "issues"
	if pull {
		kind = "pull"
	}
	return fmt.Sprintf("https://github.com/%s/%s/%d", r.Repository.NameWithOwner, kind, r.Number)
}

// Observations contain semantic facts only. In particular a requested job,
// a remote running notice, and a live worker are three different observations.
type Evidence struct {
	State  State
	Reason string
}
type Issue struct {
	Ref
	Open, Approved, Investigation    bool
	QueueParent, QueuedChild         bool
	QueueApproved, QueueGrantUnknown bool
	queueLeaf                        bool
	CloseReason                      string
	Parent                           *Ref
	Children, Dependencies           []Ref
	CompletedDependencies            []Ref
	UnresolvedDependency             bool
	PRs                              []string
	Work                             Evidence
}
type Pull struct {
	Ref
	Lifecycle  string
	Review, CI string
	Draft      bool
	Work       Evidence
}
type Card struct {
	Ref
	Pull   bool
	State  State
	Reason string
	Links  []string
}

func pullState(p Pull) Evidence {
	switch p.Lifecycle {
	case "MERGED":
		return Evidence{Completed, "PR merged"}
	case "CLOSED":
		return Evidence{Abandoned, "PR closed without merge"}
	case "OPEN":
		switch p.Work.State {
		case Repairing, Blocked, Unknown:
			return p.Work
		}
		var notes []string
		if p.Draft {
			notes = append(notes, "draft")
		}
		if p.CI != "" {
			notes = append(notes, "CI: "+p.CI)
		}
		if p.Review != "" {
			notes = append(notes, "review: "+p.Review)
		}
		return Evidence{ReviewPending, strings.Join(notes, "; ")}
	default:
		return Evidence{Unknown, "PR lifecycle unavailable"}
	}
}

func issueState(i Issue, pulls map[string]Pull) Evidence {
	if !i.Open {
		switch i.CloseReason {
		case "COMPLETED":
			return Evidence{Completed, "Issue closed as completed"}
		case "NOT_PLANNED", "DUPLICATE":
			return Evidence{Abandoned, "Issue closed without completion"}
		default:
			return Evidence{Unknown, "Issue closure reason unavailable"}
		}
	}
	switch i.Work.State {
	case Implementing, Investigating, Blocked, Unknown:
		return i.Work
	}
	var open, merged, closed int
	var current Pull
	for _, id := range i.PRs {
		p, ok := pulls[id]
		if !ok {
			return Evidence{Unknown, "linked PR unavailable"}
		}
		switch p.Lifecycle {
		case "OPEN":
			open++
			current = p
		case "MERGED":
			merged++
		case "CLOSED":
			closed++
		default:
			return Evidence{Unknown, "linked PR lifecycle unavailable"}
		}
	}
	switch {
	case open > 1:
		return Evidence{Unknown, "multiple open linked PRs"}
	case open == 1:
		return pullState(current)
	case merged > 0:
		return Evidence{Waiting, "linked PR merged; Issue still open"}
	case i.Work.State == Waiting:
		return i.Work
	case closed > 0:
		return Evidence{Waiting, "linked PR closed without merge; Issue still open"}
	case i.UnresolvedDependency:
		return Evidence{Waiting, "unfinished prerequisite"}
	case i.Approved:
		return Evidence{Waiting, "approved; no verified active worker"}
	case i.QueueApproved:
		return Evidence{Waiting, "verified owner parent grant; no verified active worker"}
	case i.QueueGrantUnknown:
		return Evidence{Unknown, "owner parent grant could not be verified"}
	case i.Investigation:
		return Evidence{Waiting, "investigation requested; no verified active worker"}
	case i.QueueParent:
		return Evidence{Waiting, "owner's queue parent; not a runnable child"}
	case i.QueuedChild:
		return Evidence{Backlog, "queued under an owner parent; no verified grant"}
	default:
		return Evidence{Backlog, "not approved for execution"}
	}
}

func Project(issues []Issue, pulls map[string]Pull) []Card {
	cards := make([]Card, 0, len(issues)+len(pulls))
	backlinks := map[string][]string{}
	for _, i := range issues {
		status := issueState(i, pulls)
		c := Card{Ref: i.Ref, State: status.State, Reason: status.Reason}
		if i.Parent != nil {
			c.Links = append(c.Links, "Parent: "+i.Parent.URL(false))
		}
		for _, ch := range i.Children {
			c.Links = append(c.Links, "Child: "+ch.URL(false))
		}
		for _, dep := range i.Dependencies {
			c.Links = append(c.Links, "Blocked by: "+dep.URL(false))
		}
		for _, id := range i.PRs {
			if p, ok := pulls[id]; ok {
				c.Links = append(c.Links, "PR: "+p.URL(true))
				backlinks[id] = append(backlinks[id], "Issue: "+i.URL(false))
			}
		}
		slices.Sort(c.Links)
		cards = append(cards, c)
	}
	for id, p := range pulls {
		status := pullState(p)
		slices.Sort(backlinks[id])
		cards = append(cards, Card{Ref: p.Ref, Pull: true, State: status.State, Reason: status.Reason, Links: backlinks[id]})
	}
	slices.SortFunc(cards, func(a, b Card) int { return strings.Compare(a.ID, b.ID) })
	return cards
}
