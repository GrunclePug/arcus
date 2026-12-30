package plan

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/grunclepug/arcus/internal/module"
	"github.com/grunclepug/arcus/internal/state"
)

func TestSensitivePath(t *testing.T) {
	cases := []struct {
		path string
		root string
		home string
		want bool
	}{
		{"/etc/sudoers", "/", "/home/u", true},
		{"/etc/sudoers.d/tend", "/", "/home/u", true},
		{"/etc/pam.d/system-auth", "/", "/home/u", true},
		{"/etc/ssh/sshd_config", "/", "/home/u", true},
		{"/etc/ssh/sshd_config.d/99-hardening.conf", "/", "/home/u", true},
		{"/home/u/.ssh/authorized_keys", "/", "/home/u", true},
		{"/home/u/.ssh/authorized_keys2", "/", "/home/u", true},
		{"/tmp/root/etc/sudoers.d/arcus", "/tmp/root", "/tmp/home", true},
		{"/etc/security/access.conf", "/", "/home/u", true},
		{"/etc/security/access.d/10-ssh.conf", "/", "/home/u", true},
		{"/etc/security/time.conf", "/", "/home/u", true},
		{"/etc/nsswitch.conf", "/", "/home/u", true},
		{"/etc/shells", "/", "/home/u", true},
		{"/etc/security/limits.conf", "/", "/home/u", false},
		{"/etc/security/limits.d/10-audio.conf", "/", "/home/u", false},
		{"/etc/security/faillock.conf", "/", "/home/u", false},
		{"/etc/polkit-1/rules.d/10-mount.rules", "/", "/home/u", false},
		{"/etc/login.defs", "/", "/home/u", false},
		{"/etc/systemd/system/demo.service", "/", "/home/u", false},
		{"/home/u/.bashrc", "/", "/home/u", false},
		{"/home/u/.ssh/config", "/", "/home/u", false},
	}
	for _, tc := range cases {
		if got := SensitivePath(tc.path, tc.root, tc.home); got != tc.want {
			t.Errorf("SensitivePath(%q, %q, %q) = %v, want %v", tc.path, tc.root, tc.home, got, tc.want)
		}
	}
}

func TestReviewReasonsRoutineVsDestructiveAndSensitive(t *testing.T) {
	dir := t.TempDir()
	modDir := filepath.Join(dir, "sshmod")
	if err := os.MkdirAll(filepath.Join(modDir, "home", ".ssh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "home", ".ssh", "authorized_keys"), []byte("ssh-ed25519 AAAA\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	in := Input{
		Modules: module.Set{
			"sshmod": &module.Module{Name: "sshmod", Dir: modDir},
		},
	}

	routine := []Step{
		{Stage: Packages, Op: Install, Module: "base", Names: []string{"ripgrep"}},
		{Stage: Build, Op: BuildLocal, Module: "tend", Names: []string{"tend"}},
		{Stage: LocalPackages, Op: InstallLocal, Module: "tend", Names: []string{"tend"}},
		{Stage: SystemSetup, Op: Enable, Module: "base", Names: []string{"sshd.service"}},
		{Stage: UserSetup, Op: Restack, Module: "shell", Changes: []string{"~ /home/u/.bashrc", "+ /home/u/.config/foo"}},
	}
	if got := ReviewReasons(routine, in, "/home/u", "/"); len(got) != 0 {
		t.Fatalf("expected routine steps to pass, got %v", got)
	}

	cases := []struct {
		name string
		step Step
		want string
	}{
		{"package remove", Step{Stage: Packages, Op: Remove, Names: []string{"vim"}}, "removes packages"},
		{"conflicting remove", Step{Stage: LocalPackages, Op: RemoveConflicting, Names: []string{"dwm"}}, "removes packages"},
		{"layer off", Step{Stage: UserTeardown, Op: LayerOff, Module: "old"}, "turns off layer"},
		{"disable unit", Step{Stage: SystemTeardown, Op: Disable, Names: []string{"foo.service"}}, "disables units"},
		{"unit links", Step{Stage: SystemSetup, Op: Unwant, Of: state.SystemUnits, Names: []string{"multi-user.target.wants/foo.service"}}, "removes unit links"},
		{"replace unmanaged", Step{Stage: SystemSetup, Op: LayerOn, Module: "net", Changes: []string{"! /etc/hosts (kept as hosts.bak)"}}, "replaces existing file"},
		{"restack removal", Step{Stage: UserSetup, Op: Restack, Module: "shell", Changes: []string{"- /home/u/.oldrc"}}, "removes managed file"},
		{"sensitive sudoers", Step{Stage: SystemSetup, Op: Restack, Module: "base", Changes: []string{"~ /etc/sudoers.d/tend"}}, "touches sensitive path"},
		{"sensitive sshd", Step{Stage: SystemSetup, Op: LayerOn, Module: "net", Changes: []string{"+ /etc/ssh/sshd_config.d/10.conf"}}, "touches sensitive path"},
		{"sensitive home layer", Step{Stage: UserSetup, Op: LayerOn, Module: "sshmod"}, "touches sensitive path"},
		{"sensitive AppImage", Step{Stage: UserSetup, Op: InstallAppImage, Names: []string{".ssh/authorized_keys"}}, "touches sensitive path: .ssh/authorized_keys"},
		{"sensitive AppImage taken over", Step{Stage: UserSetup, Op: Adopt, Of: state.HomeAppImages, Names: []string{".ssh/authorized_keys"}}, "touches sensitive path: .ssh/authorized_keys"},
		{"sensitive directory as a link", Step{Stage: UserSetup, Op: Link, Names: []string{".ssh -> old → new"}}, "touches sensitive path: .ssh"},
		{"recorded by the layers", Step{Stage: UserSetup, Op: Restack, Module: "shell", Sensitive: []string{"/home/u/.ssh/authorized_keys"}}, "touches sensitive path: /home/u/.ssh/authorized_keys"},
		{"aur install", Step{Stage: AURInstall, Op: Install, Names: []string{"foo-bin"}}, "requires review"},
		{"unknown op", Step{Stage: SystemSetup, Op: "future-op"}, "requires review"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ReviewReasons([]Step{tc.step}, in, "/home/u", "/")
			if len(got) == 0 || !strings.Contains(strings.Join(got, "; "), tc.want) {
				t.Fatalf("ReviewReasons(%s) = %v, want substring %q", tc.name, got, tc.want)
			}
		})
	}
}

func TestSurprises(t *testing.T) {
	in := Input{Modules: map[string]*module.Module{"m": {Name: "m"}}}
	for _, tc := range []struct {
		step Step
		want string // "" if Enter may be a yes
	}{
		{Step{Op: Install, Names: []string{"vim"}}, ""},
		{Step{Op: Remove, Names: []string{"vim"}}, "removes packages"},
		{Step{Op: Remove, Kept: []string{"vim"}}, ""}, // only marks it
		{Step{Op: RemoveLocal, Names: []string{"vim"}}, "removes packages"},
		{Step{Op: RemoveUnlisted, Names: []string{"vim"}}, "removes packages"},
		{Step{Op: RemoveConflicting, Names: []string{"vim"}}, "replaces packages"},
		{Step{Op: InstallAppImage, Names: []string{"a"}}, ""},
		{Step{Op: InstallAppImage, Names: []string{".ssh/authorized_keys"}}, touchesLogin},
		{Step{Op: RemoveAppImage, Names: []string{"a"}}, "removes AppImages"},
		{Step{Op: Enable, Names: []string{"a.service"}}, ""},
		{Step{Op: Disable, Names: []string{"a.service"}}, "disables units"},
		{Step{Op: Unwant, Names: []string{"a.service"}}, "removes links of units"},
		{Step{Op: Leave, Names: []string{"video"}}, "takes you out of groups"},
		{Step{Op: LayerOff, Module: "m"}, ""},
		{Step{Op: LayerOff, Module: "gone"}, "removes the files of a module that no longer exists"},
		{Step{Op: "new-op"}, "has a step that needs a look (new-op)"},
		{Step{Op: InstallLocal, Names: []string{"tool"}, Look: []string{"replaces the installed tool"}}, "replaces the installed tool"},
		{Step{Op: Restack, Sensitive: []string{"/etc/shells"}}, touchesLogin},
	} {
		var want []string
		if tc.want != "" {
			want = []string{tc.want}
		}
		if got := Surprises([]Step{tc.step}, in, "/home/u", "/"); !slices.Equal(got, want) {
			t.Errorf("Surprises(%s %v) = %q, want %q", tc.step.Op, tc.step.Names, got, want)
		}
		if tc.want != "" && len(ReviewReasons([]Step{tc.step}, in, "/home/u", "/")) == 0 {
			t.Errorf("Enter is a no for %s %v, but an unattended run does it", tc.step.Op, tc.step.Names)
		}
	}
}
