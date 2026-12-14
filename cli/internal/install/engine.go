package install

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jjfantini/humblSKILLS/cli/v2/internal/adapters"
	"github.com/jjfantini/humblSKILLS/cli/v2/internal/fetch"
	"github.com/jjfantini/humblSKILLS/cli/v2/internal/fsutil"
	"github.com/jjfantini/humblSKILLS/cli/v2/internal/manifest"
	"github.com/jjfantini/humblSKILLS/cli/v2/internal/registry"
)

// Outcome classifies what happened for one (skill, platform, scope) triple.
type Outcome string

const (
	// OutcomeInstalled means the target did not previously exist.
	OutcomeInstalled Outcome = "installed"
	// OutcomeReplaced means the target existed but content or source_sha drifted.
	OutcomeReplaced Outcome = "replaced"
	// OutcomeSkipped means the target is already up-to-date.
	OutcomeSkipped Outcome = "skipped"
	// OutcomeForced means --force replaced an up-to-date target anyway.
	OutcomeForced Outcome = "forced"
	// OutcomeLinked means the canonical store already held this exact registry
	// revision, so the target was symlinked to it and the manifest updated
	// without fetching or rewriting any content. This is what adding a platform
	// to an already-installed skill does.
	OutcomeLinked Outcome = "linked"
)

// TargetResult is the outcome of installing one skill onto one adapter+scope.
type TargetResult struct {
	Skill    string `json:"skill"`
	Version  string `json:"version"`
	Platform string `json:"platform"`
	Scope    string `json:"scope"`
	Path     string `json:"path"`
	// StorePath is the canonical humblskills-owned directory Path symlinks
	// to — the source-of-truth install location, shared across every
	// platform/scope this run touched for this skill.
	StorePath string  `json:"store_path,omitempty"`
	Outcome   Outcome `json:"outcome"`
}

// Result aggregates every target outcome produced by one install run.
type Result struct {
	Results []TargetResult `json:"results"`
	// Warnings are non-fatal notices collected during the run (e.g. local
	// preserve list unreadable, fell back to registry). Every warning is also
	// emitted as a PhaseWarn event; this slice is a convenience for callers
	// that don't install an EventSink.
	Warnings []Warning `json:"warnings,omitempty"`
}

// Warning is a structured non-fatal notice from one Execute call.
type Warning struct {
	Skill    string `json:"skill,omitempty"`
	Platform string `json:"platform,omitempty"`
	Scope    string `json:"scope,omitempty"`
	Msg      string `json:"msg"`
}

// Engine installs skills by fetching tarballs, verifying dir_sha, and copying
// into each requested target.
type Engine struct {
	Fetcher      *fetch.Fetcher
	ManifestPath string
	StagingDir   string
	Now          func() time.Time
}

// NewEngine returns an Engine configured with sane defaults. cacheDir is used
// both for tarball caching and for staging extracted skill trees.
func NewEngine(cacheDir, manifestPath string) *Engine {
	return &Engine{
		Fetcher:      fetch.NewFetcher(cacheDir),
		ManifestPath: manifestPath,
		StagingDir:   filepath.Join(cacheDir, "staging"),
		Now:          time.Now,
	}
}

// ExecuteOpts configures one Execute call.
type ExecuteOpts struct {
	// Adapters is the full set of runtime adapters; only those in Platforms
	// will receive installs.
	Adapters []adapters.Adapter
	// Platforms are the adapter names to install onto (order preserved).
	Platforms []string
	// Scope selects the install target scope for every adapter. Empty means
	// the adapter's DefaultScope.
	Scope string
	// Force causes existing targets to be replaced even when the manifest
	// shows they're up-to-date.
	Force bool
	// Global installs into ~/.humblskills/skills and links every selected
	// platform's user-scope target to that canonical store.
	Global bool
	// OnEvent, when set, receives progress notifications as the run proceeds.
	// Callers that don't need progress (tests, --json, scripts) can leave it
	// nil. See events.go for Phase semantics.
	OnEvent EventSink
	// RegistryName is the name of the registry these skills are installed from,
	// recorded on each manifest entry for origin grouping + registry-aware
	// updates. Empty is fine (single-registry / legacy).
	RegistryName string
}

// Execute runs the plan: fetch each skill, verify its content hash, and place
// it into every requested target, updating the manifest in place.
func (e *Engine) Execute(reg *registry.Registry, plan []Step, opts ExecuteOpts) (Result, error) {
	var res Result
	if reg == nil {
		return res, fmt.Errorf("execute: nil registry")
	}
	if len(plan) == 0 {
		return res, nil
	}

	adapterIndex := make(map[string]adapters.Adapter, len(opts.Adapters))
	for _, a := range opts.Adapters {
		adapterIndex[a.Name] = a
	}
	for _, name := range opts.Platforms {
		if _, ok := adapterIndex[name]; !ok {
			return res, fmt.Errorf("unknown adapter %q", name)
		}
	}

	m, err := manifest.Load(e.ManifestPath)
	if err != nil {
		return res, fmt.Errorf("load manifest: %w", err)
	}

	// Wrap the caller's sink so every PhaseWarn also lands in Result.Warnings.
	// Callers without an EventSink (scripts, --json) still see warnings.
	userSink := opts.OnEvent
	opts.OnEvent = func(ev Event) {
		if ev.Phase == PhaseWarn {
			res.Warnings = append(res.Warnings, Warning{
				Skill: ev.Skill, Platform: ev.Platform, Scope: ev.Scope, Msg: ev.Msg,
			})
		}
		userSink.emit(ev)
	}

	total := countTargets(plan, opts.Platforms, opts.Global)
	opts.OnEvent.emit(Event{Phase: PhaseRunStart, Total: total})

	for _, step := range plan {
		opts.OnEvent.emit(Event{
			Phase: PhaseStepStart,
			Skill: step.Skill.Name,
			IsDep: step.IsDep,
		})
		source := reg
		if step.Skill.PinnedCommit != "" {
			snapshot := *reg
			snapshot.Source.SHA = step.Skill.PinnedCommit
			source = &snapshot
		}
		stepRes, err := e.installOne(source, step, opts, adapterIndex, m)
		if err != nil {
			opts.OnEvent.emit(Event{
				Phase: PhaseError,
				Skill: step.Skill.Name,
				Err:   err,
			})
			return res, fmt.Errorf("%s: %w", step.Skill.Name, err)
		}
		res.Results = append(res.Results, stepRes...)
	}

	if err := manifest.Save(e.ManifestPath, m); err != nil {
		opts.OnEvent.emit(Event{Phase: PhaseError, Err: err})
		return res, fmt.Errorf("save manifest: %w", err)
	}
	opts.OnEvent.emit(Event{Phase: PhaseRunDone, Total: total})
	return res, nil
}

// countTargets walks plan and totals the (skill, platform, scope) triples the
// run will visit, honouring each skill's platforms[] allow-list. Cheap, keeps
// progress denominators honest without guesswork.
func countTargets(plan []Step, platforms []string, global bool) int {
	total := 0
	for _, step := range plan {
		allow := map[string]struct{}{}
		if global || len(step.Skill.Platforms) == 0 {
			for _, p := range platforms {
				allow[p] = struct{}{}
			}
		} else {
			for _, p := range step.Skill.Platforms {
				allow[p] = struct{}{}
			}
		}
		for _, p := range platforms {
			if _, ok := allow[p]; ok {
				total++
			}
		}
	}
	return total
}

type installPending struct {
	adapter adapters.Adapter
	target  adapters.Target
	final   string
}

type installPlanTarget struct {
	pending      installPending
	out          Outcome
	orphan       string
	existingPath string
}

func (e *Engine) installOne(
	reg *registry.Registry,
	step Step,
	opts ExecuteOpts,
	adapterIndex map[string]adapters.Adapter,
	m *manifest.Manifest,
) ([]TargetResult, error) {
	skill := step.Skill

	allow := map[string]struct{}{}
	if opts.Global || len(skill.Platforms) == 0 {
		for _, p := range opts.Platforms {
			allow[p] = struct{}{}
		}
	} else {
		for _, p := range skill.Platforms {
			allow[p] = struct{}{}
		}
	}

	var pendings []installPending
	for _, p := range opts.Platforms {
		if _, ok := allow[p]; !ok {
			continue
		}
		adapter := adapterIndex[p]
		scope := opts.Scope
		if adapter.Transform == adapters.TransformZip {
			// Zip targets (claude-desktop) have one machine-wide output dir;
			// project/global scope distinctions don't apply to an upload zip.
			scope = adapter.DefaultScope
		} else if opts.Global {
			scope = "user"
		} else if scope == "" {
			scope = adapter.DefaultScope
		}
		t, err := adapter.Target(scope)
		if err != nil {
			return nil, err
		}
		final := filepath.Join(t.Path, skill.Name)
		if adapter.Transform == adapters.TransformZip {
			final = filepath.Join(t.Path, skill.Name+".zip")
		}
		pendings = append(pendings, installPending{
			adapter: adapter,
			target:  t,
			final:   final,
		})
	}
	if len(pendings) == 0 {
		return nil, nil
	}

	// The canonical store's scope follows the first real (non-zip) target;
	// zip targets are derived artifacts and shouldn't decide where the store
	// lives when mixed with filesystem platforms.
	storeScope := pendings[0].target.Scope
	for _, pg := range pendings {
		if pg.adapter.Transform != adapters.TransformZip {
			storeScope = pg.target.Scope
			break
		}
	}
	storePath, err := CanonicalSkillPath(skill.Name, storeScope, opts.Global)
	if err != nil {
		return nil, err
	}
	mode := installMode(opts.Global)

	var toWrite []installPlanTarget
	var skipped []TargetResult
	preserveSource := ""
	prevSHA := "" // the revision preserveSource was installed from, for dropping files upstream removed
	renamedFrom := ""
	for _, pg := range pendings {
		existing := m.FindOne(skill.Name, pg.adapter.Name, pg.target.Scope)
		orphan := ""
		if existing != nil && existing.Path != pg.final {
			orphan = existing.Path
		}

		targetMode := mode
		if pg.adapter.Transform == adapters.TransformZip {
			targetMode = InstallModeZip
		}
		upToDate := existing != nil &&
			existing.Version == skill.Version &&
			existing.RegistryRef == skill.DirSHA &&
			existing.Path == pg.final &&
			existing.StorePath == storePath &&
			existing.InstallMode == targetMode
		if pg.adapter.Transform == adapters.TransformZip {
			// A zip is current when the manifest matches and the file exists —
			// it's a derived artifact, not a link back to the store.
			if _, err := os.Stat(pg.final); err != nil {
				upToDate = false
			}
		} else if !targetLinksToStore(pg.final, storePath) {
			upToDate = false
		}
		if !storeHasSkill(storePath) {
			upToDate = false
		}

		existingPath := ""
		if existing != nil {
			existingPath = existing.Path
			if existing.StorePath != "" {
				preserveSource = existing.StorePath
				prevSHA = existing.SourceSHA
			} else if preserveSource == "" {
				preserveSource = existing.Path
				prevSHA = existing.SourceSHA
			}
		} else if preserveSource == "" && realDirExists(pg.final) {
			preserveSource = pg.final
		}
		// A renamed skill has no installation under its new name, so the
		// lookups above find nothing and every preserved path would be written
		// fresh - silently discarding the user's log/decisions/patterns. Fall
		// back to whatever this skill used to be called.
		if preserveSource == "" && existing == nil {
			if prev := m.FindPrevious(skill.PreviousNames, pg.adapter.Name, pg.target.Scope); prev != nil {
				if prev.StorePath != "" {
					preserveSource = prev.StorePath
				} else {
					preserveSource = prev.Path
				}
				renamedFrom = prev.Skill
			}
		}
		switch {
		case upToDate && !opts.Force:
			opts.OnEvent.emit(Event{
				Phase: PhaseTargetStart, Skill: skill.Name, IsDep: step.IsDep,
				Platform: pg.adapter.Name, Scope: pg.target.Scope,
			})
			skipped = append(skipped, TargetResult{
				Skill: skill.Name, Version: skill.Version, Platform: pg.adapter.Name, Scope: pg.target.Scope,
				Path: pg.final, StorePath: storePath, Outcome: OutcomeSkipped,
			})
			opts.OnEvent.emit(Event{
				Phase: PhaseTargetDone, Skill: skill.Name, IsDep: step.IsDep,
				Platform: pg.adapter.Name, Scope: pg.target.Scope, Outcome: OutcomeSkipped,
				Path: pg.final, Version: skill.Version, StorePath: storePath,
			})
		case upToDate && opts.Force:
			toWrite = append(toWrite, installPlanTarget{pending: pg, out: OutcomeForced, orphan: orphan, existingPath: existingPath})
		case existing != nil:
			toWrite = append(toWrite, installPlanTarget{pending: pg, out: OutcomeReplaced, orphan: orphan, existingPath: existingPath})
		default:
			toWrite = append(toWrite, installPlanTarget{pending: pg, out: OutcomeInstalled, orphan: orphan, existingPath: existingPath})
		}
	}

	// Every platform for one skill shares a single canonical store, so adding a
	// NEW platform finds that store already populated even though every
	// per-adapter lookup above missed. Without this fallback the freshly
	// fetched tree overwrites the store and silently discards the user's
	// metadata.preserve files (references/log.md and friends) — data loss with
	// --force never passed.
	if preserveSource == "" && storeHasSkill(storePath) {
		preserveSource = storePath
	}

	if len(toWrite) == 0 {
		return skipped, nil
	}

	// When the store already holds this exact registry revision, the only thing
	// these targets lack is a symlink. Refetching would rewrite a directory
	// full of live user data to arrive at content that's already there, so link
	// straight off the store and touch nothing. This is the common case for
	// "I installed a new agent and want my skills on it too".
	linkOnly := !opts.Force && storeIsCurrent(m, skill, storePath)
	if !linkOnly {
		if err := e.refreshStore(reg, skill, storePath, preserveSource, prevSHA, renamedFrom, toWrite, opts); err != nil {
			return nil, err
		}
		// Sibling targets on other platforms point at this same store, so the
		// refresh moved them to the new revision too. Leaving their manifest
		// rows behind makes `list` report a version that's no longer on disk
		// and makes `update` re-plan work that is already done. Zip targets are
		// excluded: their artifact really is stale until regenerated.
		m.RefreshStoreRevision(storePath, skill.Version, reg.Source.SHA, skill.DirSHA, InstallModeZip)
	}

	results := append([]TargetResult(nil), skipped...)
	for _, pt := range toWrite {
		opts.OnEvent.emit(Event{
			Phase: PhaseTargetStart, Skill: skill.Name, IsDep: step.IsDep,
			Platform: pt.pending.adapter.Name, Scope: pt.pending.target.Scope,
		})
		if pt.orphan != "" && pt.orphan != pt.pending.final {
			if err := os.RemoveAll(pt.orphan); err != nil {
				return nil, fmt.Errorf("clean old install %s: %w", pt.orphan, err)
			}
		}
		targetMode := mode
		out := pt.out
		if pt.pending.adapter.Transform == adapters.TransformZip {
			targetMode = InstallModeZip
			if err := WriteSkillZip(storePath, skill.Name, pt.pending.final); err != nil {
				return nil, fmt.Errorf("zip %s -> %s: %w", storePath, pt.pending.final, err)
			}
		} else {
			if err := linkStore(storePath, pt.pending.final); err != nil {
				return nil, fmt.Errorf("link %s -> %s: %w", pt.pending.final, storePath, err)
			}
			// Nothing was fetched or rewritten, so "installed"/"replaced" would
			// overstate what happened: only a symlink appeared. A zip target
			// keeps its own outcome — the archive really is new bytes on disk,
			// just derived from the store instead of downloaded.
			if linkOnly {
				out = OutcomeLinked
			}
		}
		m.Upsert(manifest.Installation{
			Skill:        skill.Name,
			Version:      skill.Version,
			Platform:     pt.pending.adapter.Name,
			Scope:        pt.pending.target.Scope,
			Path:         pt.pending.final,
			StorePath:    storePath,
			InstallMode:  targetMode,
			InstalledAt:  e.Now().UTC(),
			SourceSHA:    reg.Source.SHA,
			RegistryRef:  skill.DirSHA,
			RegistryName: opts.RegistryName,
		})
		results = append(results, TargetResult{
			Skill:     skill.Name,
			Version:   skill.Version,
			Platform:  pt.pending.adapter.Name,
			Scope:     pt.pending.target.Scope,
			Path:      pt.pending.final,
			StorePath: storePath,
			Outcome:   out,
		})
		opts.OnEvent.emit(Event{
			Phase: PhaseTargetDone, Skill: skill.Name, IsDep: step.IsDep,
			Platform: pt.pending.adapter.Name, Scope: pt.pending.target.Scope,
			Outcome: out, Path: pt.pending.final, Version: skill.Version, StorePath: storePath,
		})
	}

	// The superseded installation is only retired once the new one is fully
	// written and its data carried over. Leaving it would double-register the
	// skill with every agent runtime; removing it earlier would risk losing the
	// only copy of the user's brain data if anything above failed.
	if renamedFrom != "" {
		removed, err := e.retireRenamed(m, renamedFrom, storePath)
		if err != nil {
			return nil, err
		}
		results = append(results, removed...)
	}
	return results, nil
}

// refreshStore fetches the skill at the registry's revision, verifies its
// content hash, carries user-owned preserved paths over from preserveSource
// (unless --force), and replaces the canonical store with the result.
//
// Split out of installOne so the "store is already current" path can skip all
// of it — including the network round trip — instead of rewriting a directory
// full of live user data to reproduce content that's already on disk.
func (e *Engine) refreshStore(
	reg *registry.Registry,
	skill registry.Skill,
	storePath, preserveSource, prevSHA, renamedFrom string,
	toWrite []installPlanTarget,
	opts ExecuteOpts,
) error {
	staging := filepath.Join(e.StagingDir, skill.Name+"-"+shortSHA(reg.Source.SHA))
	if err := os.RemoveAll(staging); err != nil {
		return fmt.Errorf("clean staging: %w", err)
	}

	tarPath, err := e.Fetcher.Fetch(reg.Source.Repo, reg.Source.SHA)
	if err != nil {
		return err
	}
	if err := fetch.Extract(tarPath, skill.Path, staging); err != nil {
		return fmt.Errorf("extract: %w", err)
	}

	gotSHA, err := registry.DirSHA(staging)
	if err != nil {
		return fmt.Errorf("hash staging: %w", err)
	}
	if gotSHA != skill.DirSHA {
		return fmt.Errorf("dir_sha mismatch for %s: want %s got %s", skill.Name, skill.DirSHA, gotSHA)
	}

	writeSrc := staging
	if preserveSource != "" && !opts.Force {
		preserveList, userOwnsPreserve, err := e.preserveListForStore(skill, preserveSource, toWrite, opts)
		if err != nil {
			return err
		}
		if len(preserveList) > 0 || userOwnsPreserve {
			perStore := filepath.Join(e.StagingDir, skill.Name+"-"+shortSHA(reg.Source.SHA)+"-store")
			if err := os.RemoveAll(perStore); err != nil {
				return fmt.Errorf("clean store staging: %w", err)
			}
			defer os.RemoveAll(perStore)
			if err := fsutil.CopyTree(staging, perStore, fsutil.Options{RejectSymlinks: true}); err != nil {
				return fmt.Errorf("copy store staging: %w", err)
			}
			if len(preserveList) > 0 {
				pristine := e.pristineTree(reg, skill, prevSHA, staging, opts)
				if pristine != "" {
					defer os.RemoveAll(pristine)
				}
				if err := applyPreserve(preserveSource, perStore, pristine, preserveList); err != nil {
					return err
				}
			}
			if userOwnsPreserve {
				skillMDPath := filepath.Join(perStore, "SKILL.md")
				if err := mergePreserveIntoSkillMD(skillMDPath, preserveList); err != nil {
					return fmt.Errorf("merge preserve into SKILL.md: %w", err)
				}
			}
			writeSrc = perStore
			if renamedFrom != "" {
				opts.OnEvent.emit(Event{
					Phase: PhaseWarn, Skill: skill.Name,
					Msg: fmt.Sprintf("renamed from %s — carried over preserved data (%s)",
						renamedFrom, strings.Join(preserveList, ", ")),
				})
			}
		}
	}

	if err := replaceDir(writeSrc, storePath); err != nil {
		return fmt.Errorf("place canonical store %s: %w", storePath, err)
	}
	return nil
}

// pristineTree extracts the skill as shipped at prevSHA, so the preserve merge
// can tell files upstream removed from files the user wrote. "" (keep every
// user file, the old behavior) when there is no usable previous revision.
func (e *Engine) pristineTree(reg *registry.Registry, skill registry.Skill, prevSHA, staging string, opts ExecuteOpts) string {
	if prevSHA == "" || prevSHA == reg.Source.SHA {
		return ""
	}
	dir := staging + "-prev"
	tarPath, err := e.Fetcher.Fetch(reg.Source.Repo, prevSHA)
	if err == nil {
		_ = os.RemoveAll(dir)
		err = fetch.Extract(tarPath, skill.Path, dir)
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		opts.OnEvent.emit(Event{Phase: PhaseWarn, Skill: skill.Name,
			Msg: fmt.Sprintf("previous revision %s unavailable (%v); files it shipped that were since removed are kept", shortSHA(prevSHA), err)})
		return ""
	}
	return dir
}

// storeHasSkill reports whether storePath holds a real skill (its SKILL.md is
// readable). Used both to invalidate an up-to-date claim the manifest makes
// about a store that's gone, and to decide that a store is worth preserving
// from before it gets replaced.
func storeHasSkill(storePath string) bool {
	_, err := os.Stat(filepath.Join(storePath, "SKILL.md"))
	return err == nil
}

// storeIsCurrent reports whether the canonical store already holds this exact
// registry revision, according to any manifest entry pointing at it — on any
// platform, which is what makes "add a platform" a no-fetch operation.
//
// Content hashing deliberately isn't used: a store carrying preserved user
// edits legitimately differs from the registry's dir_sha, so hashing would
// report drift forever and refetch on every run.
func storeIsCurrent(m *manifest.Manifest, skill registry.Skill, storePath string) bool {
	if !storeHasSkill(storePath) {
		return false
	}
	for _, inst := range m.Installations {
		if inst.Skill == skill.Name && inst.StorePath == storePath &&
			inst.Version == skill.Version && inst.RegistryRef == skill.DirSHA {
			return true
		}
	}
	return false
}

// retireRenamed removes installations published under a superseded name after
// the renamed skill has been installed and its preserved data carried forward.
// The canonical store is only deleted when nothing else references it.
func (e *Engine) retireRenamed(m *manifest.Manifest, oldName, newStorePath string) ([]TargetResult, error) {
	var out []TargetResult
	stores := map[string]struct{}{}
	for _, inst := range m.FindAll(oldName) {
		if inst.StorePath != "" && inst.StorePath != newStorePath {
			stores[inst.StorePath] = struct{}{}
		}
		if err := os.RemoveAll(inst.Path); err != nil {
			return out, fmt.Errorf("retire renamed %s: %w", inst.Path, err)
		}
		out = append(out, TargetResult{
			Skill: inst.Skill, Platform: inst.Platform, Scope: inst.Scope,
			Path: inst.Path, Outcome: "removed",
		})
	}
	m.Remove(oldName)
	for store := range stores {
		if !manifestReferencesStore(m, store) {
			if err := os.RemoveAll(store); err != nil {
				return out, fmt.Errorf("retire renamed store %s: %w", store, err)
			}
		}
	}
	return out, nil
}

func (e *Engine) preserveListForStore(
	skill registry.Skill,
	preserveSource string,
	targets []installPlanTarget,
	opts ExecuteOpts,
) ([]string, bool, error) {
	if local, ok, reason := loadLocalPreserve(preserveSource); ok {
		return local, true, nil
	} else {
		for _, pt := range targets {
			opts.OnEvent.emit(Event{
				Phase: PhaseWarn, Skill: skill.Name,
				Platform: pt.pending.adapter.Name, Scope: pt.pending.target.Scope,
				Msg: fmt.Sprintf("local preserve unreadable (%s); falling back to registry list", reason),
			})
		}
	}
	return skill.Preserve, false, nil
}

func targetLinksToStore(targetPath, storePath string) bool {
	link, err := os.Readlink(targetPath)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(link) {
		link = filepath.Join(filepath.Dir(targetPath), link)
	}
	return filepath.Clean(link) == filepath.Clean(storePath)
}

func realDirExists(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	return info.IsDir()
}

func linkStore(storePath, targetPath string) error {
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return err
	}
	if err := os.RemoveAll(targetPath); err != nil {
		return err
	}
	return os.Symlink(storePath, targetPath)
}

// Uninstall removes every on-disk target for skill and deletes its manifest
// entries. Missing directories are tolerated — the manifest is still cleaned
// up so subsequent installs are idempotent.
func (e *Engine) Uninstall(skill string) ([]TargetResult, error) {
	m, err := manifest.Load(e.ManifestPath)
	if err != nil {
		return nil, fmt.Errorf("load manifest: %w", err)
	}
	entries := m.FindAll(skill)
	if len(entries) == 0 {
		return nil, nil
	}
	var results []TargetResult
	storeRefs := map[string]struct{}{}
	for _, inst := range entries {
		if inst.StorePath != "" {
			storeRefs[inst.StorePath] = struct{}{}
		}
		if err := os.RemoveAll(inst.Path); err != nil {
			return results, fmt.Errorf("remove %s: %w", inst.Path, err)
		}
		results = append(results, TargetResult{
			Skill: inst.Skill, Platform: inst.Platform, Scope: inst.Scope,
			Path: inst.Path, Outcome: "removed",
		})
	}
	m.Remove(skill)
	for storePath := range storeRefs {
		if !manifestReferencesStore(m, storePath) {
			if err := os.RemoveAll(storePath); err != nil {
				return results, fmt.Errorf("remove canonical store %s: %w", storePath, err)
			}
		}
	}
	if err := manifest.Save(e.ManifestPath, m); err != nil {
		return results, fmt.Errorf("save manifest: %w", err)
	}
	return results, nil
}

func manifestReferencesStore(m *manifest.Manifest, storePath string) bool {
	for _, inst := range m.Installations {
		if inst.StorePath == storePath {
			return true
		}
	}
	return false
}

// replaceDir copies src to dst, replacing dst if it already exists. The copy
// is recursive; we do not attempt true atomicity across the rename.
func replaceDir(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	return fsutil.CopyTree(src, dst, fsutil.Options{RejectSymlinks: true})
}

func copyFile(src, dst string, mode os.FileMode) error {
	if mode == 0 {
		mode = 0o644
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
