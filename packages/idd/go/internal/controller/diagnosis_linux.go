package controller

import (
	"errors"
	"os"
	"slices"
	"strings"

	"idd/internal/generation"
	"idd/internal/journal"
	"idd/internal/statedir"
)

type diagnosisEntry struct {
	stamp statedir.Stamp
	raw   string
}

type diagnosisLocal struct {
	stamps                        map[string]diagnosisEntry
	readError, conflict, changed  bool
	schema, generation, operator  DiagnosisValue
	event, eventInvalid           bool
	initial                       journal.Initial
	diagnostic                    *initialDiagnostic
	pending, inventory            bool
	normalMarker, abandonedMarker bool
}

func (l *diagnosisLocal) trackDir(path string, d *statedir.Observation, contents bool) {
	stamp, err := d.Stamp()
	if err != nil {
		l.readError = true
		return
	}
	if !contents {
		// Ancestors are identity checks, not inventories of unrelated jobs.
		stamp = statedir.Stamp{Device: stamp.Device, Inode: stamp.Inode, Mode: stamp.Mode, UID: stamp.UID}
	}
	l.stamps[path+"/"] = diagnosisEntry{stamp: stamp}
}

func (l *diagnosisLocal) child(d *statedir.Observation, path, name string, contents bool) *statedir.Observation {
	child, err := d.Child(name)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			l.readError = true
		}
		return nil
	}
	l.trackDir(path, child, contents)
	return child
}

type diagnosisDir struct {
	l    *diagnosisLocal
	d    *statedir.Observation
	path string
}

func (d diagnosisDir) ReadReceipt(name string, limit int64) (string, error) {
	value, stamp, err := d.d.Entry(name, limit)
	if err == nil {
		d.l.stamps[d.path+"/"+name] = diagnosisEntry{stamp, value}
	} else if !errors.Is(err, os.ErrNotExist) {
		d.l.readError = true
	}
	return value, err
}

func (d diagnosisDir) present(name string) bool {
	_, err := d.ReadReceipt(name, 0)
	return err == nil
}

// verifyInventory brackets enumeration and entry inspection with the stamp
// captured when this exact directory was opened. A disappearing journal must
// not be interpreted as a complete inventory just because it wasn't listed.
func (d diagnosisDir) verifyInventory() {
	after, err := d.d.Stamp()
	if err != nil {
		d.l.readError = true
	} else if d.l.stamps[d.path+"/"].stamp != after {
		d.l.changed = true
	}
}

func (e Engine) observeDiagnosis(t DiagnosisTarget, root string, ev DiagnosisEvidence) diagnosisLocal {
	l := diagnosisLocal{stamps: map[string]diagnosisEntry{}, schema: DiagnosisMissing, generation: DiagnosisUnknown, operator: DiagnosisUnknown}
	state, err := statedir.Observe(e.State)
	if err != nil {
		l.readError = !errors.Is(err, os.ErrNotExist)
		return l
	}
	defer state.Close()
	l.trackDir("", state, false)
	if (diagnosisDir{&l, state, ""}).present("enabled") {
		l.operator = DiagnosisEnabled
	} else if !l.readError {
		l.operator = DiagnosisDisabled
	}
	g := l.child(state, "generation", "generation", false)
	if g == nil {
		l.schema = DiagnosisLegacy
		return l
	}
	defer g.Close()
	if s, err := g.Stamp(); err != nil || s.Mode.Perm() != 0700 || s.UID != uint32(os.Geteuid()) {
		l.schema = DiagnosisUnsupported
		return l
	}
	value, err := (diagnosisDir{&l, g, "generation"}).ReadReceipt("current", 4096)
	if err != nil {
		return l
	}
	current, err := generation.ParseManifest(value)
	if err != nil {
		l.schema = DiagnosisUnsupported
		return l
	}
	l.schema = DiagnosisCompatible
	if generation.StorePath(root) {
		l.generation = DiagnosisMismatch
		if current == root {
			l.generation = DiagnosisCompatible
		}
	}
	jobs := l.child(state, "jobs", "jobs", false)
	if jobs == nil {
		return l
	}
	defer jobs.Close()
	repo := jobs
	path := "jobs"
	// The configured OWNER/REPO consists of two state path components.
	for _, part := range strings.Split(t.Repo, "/") {
		path += "/" + part
		repo = l.child(repo, path, part, false)
		if repo == nil {
			return l
		}
		defer repo.Close()
	}
	name := "issue-" + t.Issue.String()
	job := l.child(repo, path+"/"+name, name, true)
	var issueRepairHistory bool
	if job != nil {
		defer job.Close()
		dir := diagnosisDir{&l, job, path + "/" + name}
		names, err := job.Names(4096)
		if err != nil {
			l.readError = true
		}
		// Absence of a handoff file cannot settle a repair journal.
		issueRepairHistory = slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(n, "repair-") })
		l.normalMarker = dir.present(journal.NormalCompletionName)
		l.abandonedMarker = dir.present("initial-abandoned")
		start := dir.present("initial-start")
		l.pending = dir.present("initial-completion-pending") || start
		l.conflict = l.normalMarker && (l.abandonedMarker || l.pending) || l.abandonedMarker && l.pending
		raw, err := dir.ReadReceipt(journal.InitialName(), 64*1024)
		if err == nil {
			l.event = true
			r, err := journal.DecodeInitial(raw)
			l.eventInvalid = err != nil
			if err == nil {
				l.initial = r.Initial
				// Ordinary attempts have a monotonically increasing count. An
				// explicit retry can reuse a count, even with the same cursor
				// (manual retry), and a stale pointer can survive rearming.
				// Without a durable retry identity the receipt cannot be safely
				// attributed. Leave it untouched and report unknown.
				if r.Retry == journal.Ordinary {
					if id, d := readInitialDiagnostic(dir, r.Initial); id != "" {
						l.diagnostic = &d
					}
				}
			}
		}
		dir.verifyInventory()
	}
	// Only verified related PR directories are eligible to read. A normal
	// completion proof supplies a remote inventory, which must also cover the
	// journal's historical PRs. Never fill a gap by reading an unverified PR.
	// A managed PR alone can reveal an outstanding record but not rule out others.
	l.inventory = ev.Normal != nil && !issueRepairHistory
	var prs []string
	if ev.Normal != nil {
		for _, pr := range ev.Normal.RelatedPRs {
			prs = append(prs, pr.String())
		}
		for _, closed := range l.initial.ClosedPRs {
			pr, _, _ := strings.Cut(closed, "@") // validated by DecodeInitial
			if !slices.Contains(prs, pr) {
				l.inventory = false
				break
			}
		}
	} else if ev.ManagedPR == DiagnosisConfirmed {
		prs = append(prs, ev.ManagedPRNumber.String())
	}
	for _, pr := range prs {
		name := "pr-" + pr
		d := l.child(repo, path+"/"+name, name, true)
		if d == nil {
			l.inventory = false
			continue
		}
		names, err := d.Names(4096)
		if err != nil {
			l.readError = true
		}
		dir := diagnosisDir{&l, d, path + "/" + name}
		for _, entry := range names {
			if strings.HasSuffix(entry, ".event") {
				l.inventory = false // unclassified execution journal
			}
			switch entry {
			case "review-start", "review-result.pending", "repair-start", "repair-queued", "repair-stop-adopt":
			default:
				if !strings.HasSuffix(entry, ".merge") {
					continue
				}
			}
			if !dir.present(entry) {
				// The inventory changed while reading it.
				l.readError = true
			}
			l.pending = true
		}
		dir.verifyInventory()
		d.Close()
	}
	return l
}
