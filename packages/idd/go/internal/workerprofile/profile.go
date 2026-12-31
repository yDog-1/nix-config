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
	return parse(raw, string(projection), immutableFile)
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

func parse(raw []byte, projection string, checkFile func(string, bool) bool) (Profiles, error) {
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
		profile, err := parseCommand(roles[string(role)], checkFile)
		if err != nil {
			return nil, fmt.Errorf("%s profile: %w", role, err)
		}
		profiles[role] = profile
	}
	return profiles, nil
}

func parseCommand(raw []byte, checkFile func(string, bool) bool) (Command, error) {
	fields, err := object(raw, "driver", "executable", "args", "skills", "extensions")
	if err != nil {
		return Command{}, err
	}
	var driver, executable string
	if json.Unmarshal(fields["driver"], &driver) != nil || driver != "pi" {
		return Command{}, errors.New("unsupported worker driver")
	}
	if json.Unmarshal(fields["executable"], &executable) != nil || !checkFile(executable, true) {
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
	for _, resource := range []struct{ key, flag string }{{"skills", "--skill"}, {"extensions", "--extension"}} {
		var paths []string
		if json.Unmarshal(fields[resource.key], &paths) != nil || paths == nil {
			return Command{}, fmt.Errorf("%s must be an array of store files", resource.key)
		}
		seenPaths := map[string]bool{}
		for _, path := range paths {
			if !checkFile(path, false) || seenPaths[path] {
				return Command{}, fmt.Errorf("invalid or repeated %s path", resource.key)
			}
			args = append(args, resource.flag, path)
			seenPaths[path] = true
		}
	}
	return Command{Executable: executable, Options: args}, nil
}

func storeFilePath(path string) bool {
	if filepath.Clean(path) != path || strings.ContainsAny(path, "\x00\r\n") {
		return false
	}
	rel, ok := strings.CutPrefix(path, "/nix/store/")
	root, _, _ := strings.Cut(rel, "/")
	return ok && generation.StorePath("/nix/store/"+root)
}

func immutableFile(path string, executable bool) bool {
	if !storeFilePath(path) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return false
	}
	info, err := os.Stat(resolved)
	return err == nil && info.Mode().IsRegular() && (!executable || info.Mode().Perm()&0111 != 0)
}
