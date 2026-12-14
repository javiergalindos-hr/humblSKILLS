package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/jjfantini/humblSKILLS/cli/v2/internal/fetch"
	"github.com/jjfantini/humblSKILLS/cli/v2/internal/frontmatter"
	"github.com/jjfantini/humblSKILLS/cli/v2/internal/install"
	"github.com/jjfantini/humblSKILLS/cli/v2/internal/manifest"
	"github.com/jjfantini/humblSKILLS/cli/v2/internal/registry"
	"github.com/jjfantini/humblSKILLS/cli/v2/internal/skillset"
)

func pinInstalled(set *skillset.Set, m *manifest.Manifest) error {
	set.SchemaVersion = skillset.LockedSchema
	set.Pins = make(map[string]skillset.Pin)
	for _, s := range set.Skills {
		for _, i := range m.FindAll(s.Name) {
			name := i.RegistryName
			if name == "" {
				name = "default"
			}
			pin := skillset.Pin{Registry: name, Commit: i.SourceSHA, Digest: i.RegistryRef}
			if old, ok := set.Pins[s.Name]; ok && (old != pin || i.Version != s.Version) {
				return fmt.Errorf("conflicting installed revisions for %s", s.Name)
			}
			set.Pins[s.Name] = pin
		}
	}
	return set.Validate()
}

// Use locally configured origins and tokens only. Plan every dependency before
// installing anything, so an incomplete lock cannot fall back to latest.
func (app *App) lockedRegistries(set *skillset.Set, loaded []registrySkills) ([]registrySkills, error) {
	groups := map[string]*registrySkills{}
	for _, r := range loaded {
		if r.Err != nil || r.Reg == nil {
			continue
		}
		snapshot := *r.Reg
		snapshot.Skills = nil
		r.Reg = &snapshot
		r.Skills = nil
		groups[r.Name] = &r
	}
	for _, entry := range set.Skills {
		pin := set.Pins[entry.Name]
		group := groups[pin.Registry]
		if group == nil {
			return nil, fmt.Errorf("%s: configure registry %q locally before locked sync", entry.Name, pin.Registry)
		}
		if !frontmatter.NameRegex.MatchString(entry.Name) {
			return nil, fmt.Errorf("invalid skill name %q", entry.Name)
		}
		archive, err := app.installEngineForToken(group.Token).Fetcher.Fetch(group.Reg.Source.Repo, pin.Commit)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", entry.Name, err)
		}
		skill, err := readPinned(archive, entry, pin)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", entry.Name, err)
		}
		group.Reg.Skills = append(group.Reg.Skills, skill)
	}
	var out []registrySkills
	for _, group := range groups {
		group.Skills = group.Reg.Skills
		if len(group.Skills) == 0 {
			continue
		}
		var roots []string
		for _, s := range group.Skills {
			roots = append(roots, s.Name)
		}
		if _, err := install.PlanAll(group.Reg, roots); err != nil {
			return nil, err
		}
		out = append(out, *group)
	}
	return out, nil
}

func readPinned(archive string, entry skillset.Skill, pin skillset.Pin) (registry.Skill, error) {
	var zero registry.Skill
	dir, err := os.MkdirTemp("", "humblskills-pin-")
	if err != nil {
		return zero, err
	}
	defer os.RemoveAll(dir)
	path := "skills/" + entry.Name
	if err := fetch.Extract(archive, path, dir); err != nil {
		return zero, err
	}
	digest, err := registry.DirSHA(dir)
	if err != nil {
		return zero, err
	}
	if digest != pin.Digest {
		return zero, fmt.Errorf("locked content hash mismatch")
	}
	data, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if err != nil {
		return zero, err
	}
	fm, _, err := frontmatter.Parse(data)
	if err != nil {
		return zero, err
	}
	if fm.Name != entry.Name || fm.Version() != entry.Version || len(frontmatter.ValidatePreserve(fm.Preserve())) != 0 {
		return zero, fmt.Errorf("locked metadata mismatch")
	}
	return registry.Skill{Name: fm.Name, Version: fm.Version(), Path: path, DirSHA: digest, Registry: pin.Registry, PinnedCommit: pin.Commit, Requires: fm.Requires(), Platforms: fm.Platforms(), Preserve: fm.Preserve(), PreviousNames: fm.PreviousNames()}, nil
}
