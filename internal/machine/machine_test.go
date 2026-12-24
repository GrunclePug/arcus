package machine

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPackages(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    Facts
		want []string
	}{
		{"uefi btrfs zram amd", Facts{UEFI: true, Kernels: []string{"linux"}, Firmware: true, GRUB: true, Filesystems: []string{"btrfs", "vfat"}, CPU: "AuthenticAMD", Zram: true},
			[]string{"linux", "linux-firmware", "amd-ucode", "grub", "efibootmgr", "btrfs-progs", "dosfstools", "zram-generator"}},
		{"bios xfs intel two kernels", Facts{Kernels: []string{"linux-lts", "linux"}, Firmware: true, GRUB: true, Filesystems: []string{"ext4", "xfs"}, CPU: "GenuineIntel"},
			[]string{"linux", "linux-lts", "linux-firmware", "intel-ucode", "grub", "e2fsprogs", "xfsprogs"}},
		{"systemd-boot, no grub", Facts{UEFI: true, Kernels: []string{"linux"}, Filesystems: []string{"ext4", "vfat"}},
			[]string{"linux", "dosfstools", "e2fsprogs"}},
		{"amd and intel graphics", Facts{Kernels: []string{"linux"}, GPUs: []string{"0x8086", "0x1002", "0x1234"}},
			[]string{"linux", "mesa", "vulkan-radeon", "vulkan-intel", "intel-media-driver"}},
		{"nvidia, a prebuilt and a dkms kernel", Facts{Kernels: []string{"linux-zen", "linux"}, CPU: "AuthenticAMD", GPUs: []string{NVIDIA}},
			[]string{"linux", "linux-zen", "amd-ucode", "nvidia-open", "nvidia-open-dkms", "linux-zen-headers", "nvidia-utils"}},
		{"intel sof", Facts{Kernels: []string{"linux"}, Firmware: true, CPU: "GenuineIntel", IntelSOF: true},
			[]string{"linux", "linux-firmware", "sof-firmware", "intel-ucode"}},
		{"intel sof without linux-firmware", Facts{Kernels: []string{"linux"}, IntelSOF: true},
			[]string{"linux", "sof-firmware"}},
	} {
		if got := tc.f.Packages(); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Detect on a running system finds what the installer would have written.
func TestDetect(t *testing.T) {
	root := t.TempDir()
	for path, content := range map[string]string{
		"proc/cpuinfo":                            "vendor_id\t: AuthenticAMD\n",
		"sys/bus/pci/devices/0000:0e:00.0/class":  "0x030000\n",
		"sys/bus/pci/devices/0000:0e:00.0/vendor": "0x10de\n",
		"proc/self/mounts":                        "/dev/mapper/root / btrfs rw,noatime,subvol=/@ 0 0\n/dev/mapper/root /home btrfs rw,noatime,subvol=/@home 0 0\n/dev/vda1 /boot vfat rw 0 0\nproc /proc proc rw 0 0\ntmpfs /tmp tmpfs rw 0 0\n",
		"sys/block/nvme0n1/device/model":          "SSD\n",
		"sys/block/nvme0n1/removable":             "0\n",
		"sys/block/nvme0n1/queue/rotational":      "0\n",
	} {
		file := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "sys/firmware/efi"), 0o755); err != nil {
		t.Fatal(err)
	}
	bind(t, root, "pci", "0000:00:1f.3", "sof-audio-pci-intel-tgl")
	// sof-firmware is not installed: the module asks for it all the same.
	installed := map[string]bool{"linux": true, "linux-firmware": true, "grub": true, "zram-generator": true, "xfsprogs": true}
	got := Detect(root, installed)
	want := Facts{UEFI: true, Kernels: []string{"linux"}, Firmware: true, IntelSOF: true, GRUB: true, Filesystems: []string{"btrfs", "vfat"}, CPU: "AuthenticAMD", GPUs: []string{NVIDIA}, Zram: true, SSD: true}
	if got.Hash() != want.Hash() {
		t.Errorf("detected %+v, want %+v", got, want)
	}

	dir := filepath.Join(t.TempDir(), "machine")
	if err := got.Write(dir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "module.toml"))
	if err != nil || !strings.Contains(string(data), `"linux-firmware", "sof-firmware"`) || !strings.Contains(string(data), `"btrfs-progs", "dosfstools", "zram-generator"`) || !strings.Contains(string(data), `system = ["fstrim.timer"]`) {
		t.Errorf("module.toml: %s (%v)", data, err)
	}
	got.Zram = false
	if err := got.Write(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "system")); !os.IsNotExist(err) {
		t.Error("rewriting without zram must drop its files")
	}
}

// The filesystems don't depend on what happens to be mounted at the moment.
func TestFilesystems(t *testing.T) {
	const (
		disk = "/dev/vda3 / btrfs rw 0 0\nproc /proc proc rw 0 0\n"
		auto = "systemd-1 /efi autofs rw,timeout=120 0 0\n"
		esp  = "/dev/vda2 /efi vfat rw 0 0\n"
		efi  = "run/systemd/generator.late/efi.mount"
		unit = "[Unit]\nDescription=x\n\n[Mount]\nWhat=/dev/disk/by-diskseq/1-part2\nWhere=/efi\nType=vfat\n"
	)
	for _, tc := range []struct {
		name, mounts string
		uefi         bool
		units        map[string]string
		want         []string
	}{
		{"bios", disk, false, nil, []string{"btrfs-progs"}},
		{"uefi, no unit mounts the EFI partition", disk, true, nil, []string{"btrfs-progs", "dosfstools"}},
		{"bios, automounted EFI partition, idle", disk + auto, false, map[string]string{efi: unit}, []string{"btrfs-progs", "dosfstools"}},
		{"bios, automounted EFI partition, mounted", disk + auto + esp, false, map[string]string{efi: unit}, []string{"btrfs-progs", "dosfstools"}},
		{"noauto in fstab", disk, false, map[string]string{`run/systemd/generator/mnt-old\x2ddisk.mount`: "[Mount]\nWhere=/mnt/old-disk\nType=xfs\n"}, []string{"btrfs-progs", "xfsprogs"}},
		{"type auto in fstab, mounted", disk + "/dev/sda1 /srv xfs rw 0 0\n", false, map[string]string{"run/systemd/generator/srv.mount": "[Mount]\nWhere=/srv\n"}, []string{"btrfs-progs", "xfsprogs"}},
		{"a unit written by hand", disk, false, map[string]string{"etc/systemd/system/srv.mount": "[Mount]\nWhere = /srv\nType = ext4\n"}, []string{"btrfs-progs", "e2fsprogs"}},
		{"a USB stick", disk + "/dev/sdb1 /run/media/u/STICK exfat rw 0 0\n", false, nil, []string{"btrfs-progs"}},
	} {
		root := t.TempDir()
		files := map[string]string{"proc/self/mounts": tc.mounts}
		maps.Copy(files, tc.units)
		for path, content := range files {
			file := filepath.Join(root, path)
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got := (Facts{Filesystems: filesystems(root, tc.uefi)}).Packages(); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Only a physical, fixed, non-rotational disk counts as an SSD.
func TestSSD(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  bool
	}{
		{"no disks", nil, false},
		{"a hard disk", map[string]string{"sda/device/model": "", "sda/removable": "0", "sda/queue/rotational": "1"}, false},
		{"a hard disk and an SSD", map[string]string{"sda/device/model": "", "sda/removable": "0", "sda/queue/rotational": "1", "nvme0n1/device/model": "", "nvme0n1/removable": "0", "nvme0n1/queue/rotational": "0"}, true},
		{"a removable stick", map[string]string{"sdb/device/model": "", "sdb/removable": "1", "sdb/queue/rotational": "0"}, false},
		{"loop, zram and device-mapper", map[string]string{"loop0/removable": "0", "loop0/queue/rotational": "0", "zram0/removable": "0", "zram0/queue/rotational": "0", "dm-0/removable": "0", "dm-0/queue/rotational": "0"}, false},
	} {
		root := t.TempDir()
		for path, content := range tc.files {
			file := filepath.Join(root, "sys/block", path)
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(content+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got := SSD(root); got != tc.want {
			t.Errorf("%s: SSD = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// bind fakes a device on bus below root that is bound to driver, with a
// relative link as sysfs makes it.
func bind(t *testing.T, root, bus, device, driver string) {
	t.Helper()
	dir := filepath.Join(root, "sys/bus", bus, "devices", device)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("../../../../bus", bus, "drivers", driver), filepath.Join(dir, "driver")); err != nil {
		t.Fatal(err)
	}
}

// Only a device bound to an Intel SOF driver needs sof-firmware; a loaded
// module that nothing is bound to doesn't count.
func TestIntelSOF(t *testing.T) {
	for _, tc := range []struct {
		name, bus, driver string
		modules           []string
		want              bool
	}{
		{"no devices", "", "", nil, false},
		{"intel pci", "pci", "sof-audio-pci-intel-tgl", nil, true},
		{"intel acpi", "platform", "sof-audio-acpi-intel-byt", nil, true},
		{"amd", "pci", "snd_sof_amd_rembrandt", []string{"snd_sof", "snd_sof_amd_rembrandt"}, false},
		{"arm", "platform", "sof-audio-of-imx8", nil, false},
		{"hda, sof modules loaded", "pci", "snd_hda_intel", []string{"snd_sof", "snd_sof_pci_intel_cnl"}, false},
	} {
		root := t.TempDir()
		if tc.bus != "" {
			bind(t, root, tc.bus, "0000:00:1f.3", tc.driver)
		}
		for _, m := range tc.modules {
			if err := os.MkdirAll(filepath.Join(root, "sys/module", m), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if got := IntelSOF(root); got != tc.want {
			t.Errorf("%s: IntelSOF = %v, want %v", tc.name, got, tc.want)
		}
	}

	// As in sysfs, the bus lists its devices as links into sys/devices, and
	// the SOF device is not the first one.
	root := t.TempDir()
	for dev, driver := range map[string]string{"0000:00:0e.0": "snd_hda_intel", "0000:00:1f.3": "sof-audio-pci-intel-tgl"} {
		real := filepath.Join(root, "sys/devices/pci0000:00", dev)
		if err := os.MkdirAll(real, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../../bus/pci/drivers/"+driver, filepath.Join(real, "driver")); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(root, "sys/bus/pci/devices", dev)
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../../devices/pci0000:00/"+dev, link); err != nil {
			t.Fatal(err)
		}
	}
	if !IntelSOF(root) {
		t.Error("sysfs layout with an HDA device first: IntelSOF = false, want true")
	}
}
