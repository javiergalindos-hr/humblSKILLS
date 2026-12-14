package main

import (
	"github.com/jjfantini/humblSKILLS/cli/v2/internal/testutil"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jjfantini/humblSKILLS/cli/v2/internal/manifest"
	"github.com/jjfantini/humblSKILLS/cli/v2/internal/skillset"
)

func TestPinInstalled(t *testing.T) {
	set := skillset.New()
	set.Add("demo", "1.0.0")
	i := manifest.Installation{Skill: "demo", Version: "1.0.0", SourceSHA: strings.Repeat("a", 40), RegistryRef: strings.Repeat("b", 64)}
	m := &manifest.Manifest{Installations: []manifest.Installation{i, i}}
	if err := pinInstalled(set, m); err != nil {
		t.Fatal(err)
	}
	if set.Pins["demo"].Registry != "default" {
		t.Fatal("missing default registry")
	}
	m.Installations[1].RegistryRef = strings.Repeat("c", 64)
	if pinInstalled(set, m) == nil {
		t.Fatal("accepted conflicting pins")
	}
	m.Installations[1].RegistryRef = ""
	if pinInstalled(set, &manifest.Manifest{Installations: m.Installations[1:]}) == nil {
		t.Fatal("accepted missing digest")
	}
}

func TestLockedArchive(t *testing.T) {
	cache := t.TempDir()
	commit := strings.Repeat("d", 40)
	reg := testutil.BuildRegistry(t, cache, "example", "demo", commit, []testutil.SkillFixture{{Name: "foo", Version: "1.0.0", Files: testutil.SkillTree{"SKILL.md": "---\nname: foo\nmetadata:\n  version: 1.0.0\n---\nexample\n"}}})
	archive := filepath.Join(cache, "tars", "example-demo-"+commit+".tar.gz")
	pin := skillset.Pin{Registry: "default", Commit: commit, Digest: reg.Skills[0].DirSHA}
	entry := skillset.Skill{Name: "foo", Version: "1.0.0"}
	got, err := readPinned(archive, entry, pin)
	if err != nil || got.PinnedCommit != commit {
		t.Fatalf("locked read: %+v %v", got, err)
	}
	pin.Digest = strings.Repeat("0", 64)
	if _, err := readPinned(archive, entry, pin); err == nil {
		t.Fatal("accepted modified archive")
	}
}
