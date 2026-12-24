package install

import (
	"bytes"
	"context"
	"errors"
	iofs "io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/arcus/internal/config"
	"github.com/grunclepug/arcus/internal/layer"
	"github.com/grunclepug/arcus/internal/machine"
	"github.com/grunclepug/arcus/internal/module"
	"github.com/grunclepug/arcus/internal/plan"
	"github.com/grunclepug/arcus/internal/profile"
	"github.com/grunclepug/arcus/internal/state"
	"github.com/grunclepug/rig/teststub"
)

const validPlan = `version = 1

[disk]
device     = "/dev/vda"
filesystem = "btrfs"
swap       = "zram"

[system]
hostname = "box"
timezone = "Europe/Berlin"
locale   = "en_US.UTF-8"
keymap   = "us"
kernel   = "linux"

[user]
name  = "me"
wheel = true

[host]
modules = ["base", "btrfs-snapshots"]
`

func writePlan(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "plan.toml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoad(t *testing.T) {
	if _, err := Load(writePlan(t, validPlan)); err != nil {
		t.Fatalf("valid plan: %v", err)
	}
	withProfile := strings.Replace(validPlan, "[host]\n", "[host]\nprofiles = [\"desktop\"]\n", 1)
	if _, err := Load(writePlan(t, withProfile)); err != nil {
		t.Fatalf("valid no-dotfiles plan with profile: %v", err)
	}
	for _, tc := range []struct {
		name, from, to, want string
	}{
		{"unknown key", "[user]", "[user]\nshell = \"zsh\"", "unknown keys: user.shell"},
		{"version", "version = 1", "version = 2", "version must be 1"},
		{"device", `"/dev/vda"`, `"vda"`, "disk.device"},
		{"filesystem", `"btrfs"`, `"zfs"`, "disk.filesystem must be one of"},
		{"swap size missing", `swap       = "zram"`, `swap = "partition"`, "disk.swap_size must be a size"},
		{"swap size unused", `swap       = "zram"`, "swap = \"zram\"\nswap_size = \"8G\"", "only for swap"},
		{"hostname", `"box"`, `"Box_1"`, "system.hostname"},
		{"kernel", `kernel   = "linux"`, `kernel = "linux-hardened"`, "system.kernel"},
		{"root user", `name  = "me"`, `name = "root"`, "user.name"},
		{"password hash", "wheel = true", "wheel = true\npassword_hash = \"secret\"", "crypt hash"},
		{"module twice", `"btrfs-snapshots"]`, `"btrfs-snapshots", "base"]`, "listed twice"},
		{"dotfiles url", "[host]", "[dotfiles]\nurl = \"http://example.com/dot\"\n\n[host]", "dotfiles.url"},
		{"dotfiles path", "[host]", "[dotfiles]\nurl = \"https://example.com/dot\"\npath = \"/srv/dot\"\n\n[host]", "dotfiles.path"},
		{"encrypted swap partition", `swap       = "zram"`, "swap = \"partition\"\nswap_size = \"4G\"\nencrypt = true", "encrypted swap partition"},
		{"dotfiles arcus", "[host]", "[dotfiles]\nurl = \"https://example.com/dot\"\narcus = \"../x\"\n\n[host]", "dotfiles.arcus"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := strings.Replace(validPlan, tc.from, tc.to, 1)
			if content == validPlan {
				t.Fatalf("%q not in the plan", tc.from)
			}
			if _, err := Load(writePlan(t, content)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want %q", err, tc.want)
			}
		})
	}
}

// The embedded starter config matches examples/ on disk byte for byte
// (including hidden dotfiles), loads config.toml, every module and desktop,
// and plans cleanly; the machine module follows the plan, firmware, CPU and
// audio driver.
func TestModulesAndMachineFacts(t *testing.T) {
	p, err := Load(writePlan(t, validPlan))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := WriteConfig(dir); err != nil {
		t.Fatal(err)
	}

	// Two-way byte-for-byte comparison with ../../examples (skipping *.go).
	readTree := func(root string, skipGo bool) map[string][]byte {
		t.Helper()
		files := map[string][]byte{}
		err := filepath.WalkDir(root, func(path string, d iofs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			if skipGo && !strings.Contains(rel, string(filepath.Separator)) && strings.HasSuffix(rel, ".go") {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files[filepath.ToSlash(rel)] = data
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	gotFiles := readTree(dir, false)
	wantFiles := readTree(filepath.Join("..", "..", "examples"), true)
	if !slices.Equal(slices.Sorted(maps.Keys(gotFiles)), slices.Sorted(maps.Keys(wantFiles))) {
		t.Fatalf("embedded starter files mismatch:\ngot  %v\nwant %v", slices.Sorted(maps.Keys(gotFiles)), slices.Sorted(maps.Keys(wantFiles)))
	}
	for rel, wantData := range wantFiles {
		if !bytes.Equal(gotFiles[rel], wantData) {
			t.Errorf("embedded file %s differs from examples/%s", rel, rel)
		}
	}
	for _, mustExist := range []string{
		"config.toml",
		"profiles/desktop.toml",
		"modules/shell/home/.inputrc",
		"modules/sway/home/.config/sway/config",
	} {
		if _, ok := gotFiles[mustExist]; !ok {
			t.Errorf("WriteConfig missed %s", mustExist)
		}
	}

	cfg, err := config.Load(filepath.Join(dir, "config.toml"), "/home/me")
	if err != nil {
		t.Fatalf("starter config.toml: %v", err)
	}
	defCfg, err := config.Load(filepath.Join(t.TempDir(), "missing.toml"), "/home/me")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg, defCfg) {
		t.Errorf("starter config.toml = %+v, want defaults %+v", cfg, defCfg)
	}

	local := filepath.Join(t.TempDir(), "machine")
	if err := MachineFacts(p, true, t.TempDir()).Write(filepath.Join(local, machine.Name)); err != nil {
		t.Fatal(err)
	}
	set, err := module.Scan(filepath.Join(dir, "modules"), local)
	if err != nil {
		t.Fatal(err)
	}
	wantMods := []string{"base", "bluetooth", "btrfs-snapshots", "machine", "shell", "sway", "vm-qemu"}
	if got := slices.Sorted(maps.Keys(set)); !slices.Equal(got, wantMods) {
		t.Fatalf("starter modules = %v, want %v", got, wantMods)
	}
	profs, err := profile.Scan(filepath.Join(dir, "profiles"))
	if err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(profs)); !slices.Equal(got, []string{"desktop"}) {
		t.Fatalf("starter profiles = %v, want [desktop]", got)
	}

	// Plan desktop plus every standalone starter module.
	selected, _, err := profs.Expand([]string{"desktop"}, []string{"bluetooth", "btrfs-snapshots", "vm-qemu"})
	if err != nil {
		t.Fatal(err)
	}
	desired, err := set.Resolve(selected)
	if err != nil {
		t.Fatal(err)
	}
	dirs := map[string]string{}
	for name, m := range set {
		dirs[name] = m.Dir
	}
	in := plan.Input{Desired: desired, Modules: set, Protected: cfg.Protected}
	sysSteps, err := plan.System(in, plan.Half{
		State: &state.State{},
		Layer: layer.NewSystem(t.TempDir(), t.TempDir(), dirs),
	})
	if err != nil {
		t.Fatalf("plan.System(starter): %v", err)
	}
	usrSteps, err := plan.User(in, plan.Half{
		State: &state.State{},
		Layer: layer.NewHome(t.TempDir(), t.TempDir(), dirs),
	})
	if err != nil {
		t.Fatalf("plan.User(starter): %v", err)
	}
	if len(sysSteps) == 0 || len(usrSteps) == 0 {
		t.Errorf("expected both system and user steps for starter desktop, got sys=%d usr=%d", len(sysSteps), len(usrSteps))
	}

	// One root per CPU, read like the live system's /proc and /sys. The AMD
	// root has no audio device bound, so it needs no sof-firmware; the Intel
	// one has its audio on an Intel SOF driver.
	amd, intel := t.TempDir(), t.TempDir()
	for root, vendor := range map[string]string{amd: "AuthenticAMD", intel: "GenuineIntel"} {
		if err := os.MkdirAll(filepath.Join(root, "proc"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "proc/cpuinfo"), []byte("vendor_id\t: "+vendor+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dev := filepath.Join(intel, "sys/bus/pci/devices/0000:00:1f.3")
	if err := os.MkdirAll(dev, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../../../bus/pci/drivers/sof-audio-pci-intel-tgl", filepath.Join(dev, "driver")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		root, fs, swap string
		uefi           bool
		want           []string
	}{
		{amd, "btrfs", "zram", true, []string{"linux", "linux-firmware", "amd-ucode", "grub", "efibootmgr", "btrfs-progs", "dosfstools", "zram-generator"}},
		{amd, "ext4", "none", true, []string{"linux", "linux-firmware", "amd-ucode", "grub", "efibootmgr", "dosfstools", "e2fsprogs"}},
		{amd, "xfs", "none", false, []string{"linux", "linux-firmware", "amd-ucode", "grub", "e2fsprogs", "xfsprogs"}},
		{intel, "ext4", "none", true, []string{"linux", "linux-firmware", "sof-firmware", "intel-ucode", "grub", "efibootmgr", "dosfstools", "e2fsprogs"}},
	} {
		p.Disk.Filesystem, p.Disk.Swap = tc.fs, tc.swap
		if got := MachineFacts(p, tc.uefi, tc.root).Packages(); !slices.Equal(got, tc.want) {
			t.Errorf("%s, uefi=%v: %v, want %v", tc.fs, tc.uefi, got, tc.want)
		}
	}
}

// live fakes the live system: lsblk on PATH, a root with firmware,
// zoneinfo, locales and keymaps.
func live(t *testing.T, lsblk string) Machine {
	t.Helper()
	root := t.TempDir()
	for path, content := range map[string]string{
		"usr/share/zoneinfo/Europe/Berlin":            "",
		"usr/share/i18n/SUPPORTED":                    "en_US.UTF-8 UTF-8\nde_DE.UTF-8 UTF-8\n",
		"usr/share/kbd/keymaps/i386/qwerty/us.map.gz": "",
	} {
		file := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "proc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "proc/cmdline"), []byte("archisobasedir=arch archisosearchuuid=2026-10-01-14-49-03-00 script=x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "sys/firmware/efi"), 0o755); err != nil {
		t.Fatal(err)
	}
	stubs := teststub.New(t)
	stubs.Write("lsblk", "printf '%s\\n' '"+lsblk+"'")
	stubs.PrependPATH()
	return Machine{Root: root, Online: func(context.Context) error { return nil }}
}

const freeDisk = `{"blockdevices": [{"path": "/dev/vda", "type": "disk", "size": 42949672960, "model": "QEMU HARDDISK", "mountpoints": [null],
  "children": [{"path": "/dev/vda1", "type": "part", "size": 1073741824, "model": null, "mountpoints": [null]}]}]}`

func TestCheck(t *testing.T) {
	p, err := Load(writePlan(t, validPlan))
	if err != nil {
		t.Fatal(err)
	}
	r := Check(context.Background(), p, live(t, freeDisk))
	if len(r.Problems) > 0 {
		t.Fatalf("problems: %v", r.Problems)
	}
	if !r.UEFI || r.Disk.Model != "QEMU HARDDISK" || r.Disk.Size>>30 != 40 {
		t.Errorf("result = %+v", r)
	}
	if want := []string{"machine", "base", "btrfs-snapshots"}; !slices.Equal(r.Desired, want) {
		t.Errorf("desired = %v, want %v", r.Desired, want)
	}

	for _, tc := range []struct {
		name  string
		lsblk string
		edit  func(*Plan)
		want  string
	}{
		{"mounted partition", strings.Replace(freeDisk, `"mountpoints": [null]}]`, `"mountpoints": ["/run/archiso/bootmnt"]}]`, 1), nil, "in use: /dev/vda1 (/run/archiso/bootmnt)"},
		{"swap in use", strings.Replace(freeDisk, `"mountpoints": [null]}]`, `"mountpoints": ["[SWAP]"]}]`, 1), nil, "in use"},
		{"live medium in RAM", strings.Replace(freeDisk, `"mountpoints": [null]}]`, `"mountpoints": [null], "uuid": "2026-10-01-14-49-03-00"}]`, 1), nil, "the live medium"},
		{"partition", strings.Replace(freeDisk, `"type": "disk"`, `"type": "part"`, 1), nil, "not a whole disk"},
		{"small disk", strings.Replace(freeDisk, "42949672960", "10737418240", 1), nil, "needs at least 20 GiB"},
		{"time zone", freeDisk, func(p *Plan) { p.System.Timezone = "Mars/Olympus" }, "time zone"},
		{"locale", freeDisk, func(p *Plan) { p.System.Locale = "xx_XX.UTF-8" }, "locale"},
		{"keymap", freeDisk, func(p *Plan) { p.System.Keymap = "dvorak" }, "keymap"},
		{"unknown module", freeDisk, func(p *Plan) { p.Host.Modules = append(p.Host.Modules, "nope") }, "nope"},
		{"unknown starter profile", freeDisk, func(p *Plan) { p.Host.Profiles = []string{"nope"} }, "profile \"nope\""},
		{"snapshots need btrfs", freeDisk, func(p *Plan) { p.Disk.Filesystem = "xfs" }, "btrfs-snapshots needs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := Load(writePlan(t, validPlan))
			if tc.edit != nil {
				tc.edit(p)
			}
			r := Check(context.Background(), p, live(t, tc.lsblk))
			if err := errors.Join(r.Problems...); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("problems = %v, want %q", r.Problems, tc.want)
			}
		})
	}

	// Starter desktop profile resolves without a dotfiles repository, without
	// prepending machine a second time.
	pDesktop, err := Load(writePlan(t, strings.Replace(validPlan,
		`modules = ["base", "btrfs-snapshots"]`,
		"profiles = [\"desktop\"]\nmodules = [\"btrfs-snapshots\"]", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if rDesktop := Check(context.Background(), pDesktop, live(t, freeDisk)); len(rDesktop.Problems) > 0 {
		t.Fatalf("starter desktop profile problems: %v", rDesktop.Problems)
	} else if want := []string{"base", "machine", "shell", "sway", "btrfs-snapshots"}; !slices.Equal(rDesktop.Desired, want) {
		t.Errorf("starter desktop desired = %v, want %v", rDesktop.Desired, want)
	}

	m := live(t, freeDisk)
	m.Online = func(context.Context) error { return errors.New("unreachable") }
	if r := Check(context.Background(), p, m); len(r.Problems) != 1 || !strings.Contains(r.Problems[0].Error(), "no network") {
		t.Errorf("offline: %v", r.Problems)
	}
}

func TestRecheckDisk(t *testing.T) {
	disk := strings.Replace(freeDisk, `"model": "QEMU HARDDISK"`, `"model": "SSD", "serial": "S1", "wwn": "0x1"`, 1)
	for _, tc := range []struct {
		name, now string
		want      string // "" when the install may go on
	}{
		{"same disk", disk, ""},
		{"other serial", strings.Replace(disk, "S1", "S2", 1), "not the disk that was checked"},
		{"other WWN", strings.Replace(disk, "0x1", "0x2", 1), "not the disk that was checked"},
		{"other size", strings.Replace(disk, "42949672960", "42949672961", 1), "not the disk that was checked"},
		{"mounted since", strings.Replace(disk, `"mountpoints": [null]}]`, `"mountpoints": ["/mnt"]}]`, 1), "in use: /dev/vda1 (/mnt)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live(t, disk)
			checked, err := inspectDisk("/dev/vda", "")
			if err != nil || checked.Serial != "S1" || checked.WWN != "0x1" {
				t.Fatalf("checked = %+v, %v", checked, err)
			}
			live(t, tc.now)
			err = recheckDisk("/dev/vda", checked, "")
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("got %v, want %q", err, tc.want)
			}
		})
	}

	// A disk without a serial number, as in the VM tests.
	live(t, freeDisk)
	checked, err := inspectDisk("/dev/vda", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := recheckDisk("/dev/vda", checked, ""); err != nil {
		t.Error(err)
	}
}

// With a dotfiles repository, its modules and profiles are what resolves,
// and the installer's packages that none of them lists are a warning.
func TestCheckDotfiles(t *testing.T) {
	repo := t.TempDir()
	for path, content := range map[string]string{
		"config/arcus/modules/shell/module.toml":   "",
		"config/arcus/modules/boot/module.toml":    "[packages]\npacman = [\"grub\", \"efibootmgr\"]\n",
		"config/arcus/profiles/laptop.toml":        "modules = [\"boot\", \"shell\"]\n",
		"config/arcus/modules/amd-cpu/module.toml": "[packages]\npacman = [\"amd-ucode\"]\n",
	} {
		file := filepath.Join(repo, path)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "dot"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}

	plan := strings.Replace(validPlan, "[host]\nmodules = [\"base\", \"btrfs-snapshots\"]",
		"[host]\nprofiles = [\"laptop\"]\nmodules = [\"amd-cpu\"]\n\n[dotfiles]\nurl = \"file://"+repo+"\"", 1)
	if plan == validPlan {
		t.Fatal("the plan was not changed")
	}
	p, err := Load(writePlan(t, plan))
	if err != nil {
		t.Fatal(err)
	}
	r := Check(context.Background(), p, live(t, freeDisk))
	if len(r.Problems) > 0 {
		t.Fatalf("problems: %v", r.Problems)
	}
	if want := []string{"boot", "shell", "machine", "amd-cpu"}; !slices.Equal(r.Desired, want) {
		t.Errorf("desired = %v, want %v", r.Desired, want)
	}
	if len(r.Warnings) != 0 {
		t.Errorf("warnings = %v", r.Warnings)
	}
}

func TestLayout(t *testing.T) {
	p, err := Load(writePlan(t, validPlan))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := sfdiskScript(layout(p, true)), "label: gpt\nsize=1GiB, type=uefi, name=esp\ntype=linux, name=root\n"; got != want {
		t.Errorf("UEFI:\n%s\nwant\n%s", got, want)
	}
	p.Disk.Swap, p.Disk.SwapSize = "partition", "4G"
	want := "label: gpt\nsize=1MiB, type=" + biosBoot + ", name=bios\nsize=1GiB, type=linux, name=boot\nsize=4GiB, type=swap, name=swap\ntype=linux, name=root\n"
	if got := sfdiskScript(layout(p, false)); got != want {
		t.Errorf("BIOS with swap:\n%s\nwant\n%s", got, want)
	}
}

func TestHooks(t *testing.T) {
	for _, tc := range []struct {
		encrypt, nvidia bool
		want            string
	}{
		{false, false, ""},
		{true, false, "HOOKS=(base systemd autodetect microcode modconf kms keyboard sd-vconsole block sd-encrypt filesystems fsck)\n"},
		{false, true, "HOOKS=(base systemd autodetect microcode modconf keyboard sd-vconsole block filesystems fsck)\n"},
		{true, true, "HOOKS=(base systemd autodetect microcode modconf keyboard sd-vconsole block sd-encrypt filesystems fsck)\n"},
	} {
		if got := hooks(tc.encrypt, tc.nvidia); got != tc.want {
			t.Errorf("encrypt=%v nvidia=%v: %q, want %q", tc.encrypt, tc.nvidia, got, tc.want)
		}
	}
}

func TestEnableMultilib(t *testing.T) {
	conf := "[extra]\nInclude = /etc/pacman.d/mirrorlist\n\n#[multilib]\n#Include = /etc/pacman.d/mirrorlist\n"
	got, err := enableMultilib(conf)
	if want := "[extra]\nInclude = /etc/pacman.d/mirrorlist\n\n[multilib]\nInclude = /etc/pacman.d/mirrorlist\n"; err != nil || got != want {
		t.Fatalf("got %q (%v)", got, err)
	}
	if again, err := enableMultilib(got); err != nil || again != got {
		t.Errorf("enabling twice: %q (%v)", again, err)
	}
	if _, err := enableMultilib("[extra]\n"); err == nil {
		t.Error("a pacman.conf without multilib must be an error")
	}
}

func TestGrubCmdline(t *testing.T) {
	defaults := "GRUB_DEFAULT=0\nGRUB_CMDLINE_LINUX_DEFAULT=\"loglevel=3\"\nGRUB_CMDLINE_LINUX=\"\"\n"
	got, err := grubCmdline(defaults, "rd.luks.name=u=root root=/dev/mapper/root")
	if want := "GRUB_DEFAULT=0\nGRUB_CMDLINE_LINUX_DEFAULT=\"loglevel=3\"\nGRUB_CMDLINE_LINUX=\"rd.luks.name=u=root root=/dev/mapper/root\"\n"; err != nil || got != want {
		t.Errorf("got %q (%v), want %q", got, err, want)
	}
	if _, err := grubCmdline("GRUB_DEFAULT=0\n", "x"); err == nil {
		t.Error("a file without GRUB_CMDLINE_LINUX must be an error")
	}
}

func TestLocaleCharset(t *testing.T) {
	file := filepath.Join(t.TempDir(), "SUPPORTED")
	if err := os.WriteFile(file, []byte("de_DE.UTF-8 UTF-8\nen_US ISO-8859-1\nen_US.UTF-8 UTF-8\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := localeCharset(file, "en_US"); err != nil || got != "ISO-8859-1" {
		t.Errorf("en_US: %q, %v", got, err)
	}
	if _, err := localeCharset(file, "fr_FR.UTF-8"); err == nil {
		t.Error("an unsupported locale must be an error")
	}
}

// Without git, check can't clone the dotfiles repository: it warns instead
// of failing, since run installs git first.
func TestCheckDotfilesWithoutGit(t *testing.T) {
	plan := strings.Replace(validPlan, "[host]\nmodules = [\"base\", \"btrfs-snapshots\"]",
		"[host]\nprofiles = [\"laptop\"]\n\n[dotfiles]\nurl = \"https://example.com/dot\"", 1)
	if plan == validPlan {
		t.Fatal("the plan was not changed")
	}
	p, err := Load(writePlan(t, plan))
	if err != nil {
		t.Fatal(err)
	}
	m := live(t, freeDisk)
	t.Setenv("PATH", filepath.Dir(must(exec.LookPath("lsblk"))))
	r := Check(context.Background(), p, m)
	if len(r.Problems) > 0 || len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "git is not installed") {
		t.Errorf("problems %v, warnings %v", r.Problems, r.Warnings)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestDetect(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"proc/cpuinfo":                    "processor\t: 0\nvendor_id\t: AuthenticAMD\nmodel name\t: AMD Ryzen 7\n",
		"sys/bus/pci/devices/a/class":     "0x030000\n", // AMD display controller
		"sys/bus/pci/devices/a/vendor":    "0x1002\n",
		"sys/bus/pci/devices/b/class":     "0x038000\n", // Intel display controller (hybrid laptop)
		"sys/bus/pci/devices/b/vendor":    "0x8086\n",
		"sys/bus/pci/devices/c/class":     "0x020000\n", // Intel network card: not a GPU
		"sys/bus/pci/devices/c/vendor":    "0x8086\n",
		"sys/bus/pci/devices/d/class":     "0x030000\n", // QEMU's standard VGA: no driver
		"sys/bus/pci/devices/d/vendor":    "0x1234\n",
		"sys/class/dmi/id/sys_vendor":     "QEMU\n",
		"sys/class/bluetooth/hci0/uevent": "",
	}
	for path, content := range files {
		file := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h := Detect(root)
	if want := []string{"0x1002", "0x8086", "0x1234"}; !slices.Equal(h.GPUs, want) {
		t.Errorf("GPUs = %v, want %v", h.GPUs, want)
	}
	if want := []string{"vm-qemu", "bluetooth"}; !slices.Equal(h.Modules(), want) {
		t.Errorf("modules = %v, want %v (%+v)", h.Modules(), want, h)
	}
	if got := Detect(t.TempDir()).Modules(); len(got) != 0 {
		t.Errorf("nothing to detect: %v", got)
	}

	// check warns about detected hardware the plan leaves out.
	m := live(t, freeDisk)
	if err := os.MkdirAll(filepath.Join(m.Root, "sys/class/dmi/id"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.Root, "sys/class/dmi/id/sys_vendor"), []byte("QEMU\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := Load(writePlan(t, validPlan))
	if err != nil {
		t.Fatal(err)
	}
	if r := Check(context.Background(), p, m); len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "vm-qemu") {
		t.Errorf("warnings = %v", r.Warnings)
	}
}

// The package takes the version of the binary it is built from, or one below
// every release, and finds its sources under the names the recipe gives them.
func TestArcusPackage(t *testing.T) {
	for _, tc := range []struct{ script, want string }{
		{"echo arcus 0.24.0", "0.24.0"},
		{"echo arcus dev", "0"},
		{"exit 1", ""},
	} {
		got, err := packageVersion(context.Background(), []byte("#!/bin/sh\n"+tc.script+"\n"))
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("packageVersion(%s) = %q, %v, want %q", tc.script, got, err, tc.want)
		}
	}

	files := arcusSources("0.24.0", []byte("bin"))
	recipe := files["PKGBUILD"]
	if !strings.Contains(recipe, "\npkgver=0.24.0\n") {
		t.Errorf("the recipe has another version:\n%s", recipe)
	}
	if files["arcus-0.24.0"] != "bin" || !strings.Contains(files["LICENSE-0.24.0"], "MIT License") {
		t.Errorf("sources = %q", slices.Sorted(maps.Keys(files)))
	}
	for name := range files {
		if stem, ok := strings.CutSuffix(name, "0.24.0"); ok && !strings.Contains(recipe, `"`+stem+"$pkgver::") {
			t.Errorf("the recipe has no source named %s", name)
		}
	}
	if got := strings.Count(recipe, "$pkgver::"); got != len(files)-1 {
		t.Errorf("the recipe has %d sources, want %d", got, len(files)-1)
	}
}

func TestInstallHardening(t *testing.T) {
	t.Run("redactURL and redactPlan", func(t *testing.T) {
		for _, tc := range []struct {
			in, want string
		}{
			{"https://user:secret@github.com/u/dot.git", "https://redacted@github.com/u/dot.git"},
			{"https://ghp_token123@github.com/u/dot.git", "https://redacted@github.com/u/dot.git"},
			{"https://github.com/u/dot.git", "https://github.com/u/dot.git"},
			{"git@github.com:u/dot.git", "git@github.com:u/dot.git"},
			{"file:///tmp/dot", "file:///tmp/dot"},
		} {
			if got := redactURL(tc.in); got != tc.want {
				t.Errorf("redactURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}

		p := &Plan{}
		p.User.Name = "alice"
		p.User.PasswordHash = "$6$salt$hash"
		p.Dotfiles.URL = "https://alice:tok@example.com/dot.git"
		var buf bytes.Buffer
		if err := redactPlan(p).Encode(&buf); err != nil {
			t.Fatal(err)
		}
		got := buf.String()
		if strings.Contains(got, "$6$salt$hash") || strings.Contains(got, "alice:tok") {
			t.Fatalf("redacted plan leaked secrets:\n%s", got)
		}
		if !strings.Contains(got, "[redacted]") || !strings.Contains(got, "https://redacted@example.com/dot.git") {
			t.Fatalf("redacted plan missing placeholders:\n%s", got)
		}
		if p.User.PasswordHash != "$6$salt$hash" || p.Dotfiles.URL != "https://alice:tok@example.com/dot.git" {
			t.Fatal("redactPlan mutated original plan")
		}
	})

	t.Run("openInstallLog sets 0600 and rejects symlinks", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "install.log")
		if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		f, err := openInstallLog(path)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("log mode = %o, want 0600", perm)
		}

		link := filepath.Join(t.TempDir(), "link.log")
		if err := os.Symlink(path, link); err != nil {
			t.Fatal(err)
		}
		if f, err := openInstallLog(link); err == nil {
			f.Close()
			t.Fatal("openInstallLog followed symlink")
		}
	})

	t.Run("tempSudoersRule and pkgArchiveName", func(t *testing.T) {
		now := time.Date(2026, 12, 2, 2, 0, 0, 0, time.UTC)
		want := "tester ALL=(ALL:ALL) NOTAFTER=20261202060000Z NOPASSWD: ALL\n"
		if got := tempSudoersRule("tester", now); got != want {
			t.Fatalf("tempSudoersRule = %q, want %q", got, want)
		}
		if got := pkgArchiveName("/var/tmp/yay-bin-12.4.2-1-x86_64.pkg.tar.zst"); got != "yay-bin" {
			t.Errorf("pkgArchiveName(yay-bin) = %q", got)
		}
		if got := pkgArchiveName("/var/tmp/yay-bin-debug-12.4.2-1-x86_64.pkg.tar.zst"); got != "yay-bin-debug" {
			t.Errorf("pkgArchiveName(debug) = %q", got)
		}
	})

	t.Run("dotfiles commit pin and symlink confinement", func(t *testing.T) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git not installed")
		}
		repo := filepath.Join(t.TempDir(), "dot")
		modDir := filepath.Join(repo, "config/arcus/modules/base")
		if err := os.MkdirAll(modDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(modDir, "module.toml"), []byte("description = \"base\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun := func(args ...string) string {
			cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
			cmd.Env = append(os.Environ(),
				"GIT_CONFIG_NOSYSTEM=1",
				"GIT_CONFIG_GLOBAL=/dev/null",
				"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
				"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v: %v: %s", args, err, out)
			}
			return strings.TrimSpace(string(out))
		}
		gitRun("init")
		gitRun("add", ".")
		gitRun("commit", "-m", "init")
		wantCommit := gitRun("rev-parse", "HEAD")

		p, err := Load(writePlan(t, strings.Replace(validPlan,
			"[host]\nmodules = [\"base\", \"btrfs-snapshots\"]",
			"[host]\nmodules = [\"base\"]\n\n[dotfiles]\nurl = \"file://"+repo+"\"", 1)))
		if err != nil {
			t.Fatal(err)
		}
		r := Check(context.Background(), p, live(t, freeDisk))
		if len(r.Problems) > 0 {
			t.Fatalf("Check problems: %v", r.Problems)
		}
		if r.DotfilesCommit != wantCommit {
			t.Fatalf("DotfilesCommit = %q, want %q", r.DotfilesCommit, wantCommit)
		}

		// Symlink escaping the dotfiles repo is refused.
		outside := filepath.Join(t.TempDir(), "outside.toml")
		if err := os.WriteFile(outside, []byte("description = \"outside\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		evilDir := filepath.Join(repo, "config/arcus/modules/evil")
		if err := os.MkdirAll(evilDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(evilDir, "module.toml")); err != nil {
			t.Fatal(err)
		}
		gitRun("add", ".")
		gitRun("commit", "-m", "escape symlink")
		if _, _, err := Modules(context.Background(), p, machine.Facts{}); err == nil || !strings.Contains(err.Error(), "outside dotfiles repository") {
			t.Fatalf("Modules with escaping symlink = %v, want confinement error", err)
		}

		// Symlinked module directory inside the repo whose module.toml escapes is also refused.
		if err := os.RemoveAll(evilDir); err != nil {
			t.Fatal(err)
		}
		realEvil := filepath.Join(repo, "shared-evil")
		if err := os.MkdirAll(realEvil, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(realEvil, "module.toml")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../../shared-evil", evilDir); err != nil {
			t.Fatal(err)
		}
		gitRun("add", "-A")
		gitRun("commit", "-m", "symlinked module dir escape")
		if _, _, err := Modules(context.Background(), p, machine.Facts{}); err == nil || !strings.Contains(err.Error(), "outside dotfiles repository") {
			t.Fatalf("Modules with escaping manifest behind symlinked module dir = %v, want confinement error", err)
		}
	})
}
