// Package workerprofile validates the operator's immutable managed worker configuration.
package workerprofile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"idd/internal/generation"
	"idd/internal/github"
)

const maxManifest = 64 << 10

type Role string

const (
	Implementation Role = "implementation"
	Repair         Role = "repair"
	Review         Role = "review"
)

type Profiles map[Role]Command

type Command struct {
	Executable string
	Options    []string
	Extension  string // the generation-approved implementation extension, if selected
}

// Load binds the snapshot to the same store root that identifies and pins the
// launcher in the generation journal. An environment value alone cannot select
// a different config for that generation.
func Load(root, snapshot string) (Profiles, error) {
	if resolved, err := filepath.EvalSymlinks(root); err != nil || resolved != root {
		return nil, errors.New("launcher root is not an immutable directory")
	}
	link, err := os.Readlink(filepath.Join(root, "config"))
	if err != nil || link != snapshot {
		return nil, errors.New("launcher does not bind the managed configuration snapshot")
	}
	path := filepath.Join(snapshot, "managed.json")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxManifest {
		return nil, errors.New("missing or invalid managed.json in configuration snapshot")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	projection, err := os.ReadFile(filepath.Join(snapshot, "repos"))
	if err != nil {
		return nil, err
	}
	return parse(raw, string(projection), immutableExecutable, func(executable, extension string) bool {
		// Neither a store path nor a manifest selection alone approves code.
		// These two links are emitted together by the trusted snapshot build.
		for _, pair := range [][2]string{{"pstack-pi", "pstack-routing.mjs"}, {"rate-wait-pi", "rate-wait.ts"}} {
			pi, piErr := os.Readlink(filepath.Join(snapshot, pair[0]))
			hook, hookErr := os.Readlink(filepath.Join(snapshot, pair[1]))
			if piErr == nil && hookErr == nil && pi == executable && hook == extension {
				return immutableFile(hook, 0)
			}
		}
		return false
	})
}

// object accepts precisely the named fields, rejecting duplicate keys as well
// as unknown, missing and case-variant keys.
func object(raw []byte, names ...string) (map[string]json.RawMessage, error) {
	invalid := errors.New("invalid configuration object")
	d := json.NewDecoder(bytes.NewReader(raw))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return nil, invalid
	}
	fields := make(map[string]json.RawMessage, len(names))
	for d.More() {
		token, err := d.Token()
		name, ok := token.(string)
		if err != nil || !ok || !slices.Contains(names, name) || fields[name] != nil {
			return nil, invalid
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, invalid
		}
		fields[name] = value
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') || len(fields) != len(names) {
		return nil, invalid
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, invalid
	}
	return fields, nil
}

func parse(raw []byte, projection string, checkExecutable func(string) bool, approveExtension func(string, string) bool) (Profiles, error) {
	if len(raw) > maxManifest || !utf8.Valid(raw) {
		return nil, errors.New("invalid managed.json encoding or size")
	}
	manifest, err := object(raw, "version", "repos", "profiles")
	if err != nil {
		return nil, err
	}
	var version int
	if json.Unmarshal(manifest["version"], &version) != nil || version != 1 {
		return nil, errors.New("unsupported managed configuration version")
	}
	var repos []string
	if json.Unmarshal(manifest["repos"], &repos) != nil || len(repos) == 0 || strings.Join(repos, "\n")+"\n" != projection {
		return nil, errors.New("managed repository projection does not match configuration")
	}
	seen := make(map[string]bool, len(repos))
	for _, repo := range repos {
		key := strings.ToLower(repo)
		if !github.ValidRepo(repo) || seen[key] {
			return nil, errors.New("invalid managed repository list")
		}
		seen[key] = true
	}
	roles, err := object(manifest["profiles"], string(Implementation), string(Repair), string(Review), "investigation")
	if err != nil {
		return nil, err
	}
	var investigation string
	if json.Unmarshal(roles["investigation"], &investigation) != nil || investigation != "status-only" {
		return nil, errors.New("investigation only supports the status-only profile")
	}
	profiles := make(Profiles, 3)
	for _, role := range []Role{Implementation, Repair, Review} {
		profile, err := parseCommand(roles[string(role)], role, checkExecutable, approveExtension)
		if err != nil {
			return nil, fmt.Errorf("%s profile: %w", role, err)
		}
		profiles[role] = profile
	}
	return profiles, nil
}

func parseCommand(raw []byte, role Role, checkExecutable func(string) bool, approveExtension func(string, string) bool) (Command, error) {
	fields, err := object(raw, "driver", "executable", "args", "skills", "extensions")
	if err != nil {
		return Command{}, err
	}
	var driver, executable string
	if json.Unmarshal(fields["driver"], &driver) != nil || driver != "pi" {
		return Command{}, errors.New("unsupported worker driver")
	}
	if json.Unmarshal(fields["executable"], &executable) != nil || !checkExecutable(executable) {
		return Command{}, errors.New("executable is not an immutable executable file")
	}
	var args []string
	if json.Unmarshal(fields["args"], &args) != nil || args == nil || len(args)%2 != 0 {
		return Command{}, errors.New("args must be an array of option/value pairs")
	}
	seen := map[string]bool{}
	for i := 0; i < len(args); i += 2 {
		flag, value := args[i], args[i+1]
		if value == "" || strings.HasPrefix(value, "-") || strings.ContainsAny(value, "\x00\r\n") || seen[flag] {
			return Command{}, errors.New("invalid or repeated profile argument")
		}
		switch flag {
		case "--provider", "--model":
		case "--thinking":
			if !slices.Contains([]string{"off", "minimal", "low", "medium", "high", "xhigh"}, value) {
				return Command{}, errors.New("invalid thinking level")
			}
		default:
			return Command{}, errors.New("unsupported profile argument")
		}
		seen[flag] = true
	}
	command := Command{Executable: executable, Options: args}
	for _, key := range []string{"skills", "extensions"} {
		var paths []string
		if json.Unmarshal(fields[key], &paths) != nil || paths == nil {
			return Command{}, fmt.Errorf("%s must be an array", key)
		}
		if len(paths) == 0 {
			continue
		}
		if key != "extensions" || role != Implementation || len(paths) != 1 ||
			approveExtension == nil || !approveExtension(executable, paths[0]) {
			return Command{}, fmt.Errorf("%s: no managed Pi bundles are approved for this selection; set %s = [] in managed-config.nix and rebuild", key, key)
		}
		command.Extension = paths[0]
	}
	return command, nil
}

func storeFilePath(path string) bool {
	if filepath.Clean(path) != path || strings.ContainsAny(path, "\x00\r\n") {
		return false
	}
	rel, ok := strings.CutPrefix(path, "/nix/store/")
	root, _, _ := strings.Cut(rel, "/")
	return ok && generation.StorePath("/nix/store/"+root)
}

func immutableExecutable(path string) bool {
	return immutableFile(path, 0111)
}

func immutableFile(path string, requiredAny os.FileMode) bool {
	if !storeFilePath(path) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return false
	}
	info, err := os.Stat(resolved)
	return err == nil && info.Mode().IsRegular() && (requiredAny == 0 || info.Mode().Perm()&requiredAny != 0)
}
