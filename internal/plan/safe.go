package plan

import (
	"fmt"
	iofs "io/fs"
	"os"
	"path/filepath"
	"strings"
)

// SensitivePath reports whether hostPath targets a privilege or login-critical
// file where a bad edit under parallel fleet updates could cause lockout.
func SensitivePath(hostPath, root, home string) bool {
	if hostPath == "" {
		return false
	}
	clean := filepath.ToSlash(filepath.Clean(hostPath))

	// Normalize against test/chroot root prefix so /tmp/.../etc/sudoers.d/x
	// maps to /etc/sudoers.d/x.
	sysPath := clean
	if root != "" && root != "/" {
		cleanRoot := strings.TrimRight(filepath.ToSlash(filepath.Clean(root)), "/")
		if rel, ok := strings.CutPrefix(clean, cleanRoot+"/"); ok {
			sysPath = "/" + rel
		}
	}
	switch {
	case sysPath == "/etc/sudoers" || strings.HasPrefix(sysPath, "/etc/sudoers.d/"):
		return true
	case sysPath == "/etc/pam.d" || strings.HasPrefix(sysPath, "/etc/pam.d/"):
		return true
	case sysPath == "/etc/ssh/sshd_config" || strings.HasPrefix(sysPath, "/etc/ssh/sshd_config.d/"):
		return true
	}

	if home != "" {
		cleanHome := strings.TrimRight(filepath.ToSlash(filepath.Clean(home)), "/")
		if rel, ok := strings.CutPrefix(clean, cleanHome+"/"); ok {
			if rel == ".ssh/authorized_keys" {
				return true
			}
		}
	}
	return strings.HasSuffix(clean, "/.ssh/authorized_keys")
}

// ReviewReasons classifies steps against a default-deny allowlist of routine,
// non-destructive operations safe for unattended --safe-dot-rev execution.
// Any returned reason means the plan must not auto-apply (all-or-nothing).
func ReviewReasons(steps []Step, in Input, home, root string) []string {
	var reasons []string
	seen := map[string]bool{}
	add := func(msg string) {
		if !seen[msg] {
			seen[msg] = true
			reasons = append(reasons, msg)
		}
	}

	for _, s := range steps {
		switch s.Op {
		case Install:
			if s.Stage != Packages {
				add(fmt.Sprintf("%s in %s requires review", s.Op, s.Stage.Name()))
			}
		case BuildLocal, InstallLocal, Adopt, HandOver, MarkAdopted, MarkExplicit, Enable, ReEnable, Join, InstallAppImage:
			// Routine additive/update operations.
		case Mkdir:
			for _, name := range s.Names {
				if SensitivePath(resolveHomeOrAbs(name, home), root, home) {
					add("touches sensitive path: " + name)
				}
			}
		case Link:
			for _, spec := range s.Names {
				dst := linkDest(spec)
				if SensitivePath(resolveHomeOrAbs(dst, home), root, home) {
					add("touches sensitive path: " + dst)
				}
			}
		case LayerOn:
			checkLayerChanges(s, root, home, false, add)
			checkModuleLayerSensitivePaths(s, in, root, home, add)
		case Restack:
			checkLayerChanges(s, root, home, true, add)
		case Remove, RemoveLocal, RemoveConflicting:
			add(fmt.Sprintf("removes packages (%s)", strings.Join(s.Names, ", ")))
		case LayerOff:
			add(fmt.Sprintf("turns off layer %s", s.Module))
		case Disable:
			add(fmt.Sprintf("disables units (%s)", strings.Join(s.Names, ", ")))
		case Unwant:
			add(fmt.Sprintf("removes unit links (%s)", strings.Join(s.Names, ", ")))
		case Leave:
			add(fmt.Sprintf("removes user from groups (%s)", strings.Join(s.Names, ", ")))
		case Rmdir, Unlink, RemoveAppImage:
			add(fmt.Sprintf("destructive home operation %s (%s)", s.Op, strings.Join(s.Names, ", ")))
		default:
			add(fmt.Sprintf("operation %q in %s requires review", s.Op, s.Stage.Name()))
		}
	}
	return reasons
}

func checkLayerChanges(s Step, root, home string, rejectRemovals bool, add func(string)) {
	for _, c := range s.Changes {
		switch {
		case strings.HasPrefix(c, "! "):
			p := extractChangePath(c[2:])
			if SensitivePath(p, root, home) {
				add("touches sensitive path: " + p)
			} else {
				add("replaces existing file: " + p)
			}
		case strings.HasPrefix(c, "- "):
			p := extractChangePath(c[2:])
			if SensitivePath(p, root, home) {
				add("touches sensitive path: " + p)
			} else if rejectRemovals {
				add("removes managed file: " + p)
			}
		case strings.HasPrefix(c, "+ ") || strings.HasPrefix(c, "~ "):
			p := extractChangePath(c[2:])
			if SensitivePath(p, root, home) {
				add("touches sensitive path: " + p)
			}
		}
	}
}

func checkModuleLayerSensitivePaths(s Step, in Input, root, home string, add func(string)) {
	m := in.Modules[s.Module]
	if m == nil {
		return
	}
	sub := "home"
	base := home
	if s.Stage == SystemSetup {
		sub = "system"
		base = root
		if base == "" {
			base = "/"
		}
	}
	tree := filepath.Join(m.Dir, sub)
	if info, err := os.Lstat(tree); err != nil || !info.IsDir() {
		return
	}
	_ = filepath.WalkDir(tree, func(p string, d iofs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(tree, p)
		if rerr != nil {
			return nil
		}
		target := filepath.Join(base, rel)
		if SensitivePath(target, root, home) {
			add("touches sensitive path: " + target)
		}
		return nil
	})
}

func extractChangePath(raw string) string {
	raw = strings.TrimSpace(raw)
	if p, _, ok := strings.Cut(raw, " (kept as "); ok {
		return strings.TrimSpace(p)
	}
	if p, _, ok := strings.Cut(raw, " ("); ok {
		return strings.TrimSpace(p)
	}
	return raw
}

func linkDest(spec string) string {
	if dst, _, ok := strings.Cut(spec, " → "); ok {
		return strings.TrimSpace(dst)
	}
	if dst, _, ok := strings.Cut(spec, " -> "); ok {
		return strings.TrimSpace(dst)
	}
	return strings.TrimSpace(spec)
}

func resolveHomeOrAbs(p, home string) string {
	if filepath.IsAbs(p) || home == "" {
		return p
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return filepath.Join(home, p)
}
