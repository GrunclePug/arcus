package system

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPackagesForRelease(t *testing.T) {
	for _, tc := range []struct {
		name, release, want, wantErr string
	}{
		{"Arch", "NAME=\"Arch Linux\"\nID=arch\n", "pacman", ""},
		{"Arch alias", "ID=archlinux\n", "pacman", ""},
		{"Debian 13", "ID=debian\nVERSION_ID=\"13\"\n", "apt", ""},
		{"Ubuntu 24.04", "ID=ubuntu\nID_LIKE=debian\nVERSION_ID=\"24.04\"\n", "apt", ""},
		{"Arch derivative", "ID=endeavouros\nID_LIKE=\"arch\"\n", "pacman", ""},
		{"Arch derivative alias", "ID=example\nID_LIKE=\"archlinux\"\n", "pacman", ""},
		{"Debian derivative", "ID=example\nID_LIKE='ubuntu debian'\n", "apt", ""},
		{"ID wins over ID_LIKE", "ID=arch\nID_LIKE=debian\n", "pacman", ""},
		{"unknown", "ID=fedora\nID_LIKE=\"rhel notdebian\"\n", "", `unsupported distribution "fedora"`},
		{"missing IDs", "", "", "unsupported distribution"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend, err := packagesForRelease(tc.release)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if backend.Name() != tc.want {
				t.Fatalf("backend = %s, want %s", backend.Name(), tc.want)
			}
		})
	}
}

func TestParseAptInstalled(t *testing.T) {
	out := "libc6\tamd64\tii \nlibc6\ti386\tii \nforeign-only\tarm64\tii \n" +
		"held\tamd64\thi \ncommon\tall\tii \n" +
		"unpacked\tamd64\tiU \nhalfconf\tamd64\tiF \nhalfinst\tamd64\tiH \n" +
		"trigwait\tamd64\tiW \ntrigpend\tamd64\tit \n" +
		"removed\tamd64\trc \npurged\tamd64\tpn \nuninst\tamd64\tun \n"
	want := map[string]bool{
		"libc6": true, "libc6:i386": true, "foreign-only:arm64": true,
		"held": true, "common": true,
		"unpacked": true, "halfconf": true, "halfinst": true,
		"trigwait": true, "trigpend": true,
	}
	if got := parseAptInstalled(out, "amd64"); !maps.Equal(got, want) {
		t.Errorf("installed = %v, want %v", got, want)
	}
}

func TestParseAptUnfinished(t *testing.T) {
	out := "ok\tamd64\tii \nheld\tamd64\thi \n" +
		"trigwait\tamd64\tiW \ntrigpend\tamd64\tit \n" +
		"removed\tamd64\trc \nuninst\tamd64\tun \n" +
		"unpacked\tamd64\tiU \nhalfconf\tamd64\tiF \n" +
		"halfinst\tamd64\tiH \nreinst-cfg\tamd64\trcR\n" +
		"foreign\ti386\tiFR\n"
	want := []string{
		"foreign:i386 (iFR)",
		"halfconf (iF)",
		"halfinst (iH)",
		"reinst-cfg (rcR)",
		"unpacked (iU)",
	}
	if got := parseAptUnfinished(out, "amd64", nil); !slices.Equal(got, want) {
		t.Errorf("unfinished = %v, want %v", got, want)
	}
	listed := map[string]bool{"ok": true, "halfconf": true, "foreign": true}
	if got := parseAptUnfinished(out, "amd64", listed); !slices.Equal(got, []string{"halfconf (iF)"}) {
		t.Errorf("unfinished listed packages = %v", got)
	}
}

func TestParseAptManual(t *testing.T) {
	out := "apt\nlibc6:amd64\nlibc6:i386\ncommon:all\n\n"
	want := map[string]bool{"apt": true, "libc6": true, "libc6:i386": true, "common": true}
	if got := parseAptManual(out, "amd64"); !maps.Equal(got, want) {
		t.Errorf("manual = %v, want %v", got, want)
	}
}

func TestDetectPackagesFallback(t *testing.T) {
	root := t.TempDir()
	backend, err := DetectPackages(root)
	if err != nil || backend.Name() != "pacman" {
		t.Fatalf("missing os-release: backend = %v, err = %v", backend, err)
	}
	dir := filepath.Join(root, "usr/lib")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "os-release"), []byte("ID=ubuntu\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	backend, err = DetectPackages(root)
	if err != nil || backend.Name() != "apt" {
		t.Fatalf("fallback os-release: backend = %v, err = %v", backend, err)
	}
	etc := filepath.Join(root, "etc")
	if err := os.MkdirAll(etc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(etc, "os-release"), []byte("ID=fedora\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := DetectPackages(root); err == nil || !strings.Contains(err.Error(), `unsupported distribution "fedora"`) {
		t.Fatalf("unsupported os-release: err = %v", err)
	}
	if err := os.Remove(filepath.Join(etc, "os-release")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(etc, "os-release"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := DetectPackages(root); err == nil {
		t.Fatal("expected read error when /etc/os-release is a directory")
	}
}

func TestAptChangeFrontend(t *testing.T) {
	dir := t.TempDir()
	for name, script := range map[string]string{
		"dpkg": "echo amd64",
		"apt-get": `case "$*" in
  "-s "*" install -- replaced:native") echo 'Inst substitute (1)'; exit 0 ;;
  "-s "*) echo 'Inst pkg [1] (1:2+b1 Debian:13/stable [amd64]) []'; exit 0 ;;
esac
printf '%s|%s\n%s\n' "$DEBIAN_FRONTEND" "$UCF_FORCE_CONFFOLD" "$*"`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("DEBIAN_FRONTEND", "readline")
	t.Setenv("UCF_FORCE_CONFFOLD", "")
	for _, tc := range []struct {
		yes            bool
		nonInteractive bool
		frontend       string
		ucf            string
		wantConfold    bool
	}{
		{false, false, "readline", "", false},
		{true, false, "noninteractive", "", false},
		{true, true, "noninteractive", "1", true},
	} {
		var out strings.Builder
		r := &Runner{Stdout: &out, NoConfirm: tc.yes, NonInteractive: tc.nonInteractive}
		if err := (Apt{}).Install(r, []string{"pkg"}); err != nil {
			t.Fatal(err)
		}
		header, args, _ := strings.Cut(out.String(), "\n")
		frontend, ucf, _ := strings.Cut(header, "|")
		hasConfold := strings.Contains(args, "Dpkg::Options::=--force-confold")
		if frontend != tc.frontend || ucf != tc.ucf || strings.Contains(args, " -y ") != tc.yes || hasConfold != tc.wantConfold {
			t.Errorf("NoConfirm=%v NonInteractive=%v: frontend=%q ucf=%q args=%q", tc.yes, tc.nonInteractive, frontend, ucf, args)
		}
		if !strings.HasSuffix(args, " install -- pkg:native=1:2+b1\n") {
			t.Errorf("args = %q, want the version from the simulation", args)
		}
	}

	var out strings.Builder
	err := (Apt{}).Install(&Runner{Stdout: &out}, []string{"replaced"})
	if err == nil || !strings.Contains(err.Error(), "would not install replaced") || out.Len() > 0 {
		t.Errorf("requested package that is virtual by now: %v, ran %q", err, out.String())
	}
}

func TestAptCheckSimulatesInstall(t *testing.T) {
	dir := t.TempDir()
	for name, script := range map[string]string{
		"apt-cache": "printf 'Package: incoming\\n'",
		"dpkg":      "echo amd64",
		"apt-mark":  "exit 0",
		"apt-get": `printf '%s\n' "$*" >> "$APT_TEST_LOG"
case "$*" in
  *' --no-remove '*':native') echo 'E: Packages need to be removed but remove is disabled.' >&2; exit 100 ;;
  # While outgoing stays, APT upgrades it and installs what only it needs.
  *' install -- incoming:native') printf 'Inst dependency (1)\nInst incoming (1)\nInst outgoing [1] (2)\nInst substitute (1)\n' ;;
  *' install -- incoming:native outgoing:native-') printf 'Remv outgoing [1]\nInst dependency (1)\nInst incoming (1)\n' ;;
  *' APT::Get::CallResolver=false '*' install -- dependency:native incoming:native substitute:native outgoing:native-'|\
  *' APT::Get::CallResolver=false '*' install -- dependency:native incoming:native outgoing:native-') printf '%s' "$APT_TEST_RESULT" ;;
  *) echo 'unexpected APT transaction' >&2; exit 1 ;;
esac`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	log := filepath.Join(dir, "apt-get.log")
	t.Setenv("APT_TEST_LOG", log)

	a := Apt{}
	install, remove := []string{"incoming"}, []string{"outgoing"}
	if _, err := a.Check(install, nil); err == nil || !strings.Contains(err.Error(), "remove is disabled") {
		t.Errorf("install without planned removal: %v", err)
	}
	t.Setenv("APT_TEST_RESULT", "Remv outgoing:amd64 [1]\nInst incoming (1)\n")
	if kept, err := a.Check(install, remove); err != nil || len(kept) > 0 {
		t.Errorf("install with planned removal: kept %v, error %v", kept, err)
	}
	t.Setenv("APT_TEST_RESULT", "Remv outgoing [1]\nRemv extra:i386 [1]\nInst incoming (1)\n")
	if _, err := a.Check(install, remove); err == nil || !strings.Contains(err.Error(), "would also remove extra:i386") {
		t.Errorf("install with unplanned removal: %v", err)
	}
	t.Setenv("APT_TEST_RESULT", "Inst outgoing [1] (2)\nInst incoming (1)\n")
	if _, err := a.Check(install, remove); err == nil || !strings.Contains(err.Error(), "would not remove outgoing") {
		t.Errorf("install that skipped planned removal: %v", err)
	}
	t.Setenv("APT_TEST_RESULT", "Remv outgoing [1]\n")
	if _, err := a.Check(install, remove); err == nil || !strings.Contains(err.Error(), "would not install incoming") {
		t.Errorf("install that skipped requested package: %v", err)
	}
	out, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(calls) != 11 || !strings.HasSuffix(calls[4], " install -- dependency:native incoming:native outgoing:native-") {
		t.Fatalf("expected the exchange simulated last as it will run, got %q", calls)
	}
	for _, call := range calls {
		if !strings.HasPrefix(call, "-s -y -c ") || !strings.Contains(call, "APT::Get::Mark-Auto=false") || !strings.Contains(call, "APT::Get::Only-Upgrade=false") {
			t.Errorf("unexpected simulation flags: %s", call)
		}
	}
}

func TestAptCheckKeepsIncomingDependencies(t *testing.T) {
	dir := t.TempDir()
	for name, script := range map[string]string{
		"apt-cache": "printf 'Package: incoming\\n'",
		"dpkg":      "echo amd64",
		"apt-mark": `test "$1" = -f && test "$*" = "-f $2 -o APT::Cmd::Pattern-Only=true auto -- library:native other:native protected:native" || exit 1
printf 'temporary marks\n' > "$2"`,
		"apt-get": `case "$*" in
  *' install -- incoming:native recommended:native library:native- other:native- protected:native-'|\
  *' install -- incoming:native recommended:native other:native- library:native-'|\
  *' install -- incoming:native recommended:native other:native- protected:native- library:native-')
    printf 'The following packages have unmet dependencies:\n recommended : Depends: library\n'
    exit 100 ;;
  *' --auto-remove '*RecommendsImportant=true*SuggestsImportant=false*' install -- incoming:native'|\
  *RecommendsImportant=false*' --auto-remove '*' install -- incoming:native recommended:native')
    marks=
    for option; do
      case $option in Dir::State::extended_states=*) marks=${option#*=} ;; esac
    done
    grep -qx 'temporary marks' "$marks" || exit 1
    case "$*" in *RecommendsImportant=true*) printf 'Inst incoming (1)\nInst recommended (1)\n%s' "$APT_TEST_RESOLVED"; exit 0 ;; esac
    printf 'Remv other [1]\nInst incoming (1)\n' ;;
  *' install -- incoming:native recommended:native other:native-')
    if [ -n "$APT_TEST_RESOLVED" ]; then
      printf 'The following packages have unmet dependencies:\n incoming : Conflicts: helper\n'
      exit 100
    fi
    printf 'Remv other [1]\nInst incoming (1)\n' ;;
  *' install -- incoming:native recommended:native other:native- protected:native-'|\
  *' install -- incoming:native other:native- protected:native-')
    printf 'Remv other [1]\nRemv protected [1]\nInst incoming (1)\nInst recommended (1)\n%s' "$APT_TEST_EXTRA" ;;
  *) echo 'unexpected APT transaction' >&2; exit 1 ;;
esac`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("APT_TEST_EXTRA", "")
	t.Setenv("APT_TEST_RESOLVED", "")

	install, remove := []string{"incoming"}, []string{"library", "other", "protected"}
	a := Apt{}
	if kept, err := a.Check(install, remove); err != nil || !slices.Equal(kept, []string{"library"}) {
		t.Fatalf("install with outgoing dependency: kept %v, error %v", kept, err)
	}
	t.Setenv("APT_TEST_EXTRA", "Remv extra [1]\n")
	if _, err := a.Check(install, remove); err == nil || !strings.Contains(err.Error(), "would also remove extra") {
		t.Fatalf("install retry with unplanned removal: %v", err)
	}
	t.Setenv("APT_TEST_RESOLVED", "Remv helper [1]\n")
	if _, err := a.Check(install, remove); err == nil || !strings.Contains(err.Error(), "would also remove helper") {
		t.Fatalf("install that conflicts with a package that stays: %v", err)
	}
}

func TestAptExchange(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	for name, script := range map[string]string{
		"dpkg": "echo amd64",
		"dpkg-query": `for p in incoming dependency libraries tool; do printf '%s\tamd64\tii \n' "$p"; done
printf 'missing\tamd64\tun \n'`,
		"apt-mark": `case "$*" in showmanual) echo tool; exit 0 ;; esac
printf 'apt-mark %s\n' "$*" >> "$APT_TEST_LOG"`,
		"apt-get": `case "$*" in
*'-s '*' install -- replaced:native outgoing:native-') echo 'Inst substitute (1)'; exit 0 ;;
*'-s '*' install -- incoming:native outgoing:native-')
  printf 'Inst dependency (1)\nInst incoming (1)\nInst libraries [1] (2)\nInst missing (1)\nInst tool [1] (2)\nRemv unplanned [1]\n'
  exit 0 ;;
esac
printf 'apt-get %s\n' "$*" >> "$APT_TEST_LOG"
exit "$APT_TEST_EXIT"`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("APT_TEST_LOG", log)

	// The marks follow the transaction even if it fails: packages that it
	// installed or upgraded for another keep or get the auto mark, the
	// requested one and those marked manual before don't.
	want := "apt-get -o APT::Cmd::Pattern-Only=true -o APT::Get::AutomaticRemove::Kernels=false -y" +
		" --no-auto-remove --no-purge -o APT::Get::CallResolver=false -o APT::Get::Mark-Auto=false -o APT::Get::Only-Upgrade=false" +
		" install -- incoming:native=1 dependency:native=1 libraries:native=2 missing:native=1 tool:native=2 outgoing:native-\n" +
		"apt-mark -o APT::Cmd::Pattern-Only=true auto -- dependency:native libraries:native\n"
	for _, exit := range []string{"0", "100"} {
		t.Setenv("APT_TEST_EXIT", exit)
		err := (Apt{}).Exchange(&Runner{NoConfirm: true}, []string{"incoming"}, []string{"outgoing"})
		if (err != nil) != (exit != "0") {
			t.Errorf("exit %s: error %v", exit, err)
		}
		got, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("exit %s ran:\n%swant:\n%s", exit, got, want)
		}
		if err := os.Remove(log); err != nil {
			t.Fatal(err)
		}
	}

	// APT may name another package for a requested one that is virtual by now.
	if err := (Apt{}).Exchange(&Runner{NoConfirm: true}, []string{"replaced"}, []string{"outgoing"}); err == nil || !strings.Contains(err.Error(), "would not install replaced") {
		t.Errorf("requested package that is gone: %v", err)
	}
	if _, err := os.Stat(log); err == nil {
		t.Error("the exchange ran without the requested package")
	}
}

func TestAptCheckRemoveVerifiesOutputAndPinsKernels(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "apt-get.log")
	for name, script := range map[string]string{
		"dpkg": "echo amd64",
		"apt-get": `printf '%s\n' "$*" >> "$APT_TEST_LOG"
printf '%s' "$APT_TEST_RESULT"`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("APT_TEST_LOG", log)

	a := Apt{}
	t.Setenv("APT_TEST_RESULT", "Remv pkg:amd64 [1]\n")
	if err := a.CheckRemove([]string{"pkg"}); err != nil {
		t.Fatalf("clean removal failed: %v", err)
	}
	t.Setenv("APT_TEST_RESULT", "Remv pkg [1]\nPurg extra [1]\n")
	if err := a.CheckRemove([]string{"pkg"}); err == nil || !strings.Contains(err.Error(), "would also remove extra") {
		t.Fatalf("unexpected purge: %v", err)
	}
	t.Setenv("APT_TEST_RESULT", "Remv pkg [1]\nInst substitute (1)\n")
	if err := a.CheckRemove([]string{"pkg"}); err == nil || !strings.Contains(err.Error(), "would also install substitute") {
		t.Fatalf("unexpected substitute install: %v", err)
	}
	var out strings.Builder
	if err := a.Remove(&Runner{Stdout: &out, NoConfirm: true}, []string{"pkg"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(strings.TrimSpace(string(data))) {
		if !strings.Contains(line, "APT::Get::AutomaticRemove::Kernels=false") {
			t.Errorf("apt-get call missing kernel pin: %s", line)
		}
	}
}

func TestAptSplitReleaseFixpoint(t *testing.T) {
	// b depends on a, and an unrelated installed package depends on c.
	// Neither a nor b is in unrequired; pass 1 can only drop b, and pass 2
	// must then drop a once b is in the removal set.
	unmet := "The following packages have unmet dependencies:\n"
	check := func(names []string) error {
		has := func(n string) bool { return slices.Contains(names, n) }
		if has("c") {
			return &aptTestErr{unmet + " consumer : Depends: c"}
		}
		if has("a") && !has("b") {
			return &aptTestErr{unmet + " b : Depends: a"}
		}
		return nil
	}
	kept, err := aptSplitRelease([]string{"a", "b", "c"}, nil, check)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(kept, []string{"c"}) {
		t.Errorf("kept = %v, want [c]", kept)
	}
}

type aptTestErr struct{ msg string }

func (e *aptTestErr) Error() string { return e.msg }

func TestParseAptConfigShell(t *testing.T) {
	got, err := parseAptConfigShell("EXT='/var/lib/apt/extended_states'\n", "EXT")
	if err != nil || got != "/var/lib/apt/extended_states" {
		t.Fatalf("got (%q, %v)", got, err)
	}
	got, err = parseAptConfigShell("EXT='/tmp/a'\\''b/extended_states'\n", "EXT")
	if err != nil || got != "/tmp/a'b/extended_states" {
		t.Fatalf("escaped quote: got (%q, %v)", got, err)
	}
	if _, err := parseAptConfigShell("", "EXT"); err == nil {
		t.Fatal("expected error for missing key")
	}
}

func TestAptUnrequiredPromotesCopy(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "extended_states")
	const initial = "keep\ndep\norphan\n"
	if err := os.WriteFile(live, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{
		"dpkg":       "echo amd64",
		"apt-config": `printf "EXT='%s'\n" "$APT_TEST_STATES"`,
		"apt-mark": `test "$1" = -f && test "$2" != "$APT_TEST_STATES" || exit 1
awk '$0 != "keep"' "$2" > "$2.tmp" && mv "$2.tmp" "$2"`,
		"apt-get": `marks=
for arg; do
  case $arg in Dir::State::extended_states=*) marks=${arg#*=} ;; esac
done
test -n "$marks" && test "$marks" != "$APT_TEST_STATES" || exit 1
if grep -qx 'keep' "$marks"; then
  printf 'Remv keep [1]\nRemv dep [1]\nRemv orphan [1]\n'
else
  printf 'Remv orphan [1]\n'
fi`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("APT_TEST_STATES", live)

	got, err := (Apt{}).Unrequired([]string{"keep"})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]bool{"orphan": true}; !maps.Equal(got, want) {
		t.Errorf("unrequired = %v, want %v", got, want)
	}
	after, err := os.ReadFile(live)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != initial {
		t.Fatalf("live extended_states modified: %q", after)
	}

	// Missing extended_states is treated as empty; an unreadable directory fails.
	t.Setenv("APT_TEST_STATES", filepath.Join(dir, "missing"))
	if _, err := (Apt{}).Unrequired([]string{"keep"}); err != nil {
		t.Fatalf("missing extended_states failed: %v", err)
	}
	t.Setenv("APT_TEST_STATES", dir)
	if _, err := (Apt{}).Unrequired([]string{"keep"}); err == nil {
		t.Fatal("expected read error when extended_states path is a directory")
	}
}

func TestAptCheckCandidates(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "apt-cache.log")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$APT_CACHE_LOG"
case "$APT_CACHE_MODE" in
  ok) printf 'Package: good\n\n' ;;
  mixed) printf 'Package: good\n\n' ;;
  notfound) echo 'E: No packages found' >&2; exit 100 ;;
  notfound30) echo 'Error: No packages found' >&2; exit 100 ;;
  corrupt) echo 'E: Problem parsing dependency' >&2; exit 100 ;;
  fail) echo 'E: Unexpected error' >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "apt-cache"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("APT_CACHE_LOG", log)

	a := Apt{}
	t.Setenv("APT_CACHE_MODE", "ok")
	if err := a.checkCandidates([]string{"good"}); err != nil {
		t.Fatalf("concrete package failed: %v", err)
	}
	t.Setenv("APT_CACHE_MODE", "mixed")
	if err := a.checkCandidates([]string{"good", "awk"}); err == nil || !strings.Contains(err.Error(), "no APT candidate for awk; list concrete packages") {
		t.Fatalf("mixed virtual package: %v", err)
	}
	t.Setenv("APT_CACHE_MODE", "notfound")
	if err := a.checkCandidates([]string{"missing-a", "missing-b"}); err == nil || !strings.Contains(err.Error(), "no APT candidate for missing-a missing-b; list concrete packages") {
		t.Fatalf("all-unknown packages: %v", err)
	}
	t.Setenv("APT_CACHE_MODE", "notfound30")
	if err := a.checkCandidates([]string{"missing-a"}); err == nil || !strings.Contains(err.Error(), "no APT candidate for missing-a; list concrete packages") {
		t.Fatalf("output-version 30 notfound: %v", err)
	}
	t.Setenv("APT_CACHE_MODE", "corrupt")
	if err := a.checkCandidates([]string{"good"}); err == nil || strings.Contains(err.Error(), "list concrete packages") || !strings.Contains(err.Error(), "Problem parsing dependency") {
		t.Fatalf("unrelated exit-100 error should not be masked: %v", err)
	}
	t.Setenv("APT_CACHE_MODE", "fail")
	if err := a.checkCandidates([]string{"good"}); err == nil || strings.Contains(err.Error(), "list concrete packages") {
		t.Fatalf("non-100 error should not be masked: %v", err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(strings.TrimSpace(string(data))) {
		if !strings.Contains(line, "APT::Cache::ShowVirtuals=false") {
			t.Errorf("apt-cache call missing ShowVirtuals=false: %s", line)
		}
	}
}

func TestAptBrokenDependencies(t *testing.T) {
	for _, tc := range []struct {
		name, msg string
		want      bool
	}{
		{"classic header", "The following packages have unmet dependencies:\n foo : Depends: bar\n", true},
		{"output version 30 header", "Unsatisfied dependencies:\n foo : Depends: bar\n", true},
		{"unrelated error", "E: Held packages were changed\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := aptBrokenDependencies(&aptTestErr{tc.msg}); got != tc.want {
				t.Errorf("aptBrokenDependencies = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRunInNonInteractiveTreatsWaitDelayAsSuccess(t *testing.T) {
	var stdout, stderr bytes.Buffer
	r := &Runner{
		Stdout:         &stdout,
		Stderr:         &stderr,
		NonInteractive: true,
		waitDelay:      100 * time.Millisecond,
	}
	// Child prints output, spawns a background grandchild that inherits stdout/stderr,
	// and immediately exits 0. Go closes the pipes after WaitDelay and returns
	// exec.ErrWaitDelay, which runIn must treat as success rather than failing the stage.
	if err := r.runIn("", nil, "/bin/sh", "-c", "printf 'done\\n'; sleep 2 & exit 0"); err != nil {
		t.Fatalf("expected exit-0 with lingering grandchild pipe to succeed via WaitDelay, got: %v", err)
	}
	if !strings.Contains(stdout.String(), "done") {
		t.Fatalf("expected stdout to capture child output, got %q", stdout.String())
	}
	// Non-zero exit must still fail even when a grandchild lingers.
	if err := r.runIn("", nil, "/bin/sh", "-c", "sleep 2 & exit 1"); err == nil {
		t.Fatal("expected non-zero exit to fail")
	}
}
