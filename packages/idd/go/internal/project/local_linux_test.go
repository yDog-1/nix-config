package project

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"idd/internal/generation"
	"idd/internal/journal"
)

func TestVerifiedWorkerReceiptsAndNoLocalWrites(t *testing.T) {
	l := Local{State: t.TempDir(), Repos: map[string]string{"ydog-1/kelpi": "yDog-1/kelpi"}}
	d := generation.Deployment{State: l.State, Root: "/nix/store/" + strings.Repeat("a", 32) + "-idd"}
	d.Pin = func(path string) error { return os.Symlink(d.Root, path) }
	if err := d.Enroll(); err != nil {
		t.Fatal(err)
	}
	issue := Issue{Ref: ref("Kelpi", "I", 42), Open: true, Approved: true}
	dir, key := l.job(issue.Ref, "issue")
	write := func(dir, file, body string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(l.State, "enabled", "")
	var token string
	request := []string{"fixture"}
	if err := d.Queue(key, request, func() bool { return true }, func(s string) error { token = s; return nil }); err != nil {
		t.Fatal(err)
	}
	l.Sample()
	if s := l.Issue(issue); s.State != Waiting {
		t.Fatal(s)
	}
	finish, err := d.Start(token, request)
	if err != nil {
		t.Fatal(err)
	}
	write(dir, journal.InitialName(), "1 started\n")
	write(dir, "initial-start", strings.TrimSuffix(journal.InitialName(), ".event")+" 1 -\n")
	snapshot := func() map[string]string {
		tree := map[string]string{}
		err := filepath.WalkDir(l.State, func(path string, ent fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if ent.Type().IsRegular() {
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				tree[path] = string(data)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return tree
	}
	before := snapshot()
	l.Sample()
	if s := l.Issue(issue); s.State != Implementing {
		t.Fatalf("live initial worker: %+v (claims=%v)", s, l.claims.For(key))
	}
	if after := snapshot(); !reflect.DeepEqual(before, after) {
		t.Fatal("observer mutated idd state")
	}
	p := rawPR{Ref: ref("Kelpi", "P", 44), State: "OPEN", IsDraft: ptr(false), HeadRefOid: strings.Repeat("a", 40), HeadRefName: "issue-dev/issue-42"}
	issue.PRs = []string{"P"}
	pdir, _ := l.job(p.Ref, "pr")
	e := strings.Repeat("b", 64)
	write(pdir, "repair-start", e+" 1 "+strings.Repeat("c", 64)+"\n")
	write(dir, "repair-44-"+e+".event", "1 started pi "+p.HeadRefOid+"\n")
	l.Sample()
	if s := l.Pull(p, []Issue{issue}); s.State != Repairing {
		t.Fatal(s)
	}
	if err := finish(false); err == nil {
		t.Fatal("interrupted claim unexpectedly settled")
	}
	l.Sample()
	if s := l.Pull(p, []Issue{issue}); s.State != Unknown {
		t.Fatal(s)
	}
	issue.PRs = nil
	write(dir, journal.InitialName(), "1 blocked worker-interrupted\n")
	if s := l.Issue(issue); s != (Evidence{Blocked, "initial: worker-interrupted"}) {
		t.Fatal(s)
	}
	// Isolate PR stop evidence from the now-stale repair claim. A stale
	// receipt for a different head must not advertise that the new head stopped.
	write(pdir, "review-stop", strings.Repeat("d", 64)+" "+p.HeadRefOid+" pi manual-required 1 sent\n")
	if s := l.Pull(p, nil); s != (Evidence{Blocked, "review: manual-required"}) {
		t.Fatal(s)
	}
	p.HeadRefOid = strings.Repeat("e", 40)
	if s := l.Pull(p, nil); s.State != "" {
		t.Fatal(s)
	}
}

func TestCompletedManagedPrerequisiteWithLocalAbandonment(t *testing.T) {
	c := Config{Repos: []string{"yDog-1/kelpi"}}
	repos, err := SelectRepos(c, []string{"yDog-1/kelpi", "yDog-1/ghron"})
	if err != nil {
		t.Fatal(err)
	}
	l := Local{State: t.TempDir(), Repos: repos}
	dep := ref("ghron", "Dependency", 7)
	i := Issue{Ref: ref("kelpi", "Investigation", 7), Open: true, Investigation: true, CompletedDependencies: []Ref{dep}}
	if got := l.Issue(i); got != (Evidence{Blocked, "investigation sandbox unavailable"}) {
		t.Fatalf("without abandoned prerequisite: %+v", got)
	}
	// ghron is managed by idd but not selected for projection. Its old
	// namespace uses different capitalization from the current allowlist.
	dir := filepath.Join(l.State, "jobs/YDOG-1/Ghron/issue-7")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "initial-abandoned")
	if err := os.Symlink("missing-target", marker); err != nil {
		t.Fatal(err)
	}
	if got := l.Issue(i); got != (Evidence{Waiting, "prerequisite recorded as abandoned by idd"}) {
		t.Fatalf("abandoned prerequisite lost to the sandbox status: %+v", got)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing-job", dir); err != nil {
		t.Fatal(err)
	}
	if got := l.Issue(i); got != (Evidence{Unknown, "idd prerequisite abandonment state unavailable"}) {
		t.Fatalf("unsafe prerequisite directory treated as absence: %+v", got)
	}
}
