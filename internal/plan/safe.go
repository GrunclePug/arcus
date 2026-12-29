package plan

import (
	"fmt"
	iofs "io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/grunclepug/arcus/internal/module"
	"github.com/grunclepug/arcus/internal/state"
)

// SensitivePath reports whether hostPath targets a privilege or login-critical
// file where a bad edit under parallel fleet updates could cause lockout.
func SensitivePath(hostPath, root, home string) bool {
	if hostPath == "" {
		return false
	}
	clean := filepath.ToSlash(filepath.Clean(hostPath))
	sysPath := underRoot(clean, root)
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

// underRoot returns a cleaned host path as it is below a test or chroot root, so
// /tmp/.../etc/sudoers.d/x is /etc/sudoers.d/x.
func underRoot(clean, root string) string {
	if root != "" && root != "/" {
		cleanRoot := strings.TrimRight(filepath.ToSlash(filepath.Clean(root)), "/")
		if rel, ok := strings.CutPrefix(clean, cleanRoot+"/"); ok {
			return "/" + rel
		}
	}
	return clean
}

// decidesLogin reports whether a file or link at host decides who can log in or
// use sudo: besides every SensitivePath, a link in place of a directory of them,
// such as ~/.ssh, and the account files.
func decidesLogin(host, root, home string) bool {
	for _, below := range []string{"", "authorized_keys", "sshd_config", "any"} {
		if SensitivePath(filepath.Join(host, below), root, home) {
			return true
		}
	}
	switch underRoot(filepath.Clean(host), root) {
	case "/etc/passwd", "/etc/shadow", "/etc/group", "/etc/gshadow":
		return true
	}
	return false
}

// loginPaths returns those paths of a link or AppImage step that decide who can
// log in or use sudo. What a layer step changes is in its Sensitive.
func loginPaths(s Step, root, home string) []string {
	var found []string
	for _, p := range s.Names {
		switch {
		case s.Op == Link || s.Op == Unlink:
			p, _, _ = module.SplitLink(p)
		case s.Op == InstallAppImage || s.Op == Adopt && s.Of == state.HomeAppImages:
		default:
			return nil
		}
		if decidesLogin(resolveHomeOrAbs(p, home), root, home) {
			found = append(found, p)
		}
	}
	return found
}

// touchesSensitive starts the reasons of ReviewReasons about a path that decides
// who can log in or use sudo.
const touchesSensitive = "touches sensitive path: "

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
		for _, p := range slices.Concat(s.Sensitive, loginPaths(s, root, home)) {
			add(touchesSensitive + p)
		}
		switch s.Op {
		case Install:
			if s.Stage != Packages {
				add(fmt.Sprintf("%s in %s requires review", s.Op, s.Stage.Name()))
			}
		case BuildLocal, InstallLocal, Adopt, HandOver, MarkAdopted, MarkExplicit, Enable, ReEnable, Join, Link, InstallAppImage:
			// Routine additive/update operations.
		case Mkdir:
			for _, name := range s.Names {
				if SensitivePath(resolveHomeOrAbs(name, home), root, home) {
					add(touchesSensitive + name)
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
				add(touchesSensitive + p)
			} else {
				add("replaces existing file: " + p)
			}
		case strings.HasPrefix(c, "- "):
			p := extractChangePath(c[2:])
			if SensitivePath(p, root, home) {
				add(touchesSensitive + p)
			} else if rejectRemovals {
				add("removes managed file: " + p)
			}
		case strings.HasPrefix(c, "+ ") || strings.HasPrefix(c, "~ "):
			p := extractChangePath(c[2:])
			if SensitivePath(p, root, home) {
				add(touchesSensitive + p)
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
			add(touchesSensitive + target)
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

func resolveHomeOrAbs(p, home string) string {
	if filepath.IsAbs(p) || home == "" {
		return p
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return filepath.Join(home, p)
}
