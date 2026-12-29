package cli

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	iofs "io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/grunclepug/arcus/internal/history"
	"github.com/grunclepug/arcus/internal/host"
	"github.com/grunclepug/arcus/internal/module"
	"github.com/grunclepug/arcus/internal/plan"
	"github.com/grunclepug/arcus/internal/profile"
	"github.com/grunclepug/arcus/internal/state"
)

const (
	jsonSchemaVersion = 1
	standardArcusBin  = "/usr/local/bin/arcus"
)

type hostListsJSON struct {
	Profiles []string `json:"profiles"`
	Modules  []string `json:"modules"`
}

type hostFileJSON struct {
	Exists   bool     `json:"exists"`
	Path     string   `json:"path"`
	Profiles []string `json:"profiles"`
	Modules  []string `json:"modules"`
}

type profileJSON struct {
	Name    string   `json:"name"`
	On      bool     `json:"on"`
	Modules []string `json:"modules"`
}

type moduleJSON struct {
	Name        string   `json:"name"`
	Category    string   `json:"category"`
	Status      string   `json:"status"` // on | off | missing
	Rank        int      `json:"rank"`
	Via         string   `json:"via"`
	Files       []string `json:"files"`
	Requires    []string `json:"requires"`
	Description string   `json:"description,omitempty"`
}

type stepJSON struct {
	Stage       int      `json:"stage"`
	StageName   string   `json:"stage_name"`
	Root        bool     `json:"root"`
	Op          string   `json:"op"`
	Module      string   `json:"module,omitempty"`
	Names       []string `json:"names,omitempty"`
	Kept        []string `json:"kept,omitempty"`
	Now         bool     `json:"now,omitempty"`
	Changes     []string `json:"changes,omitempty"`
	Description string   `json:"description"`
}

type planSummaryJSON struct {
	PlanHash            string      `json:"plan_hash,omitempty"`
	StepsHash           string      `json:"steps_hash,omitempty"`
	RequiresInteractive bool        `json:"requires_interactive"`
	InteractiveReasons  []string    `json:"interactive_reasons,omitempty"`
	ReviewReasons       []string    `json:"review_reasons,omitempty"`
	Steps               []stepJSON  `json:"steps"`
	Diffs               []DiffEntry `json:"diffs,omitempty"`
	Notes               []string    `json:"notes,omitempty"`
	HoldError           string      `json:"hold_error,omitempty"`
	Error               string      `json:"error,omitempty"`
}

type doctorSummaryJSON struct {
	Issues     int    `json:"issues"`
	Repairable int    `json:"repairable"`
	Output     string `json:"output"`
	Error      string `json:"error,omitempty"`
}

type historyEntryJSON struct {
	Hash         string    `json:"hash"`
	ShortHash    string    `json:"short_hash"`
	Time         time.Time `json:"time"`
	Subject      string    `json:"subject"`
	DotCommit    string    `json:"dot_commit,omitempty"`
	DotDirty     bool      `json:"dot_dirty,omitempty"`
	ArcusVersion string    `json:"arcus_version,omitempty"`
}

type statusJSON struct {
	SchemaVersion int                `json:"schema_version"`
	ArcusVersion  string             `json:"arcus_version"`
	Exe           string             `json:"exe,omitempty"`
	Hostname      string             `json:"hostname,omitempty"`
	OSBackend     string             `json:"os_backend,omitempty"`
	Busy          bool               `json:"busy"`
	SudoProbed    bool               `json:"sudo_probed"`
	SudoReady     bool               `json:"sudo_ready"`
	ConfigDir     string             `json:"config_dir,omitempty"`
	StateDir      string             `json:"state_dir,omitempty"`
	Dot           history.DotStatus  `json:"dot"`
	HostFile      hostFileJSON       `json:"host_file"`
	Profiles      []profileJSON      `json:"profiles"`
	Modules       []moduleJSON       `json:"modules"`
	Plan          planSummaryJSON    `json:"plan"`
	Doctor        doctorSummaryJSON  `json:"doctor"`
	History       []historyEntryJSON `json:"history"`
}

type previewJSON struct {
	SchemaVersion       int               `json:"schema_version"`
	Action              string            `json:"action"`
	Target              string            `json:"target,omitempty"`
	Force               bool              `json:"force"`
	RollbackRev         string            `json:"rollback_rev,omitempty"`
	PlanHash            string            `json:"plan_hash"`
	StepsHash           string            `json:"steps_hash"`
	RequiresInteractive bool              `json:"requires_interactive"`
	InteractiveReasons  []string          `json:"interactive_reasons,omitempty"`
	ReviewReasons       []string          `json:"review_reasons,omitempty"`
	Dot                 history.DotStatus `json:"dot"`
	HostBefore          hostListsJSON     `json:"host_before"`
	HostAfter           hostListsJSON     `json:"host_after"`
	HostChanges         []string          `json:"host_changes"`
	Steps               []stepJSON        `json:"steps"`
	Diffs               []DiffEntry       `json:"diffs,omitempty"`
	Notes               []string          `json:"notes,omitempty"`
}

type planDigestInput struct {
	Action         string
	Force          bool
	RecreateHost   bool
	RollbackRev    string
	BeforeProfiles []string
	BeforeModules  []string
	AfterProfiles  []string
	AfterModules   []string
	Dot            history.DotStatus
	Input          plan.Input
	Steps          []plan.Step
}

// canonicalPlanDigest is serialized deterministically into SHA-256 hex for --plan-hash.
type canonicalPlanDigest struct {
	Version          int               `json:"version"`
	Action           string            `json:"action"`
	Force            bool              `json:"force"`
	RecreateHost     bool              `json:"recreate_host"`
	RollbackRev      string            `json:"rollback_rev"`
	BeforeProfiles   []string          `json:"before_profiles"`
	BeforeModules    []string          `json:"before_modules"`
	AfterProfiles    []string          `json:"after_profiles"`
	AfterModules     []string          `json:"after_modules"`
	DotTracked       bool              `json:"dot_tracked"`
	DotCommit        string            `json:"dot_commit"`
	DotDirty         bool              `json:"dot_dirty"`
	UserLayerDigests map[string]string `json:"user_layer_digests"`
	AppImageHashes   map[string]string `json:"appimage_hashes"`
	StepsHash        string            `json:"steps_hash"`
}

func (a *app) computePlanDigest(in planDigestInput) (planHash, stepsHash string, err error) {
	stepsHash = plan.Hash(in.Steps)

	userDigests := make(map[string]string)
	appHashes := make(map[string]string)
	for _, name := range in.Input.Desired {
		m := in.Input.Modules[name]
		if m == nil {
			continue
		}
		homeDir := filepath.Join(m.Dir, "home")
		if info, statErr := os.Lstat(homeDir); statErr == nil && info.IsDir() {
			d, derr := hashHomeTree(homeDir)
			if derr != nil {
				return "", "", fmt.Errorf("hashing home tree of %s: %w", name, derr)
			}
			userDigests[name] = d
		}
		for _, p := range m.AppImagePaths() {
			if img, ok := m.AppImageAt(p); ok {
				appHashes[p] = img.SHA256
			}
		}
	}

	payload := canonicalPlanDigest{
		Version:          1,
		Action:           in.Action,
		Force:            in.Force,
		RecreateHost:     in.RecreateHost,
		RollbackRev:      in.RollbackRev,
		BeforeProfiles:   nonNilStrings(in.BeforeProfiles),
		BeforeModules:    nonNilStrings(in.BeforeModules),
		AfterProfiles:    nonNilStrings(in.AfterProfiles),
		AfterModules:     nonNilStrings(in.AfterModules),
		DotTracked:       in.Dot.Tracked,
		DotCommit:        in.Dot.Commit,
		DotDirty:         in.Dot.Dirty,
		UserLayerDigests: userDigests,
		AppImageHashes:   appHashes,
		StepsHash:        stepsHash,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", "", fmt.Errorf("encoding plan digest: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), stepsHash, nil
}

// hashHomeTree computes a deterministic SHA-256 over a module's home/ tree
// using os.Lstat without ever following symlinks. Regular files bind
// (relPath, mode, sha256(bytes)); symlinks bind (relPath, "symlink", target).
func hashHomeTree(root string) (string, error) {
	type record struct {
		rel   string
		kind  string
		mode  uint32
		value string
	}
	var recs []record

	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, de := range entries {
			full := filepath.Join(dir, de.Name())
			info, err := os.Lstat(full)
			if err != nil {
				return err
			}
			// Match internal/layer.walkTree: skip only __pycache__ directories,
			// never regular files or symlinks with that name.
			if info.IsDir() && de.Name() == "__pycache__" {
				continue
			}
			rel, err := filepath.Rel(root, full)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			mode := info.Mode()
			switch {
			case mode&os.ModeSymlink != 0:
				target, err := os.Readlink(full)
				if err != nil {
					return err
				}
				recs = append(recs, record{rel: rel, kind: "symlink", value: target})
			case mode.IsDir():
				if err := walk(full); err != nil {
					return err
				}
			case mode.IsRegular():
				data, err := os.ReadFile(full)
				if err != nil {
					return err
				}
				sum := sha256.Sum256(data)
				recs = append(recs, record{
					rel:   rel,
					kind:  "file",
					mode:  uint32(mode.Perm()),
					value: hex.EncodeToString(sum[:]),
				})
			}
		}
		return nil
	}
	if err := walk(root); err != nil {
		return "", err
	}
	slices.SortFunc(recs, func(a, b record) int { return cmp.Compare(a.rel, b.rel) })

	h := sha256.New()
	for _, r := range recs {
		fmt.Fprintf(h, "%s\x00%s\x00%04o\x00%s\n", r.rel, r.kind, r.mode, r.value)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// interactiveReasons reports why steps cannot execute unattended over --non-interactive.
func interactiveReasons(steps []plan.Step) []string {
	var reasons []string
	seen := map[string]bool{}
	add := func(msg string) {
		if !seen[msg] {
			seen[msg] = true
			reasons = append(reasons, msg)
		}
	}
	for _, s := range steps {
		switch {
		case s.Stage == plan.AURInstall && s.Op == plan.Install:
			add("AUR installs require an interactive helper")
		case s.Stage == plan.AURRemove && s.Op == plan.Remove:
			add("AUR removals/marks require an interactive helper")
		}
	}
	return reasons
}

func rootProbeArgs(stage plan.Stage) []string {
	return rootArgs("stage", strconv.Itoa(int(stage)), "probe")
}

// probeRootStage runs the injected sudoProbe (or falls back to a.sudo -probe
// for in-process test harnesses that only hook a.sudo).
func (a *app) probeRootStage(stage plan.Stage) error {
	if a.sudoProbe != nil {
		return a.sudoProbe(stage)
	}
	if a.sudo != nil {
		return a.sudo(rootProbeArgs(stage))
	}
	return a.execSudoProbe(stage)
}

func (a *app) preflightRootStages(steps []plan.Step) error {
	seen := map[plan.Stage]bool{}
	for _, s := range steps {
		if !s.Stage.Root() || seen[s.Stage] {
			continue
		}
		seen[s.Stage] = true
		if err := a.probeRootStage(s.Stage); err != nil {
			return fmt.Errorf("root preflight failed before any changes: %w", err)
		}
	}
	return nil
}

// cmdStatus emits a single-pass offline machine snapshot suitable for fleet
// controllers (with --json) or quick inspection.
func (a *app) cmdStatus(args []string) error {
	var o opts
	fs := a.flags("status", &o, false, false)
	fs.BoolVar(&o.jsonOut, "json", false, "emit machine-readable JSON")
	fs.BoolVar(&o.probe, "probe-sudo", false, "verify passwordless sudo for root stages")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: arcus status [--json] [--probe-sudo]")
	}

	a.releases = "" // always offline
	a.noLocalExec = true

	out := statusJSON{
		SchemaVersion: jsonSchemaVersion,
		ArcusVersion:  a.version,
		Profiles:      []profileJSON{},
		Modules:       []moduleJSON{},
		Plan:          planSummaryJSON{Steps: []stepJSON{}},
		History:       []historyEntryJSON{},
	}
	if a.hostname != nil {
		if h, err := a.hostname(); err == nil {
			out.Hostname = h
		}
	}
	if exe, err := a.binaryPath(); err == nil {
		if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil && resolved != "" {
			exe = resolved
		}
		out.Exe = exe
	}

	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	a.paths = paths
	out.ConfigDir = paths.Config
	out.StateDir = paths.UserState

	lock, err := a.lockUser(false)
	if err != nil {
		if errors.Is(err, state.ErrBusy) {
			out.Busy = true
			if o.jsonOut {
				return a.writeJSON(out)
			}
			fmt.Fprintln(a.stdout, "busy: another arcus process is running")
			return nil
		}
		return err
	}
	defer lock.Close()

	if err := a.loadPaths(paths); err != nil {
		return err
	}
	out.OSBackend = a.packages.Name()

	if a.history {
		out.Dot = (history.Git{Euid: a.euid}).DotInfo(a.paths.Config)
	}
	if o.probe {
		out.SudoProbed = true
		if out.Exe == standardArcusBin {
			out.SudoReady = a.probeRootStage(plan.SystemTeardown) == nil
		}
	}

	hostPath, hpErr := a.hostPath()
	f := &host.File{Path: hostPath}
	out.HostFile = hostFileJSON{Path: hostPath, Profiles: []string{}, Modules: []string{}}
	var hostLoadErr error
	if hpErr != nil {
		hostLoadErr = hpErr
	} else {
		loaded, lerr := host.Load(hostPath)
		switch {
		case errors.Is(lerr, iofs.ErrNotExist):
			out.HostFile.Exists = false
		case lerr != nil:
			hostLoadErr = lerr
		default:
			f = loaded
			out.HostFile.Exists = true
			out.HostFile.Profiles = nonNilStrings(f.Profiles)
			out.HostFile.Modules = nonNilStrings(f.Modules)
		}
	}

	selected, via, expandErr := a.profiles.Expand(f.Profiles, f.Modules)
	desired, resolveErr := a.modules.Resolve(selected)
	if resolveErr != nil {
		desired = selected
	}

	for _, name := range slices.Sorted(maps.Keys(a.profiles)) {
		out.Profiles = append(out.Profiles, profileJSON{
			Name:    name,
			On:      slices.Contains(f.Profiles, name),
			Modules: nonNilStrings(a.profiles[name].Modules),
		})
	}

	layers := map[string][]string{}
	for _, h := range []*half{a.userHalf(), a.systemHalf()} {
		if st, serr := h.loadState(); serr == nil {
			for _, name := range st.Modules {
				layers[name] = append(layers[name], h.layer.Subdir)
			}
		}
	}
	modNames := slices.Collect(maps.Keys(a.modules))
	for name := range layers {
		if a.modules[name] == nil {
			modNames = append(modNames, name)
		}
	}
	catOf := func(name string) string {
		if m := a.modules[name]; m != nil {
			return m.Category
		}
		return ""
	}
	slices.SortFunc(modNames, func(x, y string) int {
		return cmp.Or(module.CompareCategories(catOf(x), catOf(y)), cmp.Compare(x, y))
	})
	for _, name := range modNames {
		m := a.modules[name]
		mj := moduleJSON{
			Name:     name,
			Category: catOf(name),
			Status:   "off",
			Files:    nonNilStrings(layers[name]),
			Requires: []string{},
		}
		if m == nil {
			mj.Status = "missing"
		} else {
			mj.Requires = nonNilStrings(m.Requires)
			mj.Description = m.Description
		}
		if i := slices.Index(desired, name); i >= 0 {
			mj.Status = "on"
			mj.Rank = i + 1
			switch p, ok := via[name]; {
			case !ok:
				mj.Via = "requires"
			case p == profile.Host:
				mj.Via = "host"
			default:
				mj.Via = p
			}
		}
		out.Modules = append(out.Modules, mj)
	}

	// Check for interrupted restacks and renames, plan once, and reuse steps inside offline doctor.
	holdErr := a.checkInterrupted()

	var plannedInput plan.Input
	var plannedSteps []plan.Step
	var hasPlan bool
	switch {
	case hostLoadErr != nil:
		out.Plan.Error = hostLoadErr.Error()
	case !out.HostFile.Exists:
		out.Plan.Error = fmt.Sprintf("no host file at %s", hostPath)
	case holdErr != nil:
		out.Plan.HoldError = holdErr.Error()
	case expandErr != nil:
		out.Plan.Error = expandErr.Error()
	case resolveErr != nil:
		out.Plan.Error = resolveErr.Error()
	default:
		in, ierr := a.selection(f)
		if ierr != nil {
			out.Plan.Error = ierr.Error()
		} else {
			var notes []string
			steps, perr := a.plan(in, false, func(n string) { notes = append(notes, n) })
			if perr != nil {
				out.Plan.Error = perr.Error()
			} else {
				plannedInput, plannedSteps, hasPlan = in, steps, true
				digest, sh, derr := a.computePlanDigest(planDigestInput{
					Action:         "apply",
					BeforeProfiles: f.Profiles,
					BeforeModules:  f.Modules,
					AfterProfiles:  f.Profiles,
					AfterModules:   f.Modules,
					Dot:            out.Dot,
					Input:          in,
					Steps:          steps,
				})
				if derr != nil {
					out.Plan.Error = derr.Error()
				} else {
					reasons := interactiveReasons(steps)
					reviewReasons := plan.ReviewReasons(steps, in, a.paths.Home, a.root)
					out.Plan = planSummaryJSON{
						PlanHash:            digest,
						StepsHash:           sh,
						RequiresInteractive: len(reasons) > 0,
						InteractiveReasons:  reasons,
						ReviewReasons:       reviewReasons,
						Steps:               formatStepsJSON(steps),
						Diffs:               a.collectPlanDiffs(steps),
						Notes:               nonNilStrings(notes),
					}
				}
			}
		}
	}

	// Offline doctor reusing the already-computed plan steps.
	var docBuf bytes.Buffer
	ur := a.auditHalf(a.userHalf(), &docBuf)
	sr := a.auditHalf(a.systemHalf(), &docBuf)
	r := &report{w: &docBuf}
	fmt.Fprintln(&docBuf, "Host file:")
	if hasPlan {
		a.doctorHostWithPlan(plannedInput, plannedSteps, r)
	} else if out.Plan.HoldError != "" {
		r.problem("%s", out.Plan.HoldError)
	} else if out.Plan.Error != "" {
		r.problem("%s", out.Plan.Error)
	}
	fmt.Fprintln(&docBuf, "Machine:")
	a.doctorMachine(&o, r)
	fmt.Fprintln(&docBuf, "History:")
	a.doctorHistory(r, nil)
	out.Doctor = doctorSummaryJSON{
		Issues:     ur.issues + sr.issues + r.issues,
		Repairable: ur.repairable + sr.repairable + r.repairable,
		Output:     strings.TrimSpace(docBuf.String()),
	}

	// Latest 10 state history entries.
	if a.history {
		if repo, ok, herr := a.historyRepo("history"); herr == nil && ok {
			if entries, lerr := repo.Log(10); lerr == nil {
				for _, e := range entries {
					dc, dd := dotOf(e.Dot)
					short := e.Hash
					if len(short) > 7 {
						short = short[:7]
					}
					out.History = append(out.History, historyEntryJSON{
						Hash:         e.Hash,
						ShortHash:    short,
						Time:         e.Time,
						Subject:      e.Subject,
						DotCommit:    dc,
						DotDirty:     dd,
						ArcusVersion: e.Arcus,
					})
				}
			}
		}
	}

	if o.jsonOut {
		return a.writeJSON(out)
	}
	fmt.Fprintf(a.stdout, "arcus %s (%s) on %s\n", out.ArcusVersion, out.OSBackend, out.Hostname)
	if out.Dot.Tracked {
		dirty := ""
		if out.Dot.Dirty {
			dirty = " (dirty)"
		}
		fmt.Fprintf(a.stdout, "dot: %s %s%s\n", out.Dot.Branch, out.Dot.Commit[:min(7, len(out.Dot.Commit))], dirty)
	}
	if msg := cmp.Or(out.Plan.HoldError, out.Plan.Error); msg != "" {
		fmt.Fprintf(a.stdout, "plan: %s\ndoctor: %d issue(s)\n", sanitizeTerminal(msg), out.Doctor.Issues)
		return nil
	}
	fmt.Fprintf(a.stdout, "plan: %d step(s), doctor: %d issue(s)\n", len(out.Plan.Steps), out.Doctor.Issues)
	return nil
}

func (a *app) writeJSON(v any) error {
	enc := json.NewEncoder(a.stdout)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func formatStepsJSON(steps []plan.Step) []stepJSON {
	out := make([]stepJSON, 0, len(steps))
	for _, s := range steps {
		out = append(out, stepJSON{
			Stage:       int(s.Stage),
			StageName:   s.Stage.Name(),
			Root:        s.Stage.Root(),
			Op:          s.Op,
			Module:      s.Module,
			Names:       s.Names,
			Kept:        s.Kept,
			Now:         s.Now,
			Changes:     s.Changes,
			Description: describe(s),
		})
	}
	return out
}

func hostChangeSummary(beforeP, beforeM, afterP, afterM, extra []string) []string {
	var lines []string
	for _, pair := range []struct {
		kind     string
		now, old []string
	}{{"profile", beforeP, afterP}, {"module", beforeM, afterM}} {
		for _, n := range pair.now {
			if !slices.Contains(pair.old, n) {
				lines = append(lines, fmt.Sprintf("- %s %s", pair.kind, n))
			}
		}
		for _, n := range pair.old {
			if !slices.Contains(pair.now, n) {
				lines = append(lines, fmt.Sprintf("+ %s %s", pair.kind, n))
			}
		}
	}
	for _, e := range extra {
		if !slices.Contains(lines, e) {
			lines = append(lines, e)
		}
	}
	if lines == nil {
		return []string{}
	}
	return lines
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
