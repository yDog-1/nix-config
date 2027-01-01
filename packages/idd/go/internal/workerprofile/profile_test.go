package workerprofile

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const (
	projection = "yDog-1/widget\n"
	storeRoot  = "/nix/store/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-fixture"
	defaultPi  = `{"driver":"pi","executable":"` + storeRoot + `/bin/pi","args":[],"skills":[],"extensions":[]}`
)

func manifest(implement, repair, review string) string {
	return fmt.Sprintf(`{"version":1,"repos":["yDog-1/widget"],"profiles":{"implementation":%s,"repair":%s,"review":%s,"investigation":"status-only"}}`, implement, repair, review)
}

func fixtureExecutable(path string) bool {
	return path == storeRoot+"/bin/pi" || path == storeRoot+"/bin/review-pi"
}

func TestParseRoleProfiles(t *testing.T) {
	repair := strings.Replace(defaultPi, `"args":[]`, `"args":["--model","name with spaces; $(false)","--thinking","high"]`, 1)
	review := strings.Replace(defaultPi, "/bin/pi", "/bin/review-pi", 1)
	got, err := parse([]byte(manifest(defaultPi, repair, review)), projection, fixtureExecutable, nil)
	want := Profiles{
		Implementation: {Executable: storeRoot + "/bin/pi", Options: []string{}},
		Repair:         {Executable: storeRoot + "/bin/pi", Options: []string{"--model", "name with spaces; $(false)", "--thinking", "high"}},
		Review:         {Executable: storeRoot + "/bin/review-pi", Options: []string{}},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("profiles = %#v, %v; want %#v", got, err, want)
	}
}

func TestParseRejectsInvalidManifest(t *testing.T) {
	good := manifest(defaultPi, defaultPi, defaultPi)
	for _, tt := range []struct{ name, old, new string }{
		{"missing", good, ""},
		{"unknown version", `"version":1`, `"version":2`},
		{"duplicate field", `"version":1`, `"version":1,"version":1`},
		{"unknown top level", `"version":1`, `"version":1,"extra":true`},
		{"missing role", `"review":` + defaultPi + ",", ""},
		{"unknown role", `"review":`, `"report":`},
		{"investigation executable", `"status-only"`, defaultPi},
		{"wrong-case role key", `"driver":`, `"Driver":`},
		{"unsupported driver", `"driver":"pi"`, `"driver":"shell"`},
		{"missing executable", `"executable":"` + storeRoot + `/bin/pi",`, ""},
		{"mutable executable", storeRoot + "/bin/pi", "/tmp/pi"},
		{"nonexecutable file", storeRoot + "/bin/pi", storeRoot + "/SKILL.md"},
		{"repository projection mismatch", `"yDog-1/widget"`, `"yDog-1/other"`},
		{"null args", `"args":[]`, `"args":null`},
		{"unpaired flag", `"args":[]`, `"args":["--model"]`},
		{"argument terminator", `"args":[]`, `"args":["--","text"]`},
		{"override prompt", `"args":[]`, `"args":["--append-system-prompt","other"]`},
		{"value as option", `"args":[]`, `"args":["--model","--approve"]`},
		{"NUL", `"args":[]`, `"args":["--model","foo\u0000bar"]`},
		{"repeat flag", `"args":[]`, `"args":["--model","a","--model","b"]`},
		{"bad thinking level", `"args":[]`, `"args":["--thinking","max"]`},
		{"null skills", `"skills":[]`, `"skills":null`},
		{"non-array extensions", `"extensions":[]`, `"extensions":"npm:example"`},
		{"trailing document", good, good + "{}"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bad := strings.Replace(good, tt.old, tt.new, 1)
			if got, err := parse([]byte(bad), projection, fixtureExecutable, nil); got != nil || err == nil {
				t.Fatalf("accepted invalid configuration: %#v, %v", got, err)
			}
		})
	}
}

func TestParseRejectsImmutableButUnapprovedResources(t *testing.T) {
	for _, field := range []string{"skills", "extensions"} {
		for i, role := range []Role{Implementation, Repair, Review} {
			t.Run(string(role)+"/"+field, func(t *testing.T) {
				profiles := []string{defaultPi, defaultPi, defaultPi}
				key := fmt.Sprintf(`%q:`, field)
				profiles[i] = strings.Replace(defaultPi, key+`[]`, key+fmt.Sprintf(`[%q]`, storeRoot+"/resource"), 1)
				got, err := parse([]byte(manifest(profiles[0], profiles[1], profiles[2])), projection, fixtureExecutable, nil)
				if got != nil || err == nil || !strings.Contains(err.Error(), string(role)+" profile: "+field+": no managed Pi bundles are approved") {
					t.Fatalf("unapproved resource: %#v, %v", got, err)
				}
			})
		}
	}
}

func TestParseOnlyAdmitsApprovedImplementationPair(t *testing.T) {
	hook := storeRoot + "/pstack-routing.mjs"
	enabled := strings.Replace(defaultPi, `"extensions":[]`, fmt.Sprintf(`"extensions":[%q]`, hook), 1)
	approve := func(pi, ext string) bool { return pi == storeRoot+"/bin/pi" && ext == hook }
	got, err := parse([]byte(manifest(enabled, defaultPi, defaultPi)), projection, fixtureExecutable, approve)
	if err != nil || got[Implementation].Extension != hook || got[Repair].Extension != "" || got[Review].Extension != "" {
		t.Fatalf("unexpected parse: %#v, %v", got, err)
	}
	for _, bad := range []string{
		manifest(defaultPi, enabled, defaultPi),
		manifest(defaultPi, defaultPi, enabled),
		manifest(strings.Replace(enabled, "/bin/pi", "/bin/review-pi", 1), defaultPi, defaultPi),
		manifest(strings.Replace(enabled, hook, hook+".other", 1), defaultPi, defaultPi),
		manifest(strings.Replace(enabled, fmt.Sprintf(`%q]`, hook), fmt.Sprintf(`%q,%q]`, hook, hook), 1), defaultPi, defaultPi),
	} {
		if got, err := parse([]byte(bad), projection, fixtureExecutable, approve); got != nil || err == nil {
			t.Fatalf("accepted invalid selection: %#v, %v", got, err)
		}
	}
}

func TestStoreFilePath(t *testing.T) {
	if !storeFilePath(storeRoot+"/bin/pi") || !storeFilePath(storeRoot) {
		t.Fatal("rejected store path")
	}
	for _, invalid := range []string{"/tmp/pi", "/nix/store/pi", storeRoot + "/../pi", storeRoot + "//pi", storeRoot + "/pi\x00"} {
		if storeFilePath(invalid) {
			t.Errorf("accepted noncanonical store path %q", invalid)
		}
	}
}

func TestLoadDoesNotAcceptSwappedOrMissingSnapshot(t *testing.T) {
	root, snapshot := t.TempDir(), t.TempDir()
	if err := os.Symlink(snapshot, filepath.Join(root, "config")); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(root, t.TempDir()); err == nil || !strings.Contains(err.Error(), "does not bind") {
		t.Fatalf("swapped snapshot error: %v", err)
	}
	if _, err := Load(root, snapshot); err == nil || !strings.Contains(err.Error(), "missing or invalid managed.json") {
		t.Fatalf("missing manifest error: %v", err)
	}
}
