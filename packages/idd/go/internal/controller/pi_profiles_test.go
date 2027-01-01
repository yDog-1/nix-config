package controller

import (
	"slices"
	"strings"
	"testing"

	"idd/internal/workerprofile"
)

func TestManagedPiRoleKeepsRequiredInputs(t *testing.T) {
	e := Engine{Repo: "yDog-1/widget", Prompts: "/fixture/prompts", WorkerProfiles: workerprofile.Profiles{
		workerprofile.Implementation: {Executable: "/implementation-pi", Extension: "/approved/pstack-routing.mjs"},
		workerprofile.Repair:         {Executable: "/repair-pi", Options: []string{"--provider", "reviewed-provider"}},
		workerprofile.Review:         {Executable: "/review-pi", Options: []string{"--model", "review model; $(false)"}},
	}}
	for _, tc := range []struct {
		kind, role, executable, promptFile, promptMatch string
		options                                         []string
	}{
		{"issue", "issue", "/implementation-pi", "implement.md", "Initial authorization: autopilot parent #8.", []string{"--extension", "/approved/pstack-routing.mjs"}},
		{"pr", "issue", "/repair-pi", "implement.md", "Resume work for PR #6", []string{"--provider", "reviewed-provider"}},
		{"pr", "pr", "/review-pi", "review.md", "Review yDog-1/widget PR #6 at HEAD revision", []string{"--model", "review model; $(false)"}},
	} {
		w := piWork{Kind: tc.kind, Role: tc.role, Number: 6, ID: 6, Parent: 8, Head: "revision", Base: "main", BaseHead: "base"}
		profile, err := e.piCommand(w)
		if err != nil {
			t.Fatal(err)
		}
		argv := e.piArgv(w, "/fixture/sessions", profile)
		want := []string{tc.executable, "-p", "--no-approve", "--no-extensions", "--no-mcp", "--no-skills", "--no-prompt-templates", "--no-themes", "--no-context-files",
			"--session-dir", "/fixture/sessions", "--session-id", "yDog-1-widget-" + tc.role + "-6", "--name", "yDog-1/widget/" + tc.role + "#6",
			"--append-system-prompt", "/fixture/prompts/" + tc.promptFile}
		want = append(want, tc.options...)
		want = append(want, "--")
		if len(argv) != len(want)+1 || !slices.Equal(argv[:len(argv)-1], want) || !strings.Contains(argv[len(argv)-1], tc.promptMatch) {
			t.Errorf("%s/%s argv: %q", tc.kind, tc.role, argv)
		}
		if tc.kind == "pr" && !strings.Contains(argv[len(argv)-1], "PR-STOP revision MANUAL-REQUIRED") {
			t.Errorf("%s/%s lost its stop protocol", tc.kind, tc.role)
		}
	}
	if _, err := e.piCommand(piWork{Kind: "investigation", Role: "issue"}); err == nil {
		t.Fatal("investigation selected an executable")
	}
	delete(e.WorkerProfiles, workerprofile.Review)
	if _, err := e.piCommand(piWork{Kind: "pr", Role: "pr"}); err == nil {
		t.Fatal("missing managed profile fell back to PATH")
	}
}
