package project

import (
	"context"
	"fmt"
	"io"
	"strings"
)

type API interface {
	Board(context.Context, Config) (Board, error)
	Snapshot(context.Context, Config, Board, Tracks) ([]Issue, map[string]rawPR, error)
	Guard(context.Context, Config) error
	Add(context.Context, string, string) (string, error)
	Update(context.Context, string, string, string, map[string]string) error
}

type Observer interface {
	Tracks(Config) (Tracks, error)
	Sample()
	Issue(Issue) Evidence
	Pull(rawPR, []Issue) Evidence
}

type change struct {
	card            Card
	item            string
	status, details string
}

func plan(c Config, b Board, cards []Card) []change {
	var result []change
	for _, card := range cards {
		if !includes(c.Include, card.State) {
			continue
		}
		item, exists := b.Items[card.ID]
		if exists && item.Archived != nil && *item.Archived {
			continue
		}
		op := change{card: card, item: item.ID}
		if item.Status == nil || item.Status.OptionID != c.Options[card.State] {
			op.status = c.Options[card.State]
		}
		if c.DetailsField != "" {
			text := details(card)
			if item.Details == nil || item.Details.Text != text {
				op.details = text
			}
		}
		if op.item == "" || op.status != "" || op.details != "" {
			result = append(result, op)
		}
	}
	return result
}

func includes(in []State, s State) bool {
	for _, v := range in {
		if s == v {
			return true
		}
	}
	return false
}

func details(card Card) string {
	text := string(card.State)
	if card.Reason != "" {
		text += ": " + card.Reason
	}
	for pos, ln := range card.Links {
		if len(text)+len(ln) > 950 {
			return fmt.Sprintf("%s\n… %d more native link(s)", text, len(card.Links)-pos)
		}
		text += "\n" + ln
	}
	return text
}

// Reconcile is one bounded observation and application pass, never a dispatch
// hook. Any failed snapshot aborts before writes. A failed mutation aborts the
// batch; the next invocation starts by re-reading Project membership/fields.
func Reconcile(ctx context.Context, c Config, api API, local Observer, out io.Writer, showPlan bool) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if !c.Enabled {
		return nil
	}
	tracks, err := local.Tracks(c)
	if err != nil {
		return err
	}
	b, err := api.Board(ctx, c)
	if err != nil {
		return err
	}
	issues, source, err := api.Snapshot(ctx, c, b, tracks)
	if err != nil {
		return err
	}
	local.Sample()
	pulls := map[string]Pull{}
	for id, raw := range source {
		p := Pull{Ref: raw.Ref, Lifecycle: raw.State, Work: local.Pull(raw, issues)}
		if raw.IsDraft != nil {
			p.Draft = *raw.IsDraft
		}
		if raw.StatusCheckRollup != nil {
			switch raw.StatusCheckRollup.State {
			case "SUCCESS", "FAILURE", "ERROR", "PENDING", "EXPECTED":
				p.CI = raw.StatusCheckRollup.State
			}
		}
		if p.CI == "" && raw.State == "OPEN" {
			p.CI = "unknown"
		}
		switch raw.ReviewDecision {
		case "APPROVED", "CHANGES_REQUESTED", "REVIEW_REQUIRED":
			p.Review = raw.ReviewDecision
		default:
			if raw.State == "OPEN" {
				p.Review = "unknown"
			}
		}
		pulls[id] = p
	}
	for j := range issues {
		issues[j].Work = local.Issue(issues[j])
	}
	cards := Project(issues, pulls)
	changes := plan(c, b, cards)
	var unknown, blocked int
	for _, card := range cards {
		switch card.State {
		case Unknown:
			unknown++
		case Blocked:
			blocked++
		}
		if showPlan {
			fmt.Fprintf(out, "%s %s %s %s\n", card.Repository.NameWithOwner, kind(card.Pull), fmt.Sprintf("#%d", card.Number), details(card))
		}
	}
	fmt.Fprintf(out, "project-sync: observed %d Issues and %d PRs; %d unknown, %d blocked; %d card changes planned (dry-run=%t)\n", len(issues), len(pulls), unknown, blocked, len(changes), !c.Writes())
	if !c.Writes() || len(changes) == 0 {
		return nil
	}
	if err := api.Guard(ctx, c); err != nil {
		return err
	}
	const maxWrites = 30
	var writes int
	for j, op := range changes {
		needed := 0
		if op.item == "" {
			needed++
		}
		if op.status != "" {
			needed++
		}
		if op.details != "" {
			needed++
		}
		if writes+needed > maxWrites {
			fmt.Fprintf(out, "project-sync: mutation budget reached; %d changes deferred\n", len(changes)-j)
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if op.item == "" {
			op.item, err = api.Add(ctx, c.ID, op.card.ID)
			if err != nil {
				return err
			}
		}
		if op.status != "" {
			if err = api.Update(ctx, c.ID, op.item, c.StatusField, map[string]string{"singleSelectOptionId": op.status}); err != nil {
				return err
			}
		}
		if op.details != "" {
			if err = api.Update(ctx, c.ID, op.item, c.DetailsField, map[string]string{"text": op.details}); err != nil {
				return err
			}
		}
		writes += needed
	}
	fmt.Fprintf(out, "project-sync: %d confirmed Project mutations\n", writes)
	return nil
}

func kind(pull bool) string {
	if pull {
		return "PR"
	}
	return "Issue"
}

func SelectRepos(c Config, runtime []string) (map[string]string, error) {
	result := map[string]string{}
	for _, repo := range c.Repos {
		key := strings.ToLower(repo)
		for _, r := range runtime {
			if strings.EqualFold(r, repo) {
				result[key] = r
				break
			}
		}
		if result[key] == "" {
			return nil, fmt.Errorf("repository %s is not in the idd managed allowlist", repo)
		}
	}
	return result, nil
}
