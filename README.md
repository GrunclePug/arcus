# arcus

Manage Arch Linux, Debian and Ubuntu as a stack of small, swappable modules.

## Overview

`arcus` is the day-to-day manager for Arch Linux, Debian and Ubuntu: modules bundle packages, dotfiles, system files, services and groups, profiles group the modules several machines share, and each machine's host file records which are on, so the setup can be reproduced anywhere. `arcus-install` runs from the Arch ISO and installs a clean Arch system with arcus already on it. Both ship as static Go binaries.

The project is in early development: until 1.0, commands and file formats may still change.

## Features

* **Layered modules**: modules stack in order, the later one wins a shared file, and any module can be turned off in any order with the files below it restored byte for byte.
* **Profiles**: a profile such as `laptop` lists the modules a kind of machine gets; the machine's host file picks profiles and adds its own modules on top.
* **Every resource kind is reversible**: turning a module off removes the packages, units, groups and files it brought, whether arcus installed them or took them over (packages it takes over are marked explicitly installed, like the ones it installs), but never ones another module still wants or that are protected. On Arch, a package another installed package still needs stays, marked as a dependency, so pacman removes it with the last package that needs it. A dependency that the removal would take along although a module lists it, or it is protected, is marked explicitly installed first and stays. A unit whose `[Install]` section uses only `Also=` counts as enabled once all of its installable `Also=` targets are enabled; when only root can read one of these unit files, `apply` enables it every time instead. A unit another module's unit pulls in through `Also=` stays enabled, and any staying unit `systemctl disable` would take along through `Also=` is re-enabled in the same step (or refused at plan time if it can't be restored cleanly, or if disabling a bare template would wipe an unmanaged instance).
* **Reproduce an Arch profile**: a machine set up by hand ends up like a fresh install of the same profile after `arcus machine`, `apply` and `clean`.
* **Own builds on Arch**: a module can carry PKGBUILD recipes; arcus builds them with makepkg as you, installs them with pacman, and rebuilds when a recipe changes. An own build that another pending one needs to build (its `depends`, `makedepends` and `checkdepends` as `makepkg --printsrcinfo` lists them, by name or through `provides`) is built and installed in an earlier batch, and one that a package depends on is installed with it or before; unrelated builds share a batch, a batch doesn't remove what one of its builds needs, and a dependency cycle is refused before anything changes. Moving a package between `local` and `pacman` or `aur` hands over ownership without uninstalling it: moving into `local` replaces the package in place with the own build and records ownership, while moving out of `local` drops own-build tracking and leaves the custom build installed until an upstream update or manual reinstall replaces it (for a repository package, `sudo pacman -S <pkg>`). Listing the same package in both `local` and `pacman` or `aur` is refused at plan time. On machines upgraded from an older arcus, any own build previously installed over an existing package without recorded ownership is reinstalled once on the next `apply` (reusing the cached package when present, otherwise rebuilding) and from then on counts as installed by arcus.
* **AppImages**: a module can pin a vendor AppImage by URL and sha256; arcus downloads it into `$HOME` as you, updates it when the pin moves, and leaves it alone once the app updates itself.
* **Package conflicts on Arch**: an installed package that a package to install conflicts with is listed in the plan and removed right before its replacement goes in, unless a module wants it.
* **Clean on request**: `apply` never touches packages arcus didn't install; `arcus clean` removes the ones no module lists, after showing its plan.
* **Updates**: from the AUR on Arch, with `arcus update` for the latest release, checksum-verified, or from a clone with `make install`.
* **Plan, then act**: every change is shown before it runs, including diffs of changed copied files.
* **Least privilege**: arcus runs as you and asks sudo only for root steps; the root side refuses unless it recomputes exactly the steps you confirmed. Modules (which copy files into `/etc` and `/usr/local` and supply packages) and `sudo` access to `arcus` are root-equivalent: only enable modules you trust, and treat the user who runs `arcus` as an administrator.
* **State history**: every command that changes the machine is recorded in a private git repository, and `arcus rollback` puts the host file back as of any entry and applies it.
* **Crash-safe**: a write-ahead ledger is fsynced before every file change, Ctrl-C rolls back cleanly, and `arcus doctor --fix` repairs what a power loss leaves behind.
* **Plain files**: modules, profiles and the host file are TOML with comments; state is readable JSON.
* **Config apart from state**: modules and profiles can live in a dotfiles repository; what a machine has on stays on the machine.
* **Static binaries**: pure Go, no CGO; `arcus` uses the standard library, rig and a TOML parser.

## Installation

### Requirements

* Arch Linux, Debian or Ubuntu with sudo. The APT backend is tested on Debian 13, Ubuntu 24.04 and Ubuntu 26.04.
* On Arch: yay, paru or aurlock for AUR packages and `base-devel` for own builds
* git for the state history (without it, arcus works and records nothing)
* To build from source: Go 1.27.5 or newer and Make

### Arch Linux

Install `arcus-bin` (the release binary) or `arcus` (built from source) from the AUR:

```sh
yay -S arcus-bin
```

Your AUR helper then upgrades it. aurlock upgrades only what it installed itself, so with aurlock run `aurlock install arcus-bin` once, also on a system `arcus-install` set up.

An arcus installed by hand in `/usr/local/bin` hides the packaged one, so remove it: `sudo rm /usr/local/bin/arcus`. `arcus doctor` reports one that is still in the way.

### Download

On Debian and Ubuntu, or on Arch without the AUR, install the release binary. Each release on GitHub has both binaries, static and ready to run, plus `sha256sums.txt`:

```sh
curl -fsSLO https://github.com/grunclepug/arcus/releases/latest/download/arcus
curl -fsSLO https://github.com/grunclepug/arcus/releases/latest/download/sha256sums.txt
sha256sum -c --ignore-missing sha256sums.txt
sudo install -m 755 arcus /usr/local/bin/arcus
```

On the Arch ISO, download `arcus-install`, `arcus` and `sha256sums.txt` into the same directory, check them with `sha256sum -c sha256sums.txt`, and run `./arcus-install`. The new system gets that `arcus` as the package `arcus-bin`, which its AUR helper upgrades.

### Build

```sh
git clone https://github.com/grunclepug/arcus.git
cd arcus
make build
sudo make install   # optional; installs arcus only, arcus-install runs from the ISO
```

To update, pull and build as yourself, then install: `git pull && make build && sudo make install`. Building under sudo would leave a root-owned `bin/`.

Without a clone, `arcus update` replaces the installed binary with the latest release after checking it against the release's `sha256sums.txt`; `arcus doctor` asks GitHub too, and notes when a newer release is out. An arcus that a pacman package owns is left to your AUR helper: `update` refuses to replace it, and `doctor` doesn't ask.

## Usage

```sh
arcus new editor           # create ~/.config/arcus/modules/editor/module.toml
arcus new --unlisted mine   # a module of what this machine has that no module that's on lists
arcus plan editor          # show what turning it on would do
arcus on editor            # turn it on and record it in this machine's host file
arcus ls                   # every profile and module, its status and stack rank
arcus off editor           # turn it off again
arcus apply                # make the system match the host file
arcus doctor               # check state, ledgers and deployed files; list what no module declares
arcus clean                # remove packages no module lists (shows its plan, asks first)
arcus rebuild dwm-arcus    # rebuild an own build whose recipe didn't change
arcus machine              # write this machine's module: kernel, bootloader, filesystems, swap
arcus update               # replace arcus with the latest release
arcus history              # the latest entries of the state history
arcus rollback 3f2a91c     # put the host file back as of an entry and apply it
```

Run a subcommand with `--help` for its flags. Both `on` and `off` also accept flags after the module or profile, as in `arcus off editor -f`. Existing scripts can keep using single-dash long flags.

When a module that's on changes, `apply` redeploys it and the modules above it, and keeps the directories their files live in, so programs watching them keep working. If a redeploy is cut short in a way that leaves its bookkeeping behind (a crash or power loss), `plan` and `apply` stop until you run `arcus doctor --fix`, then `arcus apply`. An `arcus mv` that is cut short is finished by running the same command again; until then `plan` and `apply` stop and `arcus doctor` shows it.

To start from an Arch system you already have, write its machine module and turn it on, then let arcus list the rest:

```sh
arcus machine && arcus on machine
arcus new --unlisted mine   # explicitly installed packages, enabled units and groups no module lists
$EDITOR ~/.config/arcus/modules/mine/module.toml   # review it; delete what you don't want kept
arcus on mine              # takes over what is already there
arcus clean -n             # shows what's left: dependencies nothing needs any more
```

`--unlisted` lists packages installed explicitly (from the repositories in `pacman`, the rest in `aur`), enabled system and user units (including stock system defaults such as `getty@tty1.service`, `remote-fs.target` and `systemd-userdbd.socket`, and template instances such as `wg-quick@wg0.service`) and groups, leaving out protected packages and whatever a module that's on lists. A unit that another listed unit enables through `Also=` isn't listed again, and names a module can't hold are left out and shown. User units cover only `$XDG_CONFIG_HOME/systemd/user`, not system-wide package links in `/etc/systemd/user`. It never touches files in `/etc` or `$HOME`. Turning the module off removes everything it lists (including `getty@tty1.service` if left in it), so split it into real modules as you go. A package in `aur` that isn't on the AUR, or a unit you wrote yourself, works on this machine but needs its recipe or unit file in the module before it works on another.

`arcus doctor` also reports what the modules don't account for: a machine module older than what `arcus machine` would write, enabled system units in `/etc/systemd/system` and user units in `$XDG_CONFIG_HOME/systemd/user` and groups that no module that's on lists (following `Also=` in the unit files), dangling systemd symlinks in `/etc/systemd/system` and `$XDG_CONFIG_HOME/systemd/user`, with aurlock, approvals no module lists, and on Arch an arcus that hides the packaged one behind it in `PATH`. It only reports these; `--fix` never disables a unit, removes a symlink or a binary, leaves a group or rewrites the machine module. Without root, system files in root-only directories (such as `/etc/sudoers.d`) are listed as non-failing notes; `--fix` inspects them as root when system repairs run. Files moved aside by `-f` for known modules are also listed as non-failing notes until you inspect and remove them. On machines upgraded from an older arcus whose `base` module predates this check, add the system defaults you want kept (`getty@tty1.service`, `remote-fs.target`, `systemd-userdbd.socket`) to `base`. Any user unit a module previously adopted through a global `/etc/systemd/user` link is enabled once in `$XDG_CONFIG_HOME/systemd/user` on the next `apply`.

### Debian and Ubuntu

The manager checks `ID` and then `ID_LIKE` in `os-release` to select Pacman (`arch`, `archlinux`) or APT (`debian`, `ubuntu`), and refuses unsupported distributions. A module can list both sets of packages: Debian and Ubuntu use `packages.apt`, while Arch uses `packages.pacman`, `packages.aur` and `packages.local`. Shared modules listing both sets stay quiet; `plan` and `on` note newly selected modules, and `apply` notes changed modules, that list packages only for the other backend. A module can deploy its files, units, groups and AppImages even when it has no packages for the host.

List concrete native or architecture-independent package names in `apt`. arcus never runs `apt update`, so refresh package lists yourself before installing new packages. APT installs Recommends according to the system's settings, and arcus marks packages it installs or takes over as manual. Installing a package that conflicts with an installed package outside the same plan is refused at plan time before anything changes, rather than removing the unowned package as on Arch. Turning a module off uses `apt-get remove --no-auto-remove`, which leaves package configuration files and any transitive dependencies until `arcus clean`. Packages another installed package still needs stay installed and are marked automatic. `arcus clean` promotes listed and protected packages to manual and removes autoremovable unlisted dependencies in one pass, while keeping unlisted manual packages. Keep packages you always want in `protected` in `config.toml` (`apt`, `dpkg`, `sudo`, `sudo-rs` and `systemd` are protected by default). `arcus doctor` also reports packages left in an unfinished dpkg state.

AUR, own builds, `arcus rebuild`, `arcus new --unlisted`, and `arcus machine` are Arch-only. `arcus-install` still installs Arch from the Arch ISO.

### The Arch installer and starter config

On the Arch ISO, `arcus-install` opens a TUI that writes an install plan and runs it, or saves it to `/root/plan.toml`. Input fields accept bracketed paste, and screen text wraps to the terminal width. Without a dotfiles repository, it writes the starter config in [examples/](examples/) (`config.toml`, `profiles/` and `modules/`, including a `desktop` profile with Sway — log in on tty1 and run `sway`) to `~/.config/arcus`. `arcus-install detect` shows the hardware modules a machine needs, `arcus-install check plan.toml` validates a plan against the machine without changing anything, and `arcus-install run plan.toml` installs it.

See [examples/](examples/) for a working starter configuration laid out like `~/.config/arcus` that you can read or copy (`config.toml`, `profiles/` and `modules/`). A module is a directory with a `module.toml`, a `home/` tree that is linked into `$HOME`, a `system/` tree that is copied into `/etc` and `/usr/local` as root, and a `pkg/<name>/PKGBUILD` recipe for each own build. Copies from `system/` belong to root and get mode `0644`, or `0755` if they are executable, also where they replace a stricter file. Directories arcus creates get mode `0755`, but `.ssh` and `.gnupg` get `0700`. To plan a new or changed own build, arcus reads its PKGBUILD with `makepkg`, which runs the file's top-level code. That also goes for `plan`, `-n` and `doctor`, so read a PKGBUILD that isn't yours before you turn its module on, even with `-n`. Direct files in `home/.config/systemd/user/` and `home/.local/share/systemd/user/` (honoring `XDG_CONFIG_HOME` and `XDG_DATA_HOME`) are copied instead of linked so `systemctl --user disable` does not delete them: edits in the module need `arcus apply` (redeploying home layers above it), editing the deployed copy blocks `off` without `-f`, and drop-ins (`*.d/*.conf`) stay linked. Python bytecode caches (`__pycache__/`) in `home/` and `system/` are never deployed. The next `apply` removes those an earlier version deployed, and in `home/` also ones Python has rewritten since. When a module replaces an existing file or stacks over another module, the displaced file is kept under `.arcus/<file>/` beside the target (pruned on teardown once empty), so modules cannot contain a `.arcus` directory, and modules and profiles cannot be named `foreign`:

```toml
description = "Shared Wayland session pieces"
category  = "desktop"
requires  = ["base"]
dirs      = ["Pictures/Screenshots"]   # created if missing; removed on off only when empty
links     = { ".config/app/data" = "Sync/app/data" }   # symlinks in $HOME, both sides relative to it; removed on off only while unchanged; can't overlap a module's home/ files (replacing a staying module's deployed files with a link takes two applies)
conflicts = []
groups    = ["video"]

[packages]
pacman = ["foot", "wmenu", "waybar"]
aur    = []
local  = []                 # own builds, from pkg/<name>/
apt    = ["foot", "waybar"] # Debian and Ubuntu

[units]
system = []                 # concrete units or instances (e.g. "getty@tty1.service"), never bare templates ("getty@.service")
user   = ["mako.service"]   # managed in $XDG_CONFIG_HOME/systemd/user; off leaves package links in /etc/systemd/user alone (now = true still stops the running unit)
now    = false

[appimages.editor]          # one table per AppImage, downloaded into $HOME
url    = "https://example.org/releases/1.2.0/Editor-x86_64.AppImage"
sha256 = "<the release's sha256>"
path   = "Applications/Editor.AppImage"   # relative to $HOME; default Applications/<name>.AppImage
```

An AppImage is downloaded as your user into `<path>.arcus-tmp` beside its destination, checked against `sha256`, made executable, and put in place without replacing anything that appeared there meanwhile. Keep `path` free of the version: an app that updates itself under a new name would otherwise be downloaded again. arcus acts on the file only while it is exactly what arcus installed:

| At the path | `apply` |
|-------------|---------|
| nothing | downloads the pin |
| the pinned file, which arcus didn't install or which isn't executable | takes it over and makes it executable |
| what arcus installed, and the pin moved | downloads the new pin over it |
| what arcus installed, changed since (the app updated itself, or you replaced it) | leaves it alone, and says so whenever it checks the file's content; remove it to get the pin |
| any other file, or a directory | refuses: move it away, then apply again |

Turning the module off, or dropping the table, removes the file while it is what arcus installed; a changed one stays, is named, and is forgotten. arcus never deletes a `<path>.arcus-tmp` left by an interrupted download: the next run refuses until you remove it. As with home files, an AppImage can't go below a directory in `$HOME` that is a symlink, nor inside arcus's own data; nor where two modules that are on both put one, nor at or below a home file or home link of a module that is on; a module's home file turning into an AppImage at the same path takes two applies (remove the file, apply, then add the AppImage).

A profile is a file that lists modules in stacking order, and the host file `~/.local/state/arcus/host.toml` picks profiles and adds the machine's own modules:

```toml
# ~/.config/arcus/profiles/laptop.toml
modules = ["base", "machine", "shell", "desktop", "wl-base", "stream", "battery"]

# ~/.local/state/arcus/host.toml
profiles = ["laptop"]
modules  = ["aurora"]
```

`arcus on` and `arcus off` take a module or a profile, edit those two lists and leave the rest of the file as you wrote it. The host file is state: it stays on the machine, so turning modules on and off never changes a shared dotfiles repository. Before 0.2.0 it was `~/.config/arcus/hosts/<hostname>.toml`; until it is moved, arcus refuses to run and prints the command that moves it.

### Configuration

| Variable | Flag | Default | Description |
|----------|------|---------|-------------|
| | `-y` | off | Don't ask for confirmation |
| | `-n` | off | Only show the plan |
| | `-f` | off | `off`: also turn off modules that require it; `off`, `apply`: move files edited since deployment aside to `<dir>/.arcus/<file>/foreign` |
| | `--json` | off | `status` emits JSON. `apply`, `on`, `off` and `rollback` emit a JSON plan when used with `-n`. |
| | `--probe-sudo` | off | `status` checks passwordless sudo access to root stages |
| | `--plan-hash <sha256>` | | Refuse execution if the live plan differs from the reviewed JSON plan |
| | `--non-interactive` | off | Run unattended with a reviewed plan hash or, for `apply`, an approved dotfiles commit |
| | `--safe-dot-rev <sha1>` | | `apply`: allow routine unattended changes from this clean dotfiles commit |
| | `--fix` | off | `doctor`: apply the safe repairs |
| | `--unlisted` | off | `new` (Arch only): list what this machine has that no module that's on lists |
| | `--yes` | off | `arcus-install run`: don't ask to type the device name |
| | `--version` | | Print the version (both binaries) |
| `XDG_CONFIG_HOME` | | `~/.config` | Holds `arcus/config.toml`, `arcus/profiles/` and `arcus/modules/` |
| `XDG_STATE_HOME` | | `~/.local/state` | Holds the host file (`arcus/host.toml`) and the user half's state and ledgers in `arcus/` |
| `XDG_CACHE_HOME` | | `~/.cache` | Holds own builds, their packages and sources in `arcus/` |
| `aur_helper` in `config.toml` | | `yay` | AUR helper: `yay`, `paru` or `aurlock`. The installer always builds yay or paru from the AUR; aurlock has to come from a module's own build. |
| `protected` in `config.toml` | | Arch: base, base-devel, linux, linux-firmware, sudo, pacman, systemd, arcus, the AUR helper. APT: apt, dpkg, sudo, sudo-rs, systemd. | Extra packages arcus never removes |
| `module_dirs` in `config.toml` | | none | Extra directories of user modules |

### Passwordless sudo

If you configured unattended runs with a sudoers rule matching `arcus exec-system -stage *`, update that rule when upgrading to 0.23.0. Edit it with `visudo` and use the actual installed binary path (`/usr/bin/arcus` for the package) and login name.

```sudoers
<user> ALL=(root) NOPASSWD: /usr/local/bin/arcus exec-system --proto 1 --op stage -- *
```

This rule allows passwordless execution of root stages, including changes from user-controlled modules. Grant it only to a trusted administrator. Confirm access with `arcus status --json --probe-sudo` and check that `sudo_ready` is true.

## State and history

arcus records the machine's state in a bare git repository at `~/.local/state/arcus/history`, readable only by you: the host file, both halves' state and ledgers, and the machine module's `module.toml`, as arcus read them. It records what arcus decided and did, never the contents of the files modules deploy. The system half is recorded as it was when the entry was made.

Each command that changes the machine (`on`, `off`, `apply`, `rebuild`, `rollback`, `clean`, `machine`, `mv` of a module something selects or records, and `doctor --fix` when it repairs something) adds an entry once it is past its confirmation, named after the command line, with ` (failed)` when it failed. Plans, dry runs and declined confirmations add nothing. A change made in between, such as a hand edit of the host file or a run without git, becomes an entry of its own, `unrecorded changes`, before the next command's; the first entry on a machine with state is `history starts`.

When `~/.config/arcus` is in a git repository, as with a dotfiles repository, each entry also notes that repository's commit, and whether the config directory had uncommitted changes. Only that repository is noted, not other `module_dirs`. Recording and rollback never check out a revision of it or edit it; git may run the helpers you configured for it, as your own `git status` would.

`arcus history [count]` lists the latest entries, with the dotfiles commit and a `*` when it had changes. `arcus rollback <entry>` puts the host file's profiles and modules back as they were after that entry, keeping the rest of the file, and then does what `apply` does, with the same plan, confirmation and flags; to undo the latest command, roll back to the entry before it. It doesn't change the modules: when their repository has moved on since the entry, it says so. If a killed arcus left a lock in the history, the next commands warn and `arcus doctor --fix` removes it. To drop the history, remove its directory: `rm -rf ~/.local/state/arcus/history`.

## Development

* `make run ARGS=...`: run `arcus` locally as version `dev`.
* `make test`: run the test suite; it never touches the real system.
* `make fmt`: format the code.
* `make lint`: `go vet`, staticcheck, and a check that `arcus` doesn't depend on the TUI packages.
* `make vuln`: check the code against the Go vulnerability database with govulncheck (needs network access).
* `make build`: build `bin/arcus` and `bin/arcus-install`.
* `make release`: build both and write `bin/sha256sums.txt`. Pushing a `v*` tag that matches `VERSION` in `config.mk` makes CI publish them as a GitHub release.
* `make aur`: build the AUR packages `arcus` and `arcus-bin` of the published release `VERSION` in `bin/aur`, from the recipes in [aur/](aur/) (needs Arch and `pacman-contrib`). `aur/push.sh` pushes them to the AUR. After a release, CI does both once the repository variable `AUR_PUBLISH` is `true` and the environment `aur`, limited to `v*` tags, has the AUR account's key in the secret `AUR_SSH_KEY`.
* `make apt-test`: run the manager in Ubuntu 24.04, Ubuntu 26.04 and Debian 13 containers (needs Docker and network access for the images and packages; set `IMAGES` to override).
* `make vm-test`: boot the Arch ISO in QEMU and run `arcus-install` there (needs `qemu-base` and `edk2-ovmf`; slow).
* `make vm-try`: run the installer TUI by hand in a QEMU window; `make vm-try BOOT=1` boots what it installed (needs `qemu-ui-gtk`).
* `make clean`: remove `bin/`.

## Contributing

Fork the repository and open a pull request.

## License

MIT. See [LICENSE](LICENSE).

## Author

Chad Humphries | [Website](https://grunclepug.com/) | [GitHub](https://github.com/GrunclePug) | [More projects](https://github.com/GrunclePug?tab=repositories)
