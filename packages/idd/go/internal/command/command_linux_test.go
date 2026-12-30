package command

import (
	"slices"
	"testing"
)

func TestAdapterEnvironment(t *testing.T) {
	parent := []string{
		"PATH=/fixture/bin", "HOME=/fixture", "GH_TOKEN=fixture-token", "GITHUB_TOKEN=fixture-token",
		"GH_REPO=other/repo", "GH_DEBUG=api", "GH_HOST=other.example", "GIT_TRACE=1",
		"BASH_ENV=/fixture/startup", "ENV=/fixture/startup", "BASH_FUNC_gh%%=() { false; }",
	}
	want := []string{"PATH=/fixture/bin", "HOME=/fixture", "GH_HOST=github.com", "GH_PROMPT_DISABLED=1", "GIT_TERMINAL_PROMPT=0"}
	if got := environment(parent); !slices.Equal(got, want) {
		t.Fatal("adapter environment did not keep paths and disable credential overrides, tracing, and shell startup")
	}
}

func TestAdapterOutputIsBounded(t *testing.T) {
	var output output
	if _, err := output.Write(make([]byte, maxOutput)); err != nil {
		t.Fatal(err)
	}
	if n, err := output.Write([]byte("x")); n != 0 || err == nil || output.buf.Len() != maxOutput {
		t.Fatal("adapter accepted bytes past the output limit")
	}
}
