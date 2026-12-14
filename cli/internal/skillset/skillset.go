// Package skillset reads and writes the shareable skillset file: a small,
// commit-to-your-repo manifest of the skills a project (or a person) wants
// installed. `humblskills export` writes one from the local install manifest;
// `humblskills sync` installs everything it lists. It's the collaboration
// primitive - check `humblskills.json` into a repo and every teammate runs
// `humblskills sync` to land the same skill set.
package skillset

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

// SchemaVersion is the current skillset schema. Bumped on breaking changes.
const SchemaVersion = 1

// maxRemoteBytes caps how much we'll read from a remote skillset. A skillset is
// a tiny list of names; anything larger is almost certainly the wrong URL.
const maxRemoteBytes = 1 << 20 // 1 MiB

// httpClient fetches remote skillsets with a short timeout so `sync <url>`
// can't hang indefinitely on a dead host.
var httpClient = &http.Client{Timeout: 15 * time.Second}

// DefaultFilename is the conventional skillset filename, resolved relative to
// the current directory so it can live at a repo root.
const DefaultFilename = "humblskills.json"

// LockedSchema makes older clients reject locks instead of installing latest.
const LockedSchema = 2

var commitPattern = regexp.MustCompile("^[0-9a-f]{40}$")
var digestPattern = regexp.MustCompile("^[0-9a-f]{64}$")

// Pin identifies immutable skill content in a locally configured registry.
type Pin struct {
	Registry string `json:"registry"`
	Commit   string `json:"commit"`
	Digest   string `json:"dir_sha"`
}

// Skill is one entry in a skillset. Version is informational (the version
// captured at export time); `sync` installs whatever the registry currently
// ships, matching `install` semantics.
type Skill struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// Registry is a named registry the skillset's skills come from. `sync`
// auto-configures any it doesn't have yet (and walks the user through storing
// a token for private ones). Tokens themselves NEVER belong in a skillset —
// it's a shared file.
type Registry struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// Set is the full skillset document.
type Set struct {
	Pins          map[string]Pin `json:"pins,omitempty"`
	SchemaVersion int            `json:"schema_version"`
	Skills        []Skill        `json:"skills"`
	// Registries, when present, lists the named registries needed to resolve
	// Skills. Additive: older CLIs ignore it and hand-written files may omit
	// it entirely.
	Registries []Registry `json:"registries,omitempty"`
}

// New returns an empty, current-schema Set. Skills is a non-nil empty slice so
// an unmodified Set serializes as "skills": [] (an editable scaffold) rather
// than "skills": null.
func New() *Set {
	return &Set{SchemaVersion: SchemaVersion, Skills: []Skill{}}
}

// Add records a skill, de-duplicating by name (last version wins). Blank names
// are ignored.
func (s *Set) Add(name, version string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	for i := range s.Skills {
		if s.Skills[i].Name == name {
			s.Skills[i].Version = version
			return
		}
	}
	s.Skills = append(s.Skills, Skill{Name: name, Version: version})
}

// Sort orders skills and registries by name for stable, diff-friendly output.
func (s *Set) Sort() {
	sort.Slice(s.Skills, func(i, j int) bool { return s.Skills[i].Name < s.Skills[j].Name })
	sort.Slice(s.Registries, func(i, j int) bool { return s.Registries[i].Name < s.Registries[j].Name })
}

// Names returns the skill names in file order.
func (s *Set) Names() []string {
	out := make([]string, 0, len(s.Skills))
	for _, sk := range s.Skills {
		out = append(out, sk.Name)
	}
	return out
}

// Validate checks the document is well-formed and safe to act on.
func (s *Set) Validate() error {
	if s.SchemaVersion == LockedSchema {
		if len(s.Skills) == 0 || len(s.Pins) != len(s.Skills) {
			return fmt.Errorf("locked skillset needs one pin per skill")
		}
		for _, skill := range s.Skills {
			pin := s.Pins[skill.Name]
			if pin.Registry == "" || skill.Version == "" || !commitPattern.MatchString(pin.Commit) || !digestPattern.MatchString(pin.Digest) {
				return fmt.Errorf("invalid pin for %q", skill.Name)
			}
		}
	} else if len(s.Pins) > 0 {
		return fmt.Errorf("pins require schema_version 2")
	} else if s.SchemaVersion != SchemaVersion {
		return fmt.Errorf("unsupported skillset schema_version %d (expected %d)", s.SchemaVersion, SchemaVersion)
	}
	seen := map[string]bool{}
	for _, sk := range s.Skills {
		if strings.TrimSpace(sk.Name) == "" {
			return fmt.Errorf("skillset contains a skill with an empty name")
		}
		if seen[sk.Name] {
			return fmt.Errorf("skillset lists %q more than once", sk.Name)
		}
		seen[sk.Name] = true
	}
	seenReg := map[string]bool{}
	for _, r := range s.Registries {
		if strings.TrimSpace(r.Name) == "" {
			return fmt.Errorf("skillset contains a registry with an empty name")
		}
		if strings.TrimSpace(r.URL) == "" {
			return fmt.Errorf("skillset registry %q has an empty url", r.Name)
		}
		if seenReg[r.Name] {
			return fmt.Errorf("skillset lists registry %q more than once", r.Name)
		}
		seenReg[r.Name] = true
	}
	return nil
}

// AddRegistry records a named registry, de-duplicating by name (last URL
// wins). Blank names are ignored.
func (s *Set) AddRegistry(name, url string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	for i := range s.Registries {
		if s.Registries[i].Name == name {
			s.Registries[i].URL = url
			return
		}
	}
	s.Registries = append(s.Registries, Registry{Name: name, URL: url})
}

// LoadFrom loads a skillset from any supported source: a local filesystem
// path, a file:// URL, or an http(s):// URL. This is the entry point `sync`
// uses so a team can host one canonical skillset and everyone runs
// `humblskills sync https://example.com/humblskills.json`. token, when
// non-empty, is sent as a Bearer token on http(s) fetches so a skillset can
// live in the same private repo as its registry.
func LoadFrom(source, token string) (*Set, error) {
	switch {
	case isRemote(source):
		return loadRemote(source, token)
	case strings.HasPrefix(source, "file://"):
		return Load(fileURLPath(source))
	default:
		return Load(source)
	}
}

// Load reads and validates a skillset file from a local path.
func Load(path string) (*Set, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read skillset: %w", err)
	}
	return parse(data, path)
}

// isRemote reports whether source is an http(s) URL.
func isRemote(source string) bool {
	return strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://")
}

// loadRemote fetches a skillset over HTTP(S) and validates it. It never touches
// any cache - a skillset is small and the caller asked for a fresh copy.
func loadRemote(rawURL, token string) (*Set, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("fetch skillset %s: %w", rawURL, err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch skillset %s: %w", rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch skillset %s: HTTP %d", rawURL, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRemoteBytes))
	if err != nil {
		return nil, fmt.Errorf("read skillset %s: %w", rawURL, err)
	}
	return parse(data, rawURL)
}

// fileURLPath turns a file:// URL into a filesystem path, tolerating URLs that
// url.Parse chokes on by falling back to a plain prefix trim.
func fileURLPath(u string) string {
	parsed, err := url.Parse(u)
	if err != nil || parsed.Path == "" {
		return strings.TrimPrefix(u, "file://")
	}
	return parsed.Path
}

// parse unmarshals, defaults, and validates raw skillset bytes. srcName is used
// only in error messages.
func parse(data []byte, srcName string) (*Set, error) {
	var s Set
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("parse skillset %s: %w", srcName, err)
	}
	// A hand-written file may omit schema_version; treat 0 as current so a
	// minimal {"skills":[...]} works out of the box.
	if s.SchemaVersion == 0 {
		s.SchemaVersion = SchemaVersion
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return &s, nil
}

// Save writes a skillset file (pretty-printed, trailing newline) after sorting
// for stable diffs.
func Save(path string, s *Set) error {
	if s.SchemaVersion == 0 {
		s.SchemaVersion = SchemaVersion
	}
	s.Sort()
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal skillset: %w", err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("write skillset %s: %w", path, err)
	}
	return nil
}
