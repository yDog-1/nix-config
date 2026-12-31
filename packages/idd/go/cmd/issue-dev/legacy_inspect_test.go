package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"idd/internal/journal"
)

func TestInspectLegacyCopy(t *testing.T) {
	const jobs = "jobs/yDog-1/example/"
	const job = jobs + "issue-12/"
	const head = "0123456789abcdef0123456789abcdef01234567"
	event := strings.Repeat("a", 64)
	initial := job + journal.InitialName()
	repair := job + "repair-34-" + event + ".event"
	log := job + event + "-attempt-2.log"
	start := jobs + "pr-34/repair-start"
	preflight := "2 started prepare-failed " + head + "\n"
	workerLog := "issue-dev yDog-1/example issue#12 event aaaaaaaaaaaa attempt 2\nissue-dev refusing to adopt branch\nissue-dev worker exited with status 1\n"
	remote := `{"number":34,"linkedIssue":12,"trusted":true,"draft":false,"head":"` + head + `","state":"MERGED"}`
	for _, tc := range []struct {
		name  string
		args  []string
		files map[string]string
		want  []string
		code  int
	}{
		{"attributed repair preflight", []string{"34", event}, map[string]string{repair: preflight, log: workerLog}, []string{"attempt: 2: recorded pre-invocation failure"}, 0},
		{"initial exit is ambiguous even with matching log", nil, map[string]string{initial: "2 started exited\n", job + strings.TrimSuffix(journal.InitialName(), ".event") + "-attempt-2.log": strings.Replace(workerLog, "aaaaaaaaaaaa", journal.InitialName()[:12], 1)}, []string{"historical outcome unknown"}, 0},
		{"matching launch with missing exit", []string{"34"}, map[string]string{initial: "1 started\n", job + "initial-start": strings.TrimSuffix(journal.InitialName(), ".event") + " 1 -\n"}, []string{"Pi start receipt recorded; exit not verified"}, 0},
		{"missing attempt identity with independent remote result", []string{"34"}, map[string]string{initial: "1 started\n", "pr.json": remote, job + "initial-start": strings.TrimSuffix(journal.InitialName(), ".event") + " 2 -\n", "herdr.json": `{"terminals":[]}`}, []string{"start receipt does not identify this attempt", "capture reports a trusted merge", "provenance unchecked", "not bound to a worker attempt or exit", "pending requests, and process exits unknown"}, 0},
		{"observed terminal", nil, map[string]string{initial: "1 started\n", "herdr.json": `{"terminals":[{"id":"worker"}]}`}, []string{"capture lists terminals"}, 0},
		{"missing log", []string{"34", event}, map[string]string{repair: preflight}, []string{"lacks matching complete event log"}, 0},
		{"wrong attempt log", []string{"34", event}, map[string]string{repair: preflight, log: strings.Replace(workerLog, "attempt 2", "attempt 1", 1)}, []string{"lacks matching complete event log"}, 0},
		{"contradictory start receipt", []string{"34", event}, map[string]string{repair: preflight, log: workerLog, start: event + " 2 " + strings.Repeat("b", 64) + "\n"}, []string{"contradictory pre-invocation phase"}, 0},
		{"later start receipt contradicts count even without log", []string{"34", event}, map[string]string{repair: preflight, log: workerLog, start: event + " 3 " + strings.Repeat("b", 64) + "\n"}, []string{"contradictory journal count and later Pi start receipt"}, 0},
		{"null terminal is not an observation", nil, map[string]string{"herdr.json": `{"terminals":[null]}`}, []string{"unsupported terminal inventory"}, 0},
		{"interrupted copy", nil, map[string]string{}, []string{"journal missing", "pending requests unknown"}, 0},
		{"partially enrolled", nil, map[string]string{"generation/dispatch.lock": ""}, []string{"incomplete or unsupported generation state"}, 1},
		{"already enrolled", nil, map[string]string{"generation/current": "1 /nix/store/" + strings.Repeat("a", 32) + "-fixture\n"}, []string{"generation marker present; not legacy"}, 1},
		{"unsupported historical record", nil, map[string]string{initial: "1 mystery\n"}, []string{"unsupported initial journal"}, 0},
		{"Unicode field alias cannot override state", []string{"34"}, map[string]string{"pr.json": strings.Replace(remote, `"state":"MERGED"`, `"state":"OPEN","ſtate":"MERGED"`, 1)}, []string{"missing or inconsistent merge"}, 0},
		{"contradictory or mismatched captures", []string{"34"}, map[string]string{initial: "1 started\n", "herdr.json": `{"terminals":[{}],"Terminals":[]}`, "pr.json": strings.Replace(remote, `"linkedIssue":12`, `"linkedIssue":90`, 1)}, []string{"unsupported terminal inventory", "missing or inconsistent merge"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for name, value := range tc.files {
				putLegacyEvidence(t, root, name, value)
			}
			putLegacyEvidence(t, root, jobs+"issue-105/untouched", "unrelated reservation\n")
			before := legacyTree(t, root)
			var out, stderr bytes.Buffer
			args := append([]string{root, "yDog-1/example", "12"}, tc.args...)
			code := inspectLegacyCopy(&out, &stderr, args)
			if code != tc.code {
				t.Fatalf("exit %d, want %d; stdout:\n%s\nstderr:\n%s", code, tc.code, &out, &stderr)
			}
			for _, want := range append(tc.want, "handoff: blocked") {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("want %q in:\n%s", want, &out)
				}
			}
			if !strings.Contains(strings.Join(tc.want, " "), "recorded pre-invocation failure") && strings.Contains(out.String(), "recorded pre-invocation failure") {
				t.Fatalf("promoted uncertain evidence:\n%s", &out)
			}
			if after := legacyTree(t, root); !reflect.DeepEqual(before, after) {
				t.Errorf("copy contents changed: before %v, after %v", before, after)
			}
		})
	}
}

func TestInspectLegacyCopyRejectsChangedEvidence(t *testing.T) {
	root := t.TempDir()
	path := "jobs/yDog-1/example/issue-12/" + journal.InitialName()
	putLegacyEvidence(t, root, path, "1 started\n")
	var out, stderr bytes.Buffer
	reads := 0
	code := inspectLegacy(&out, &stderr, []string{root, "yDog-1/example", "12"}, func(pathRoot string, entries map[string]bool) (map[string]evidence, error) {
		reads++
		if reads == 2 {
			putLegacyEvidence(t, root, path, "2 started\n")
		}
		return captureLegacyCopy(pathRoot, entries)
	})
	if code != 1 || !strings.Contains(out.String(), "evidence: changed") || !strings.Contains(out.String(), "handoff: blocked") || strings.Contains(out.String(), "attempt:") {
		t.Fatalf("exit %d stdout:\n%s\nstderr:\n%s", code, &out, &stderr)
	}
}

func TestInspectLegacyCopyEmptyInventoryDoesNotProveAdmissionSafe(t *testing.T) {
	for _, changedSwitch := range []string{"", "enabled", "merge-enabled"} {
		name := "stable"
		if changedSwitch != "" {
			name = changedSwitch + " rewritten"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			putLegacyEvidence(t, root, "jobs/yDog-1/example/issue-12/"+journal.InitialName(), "1 started\n")
			putLegacyEvidence(t, root, "herdr.json", `{"terminals":[]}`)
			if changedSwitch != "" {
				putLegacyEvidence(t, root, changedSwitch, "")
			}
			var out, stderr bytes.Buffer
			reads := 0
			code := inspectLegacy(&out, &stderr, []string{root, "yDog-1/example", "12"}, func(path string, entries map[string]bool) (map[string]evidence, error) {
				reads++
				if reads == 2 && changedSwitch != "" {
					putLegacyEvidence(t, root, changedSwitch, "rewritten\n")
				}
				return captureLegacyCopy(path, entries)
			})
			if !strings.Contains(out.String(), "handoff: blocked") {
				t.Fatalf("handoff was not blocked: %s", &out)
			}
			if changedSwitch == "" {
				if code != 0 || !strings.Contains(out.String(), "capture lists no terminals") {
					t.Fatalf("exit %d stdout:\n%s\nstderr:\n%s", code, &out, &stderr)
				}
				return
			}
			if code != 1 || !strings.Contains(out.String(), "evidence: changed or unreadable during inspection; discard this observation") || strings.Contains(out.String(), "attempt:") || strings.Contains(out.String(), "herdr:") {
				t.Fatalf("exit %d stdout:\n%s\nstderr:\n%s", code, &out, &stderr)
			}
		})
	}
}

func TestInspectLegacyCopyRejectsLinkedEvidence(t *testing.T) {
	root := t.TempDir()
	if err := os.Symlink("does-not-exist", filepath.Join(root, "herdr.json")); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if code := inspectLegacyCopy(&out, &stderr, []string{root, "yDog-1/example", "12"}); code != 1 || !strings.Contains(stderr.String(), "bounded regular file") || !strings.Contains(out.String(), "handoff: blocked") {
		t.Fatalf("exit %d stdout:\n%s\nstderr:\n%s", code, &out, &stderr)
	}
}

func TestInspectLegacyCopyStopsAtGenerationMarker(t *testing.T) {
	root := t.TempDir()
	putLegacyEvidence(t, root, "generation/current", "1 /nix/store/"+strings.Repeat("a", 32)+"-fixture\n")
	if err := os.Symlink("does-not-exist", filepath.Join(root, "herdr.json")); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if code := inspectLegacyCopy(&out, &stderr, []string{root, "yDog-1/example", "12"}); code != 1 || !strings.Contains(out.String(), "generation marker present; not legacy") || stderr.Len() != 0 {
		t.Fatalf("exit %d stdout:\n%s\nstderr:\n%s", code, &out, &stderr)
	}
}

func TestInspectLegacyCopyRejectsLinkedExportAncestor(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir()
	if err := os.Mkdir(filepath.Join(other, "export"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if code := inspectLegacyCopy(&out, &stderr, []string{filepath.Join(root, "link", "export"), "yDog-1/example", "12"}); code != 1 || !strings.Contains(out.String(), "handoff: blocked") {
		t.Fatalf("exit %d stdout:\n%s\nstderr:\n%s", code, &out, &stderr)
	}
}

func putLegacyEvidence(t *testing.T, root, name, value string) {
	t.Helper()
	file := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func legacyTree(t *testing.T, root string) map[string]string {
	t.Helper()
	entries := map[string]string{}
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			entries[path] = "directory"
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("unexpected nonregular file %s", path)
		}
		data, err := os.ReadFile(path)
		entries[path] = string(data)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return entries
}
