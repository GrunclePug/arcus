# arcus

Install or adopt Arch Linux and manage it as layered modules.

![A terminal: arcus plan, on, off and rollback with a module that installs nano and brings its own .nanorc](docs/demo.gif)

## Overview

arcus manages an Arch Linux system as a stack of small, reversible modules: turning one on brings its packages, dotfiles, system files, services and groups, and turning it off removes what it brought and restores the files it covered. Profiles group the modules several machines share, and each machine's host file records which are on, so a setup can be reproduced on the next machine.

`arcus` takes over the system you have, [Debian and Ubuntu](docs/debian-ubuntu.md) included. `arcus-install` runs from the Arch ISO and installs a clean Arch system with arcus already on it. Both are static Go binaries. Try it [on the Arch system you have](#on-the-arch-system-you-have) or [from the Arch ISO](#from-the-arch-iso).

**What it isn't:** arcus is not Nix, and turning a module off doesn't return the whole machine to an earlier state. arcus takes no snapshots and doesn't pin the versions of repository or AUR packages: `pacman -Syu` still moves the system forward. `arcus rollback` restores which modules are on, not old package versions or old module contents.

**Other tools:** [decman](https://github.com/kiviktnm/decman) manages the packages, dotfiles and systemd units of an Arch system, [aconfmgr](https://github.com/CyberShadow/aconfmgr) its packages and the files in `/etc`, [metapac](https://github.com/ripytide/metapac) (the successor of [pacdef](https://github.com/steven-omaha/pacdef)) manages package lists across many package managers, and [stow](https://github.com/aspiers/stow) and [chezmoi](https://www.chezmoi.io/) manage dotfiles.

**Stability:** until 1.0, commands and file formats may change. arcus refuses an old file rather than misread it, and says what to run.

## Quickstart

### On the Arch system you have

Install the latest release. If git is installed too, arcus records each change, and `arcus rollback` can go back to it.

```sh
curl -fsSL --remote-name-all https://github.com/grunclepug/arcus/releases/latest/download/{arcus,sha256sums.txt}
sha256sum -c --ignore-missing sha256sums.txt
sudo install -m 755 arcus /usr/local/bin/arcus
```

Then let arcus write two modules from what the machine has: one with what it needs to boot, and one with your other packages, enabled units and groups. Each `on` shows its plan and asks first.

```sh
arcus machine               # the kernel, bootloader, filesystems and swap
arcus on machine
arcus new --unlisted mine   # everything else
```

Look through `~/.config/arcus/modules/mine/module.toml` and delete what you don't want kept. Turning the module on takes over the rest, and `arcus clean -n` shows what no module lists:

```sh
arcus on mine
arcus clean -n
```

This is not an undo point: turning `mine` off, or rolling back to before it, removes everything it lists, also what you had before arcus. From here, split it into real modules as you go. [Bringing an existing Arch system under arcus](docs/existing-system.md) has the details. On Debian and Ubuntu, `arcus machine` and `--unlisted` don't exist: [start from a module of your own](docs/debian-ubuntu.md#starting-from-an-existing-system).

### From the Arch ISO

Boot the [Arch ISO](https://archlinux.org/download/), get online, and run:

```sh
curl -fsSL --remote-name-all https://github.com/grunclepug/arcus/releases/latest/download/{arcus-install,arcus,sha256sums.txt}
sha256sum -c sha256sums.txt
chmod +x arcus-install arcus
./arcus-install
```

The installer asks for a disk, a user and modules, or for the git repository your dotfiles are in, and shows the plan. It erases the disk only after you type its name. For a desktop without a configuration of your own, pick the `desktop` profile; after the reboot, log in on tty1 and run `sway`. More in [The Arch installer](docs/installer.md).

## Features

* **Layered modules**: modules stack in order, the later one wins a shared file, and any module can be turned off in any order with the files below it restored byte for byte.
* **Plan, then act**: every change is shown before it runs, with diffs of changed copied files and the dependencies that come or go along, and is asked about once.
* **Only what you asked for**: `apply` leaves packages alone that arcus neither installed nor took over, unless one conflicts with a package it installs; `arcus clean` removes the ones no module lists, after showing its plan.
* **Own builds and AppImages**: a module can carry PKGBUILD recipes, which arcus builds as you and rebuilds when they change, and pin vendor AppImages by checksum.
* **State history**: every command that changes the machine is recorded in a private git repository, and `arcus rollback` turns the same modules on as at any entry.
* **Least privilege**: arcus runs as you and asks sudo only for root steps, which must be exactly the ones you confirmed.
* **Crash-safe**: a ledger is written to disk before every file change, Ctrl-C rolls back cleanly, and `arcus doctor --fix` repairs what a power loss leaves behind.
* **Plain files**: modules, profiles and the host file are TOML with comments, and state is readable JSON.
* **Config apart from state**: modules and profiles can live in a dotfiles repository, and what a machine has on stays on the machine.
* **Static binaries**: pure Go, no CGO; `arcus` uses the standard library, rig and a TOML parser.

A module can do anything root can, so only turn on modules you trust.

## Installation

### Requirements

* Arch Linux, Debian or Ubuntu with sudo
* git for the state history and `arcus rollback` (without it, arcus works and records nothing)
* On Arch: yay, paru or aurlock for AUR packages, and `base-devel` for own builds
* To build from source: Go 1.27.5 or newer and Make

### Build

Each [release](https://github.com/grunclepug/arcus/releases) has both binaries, as in the [quickstart](#quickstart). To build them yourself:

```sh
git clone https://github.com/grunclepug/arcus.git
cd arcus
make build
sudo make install   # optional; installs arcus only, arcus-install runs from the ISO
```

### Updating

`arcus update` replaces the installed binary with the latest release after checking it against the release's `sha256sums.txt`. `arcus doctor` asks GitHub too, and notes when a newer release is out.

From a clone, pull and build as yourself, then install: `git pull && make build && sudo make install`. Building under sudo would leave a root-owned `bin/`.

## Usage

```sh
arcus new editor        # create the module ~/.config/arcus/modules/editor to fill in
arcus plan editor       # show what turning it on would do
arcus on editor         # turn it on and record it in this machine's host file
arcus off editor        # turn it off again
arcus ls                # every profile and module, its status and stack rank
arcus apply             # make the system match the modules and the host file
arcus doctor            # check state and deployed files, and list what no module declares
arcus clean             # remove packages no module lists
arcus history           # the latest entries of the state history
arcus rollback <entry>  # turn the same modules on as at an entry
```

A module lists packages, units and groups in its `module.toml` and keeps dotfiles in `home/`:

```toml
description = "nano, with line numbers"

[packages]
pacman = ["nano"]
```

A command that changes the machine shows its plan and asks once. Enter is a yes to a plan that only adds or updates, and a no to one that removes, replaces or disables something ([the exact list](docs/configuration.md#confirmation)).

`arcus help` lists every command. [examples/](examples/) is a working starter configuration to read or copy.

## Documentation

* [Modules, profiles and the host file](docs/modules.md): every field of `module.toml`, own builds, AppImages, and what turning a module off does.
* [Bringing an existing Arch system under arcus](docs/existing-system.md): the machine module and `arcus new --unlisted`.
* [Debian and Ubuntu](docs/debian-ubuntu.md): what is different with APT.
* [The Arch installer](docs/installer.md): `arcus-install` and its plan files.
* [Configuration](docs/configuration.md): flags, `config.toml`, directories, and passwordless sudo.
* [State and history](docs/state.md): what is recorded, rolling back, and interrupted runs.
* [What `arcus doctor` checks](docs/doctor.md).

## A real configuration

[dot](https://github.com/grunclepug/dot) is the configuration arcus was written for: profiles for laptops, a desktop PC and a headless machine, with their modules, in [`config/arcus/`](https://github.com/grunclepug/dot/tree/master/config/arcus). Its [guide](https://github.com/grunclepug/dot/blob/master/config/arcus/GUIDE.md) covers a machine from the install to daily use. This is the desktop its `stream` and `h2o` modules bring, with the window manager [stream](https://github.com/grunclepug/stream):

![stream with the h2o theme: waybar with tags, layout and status over the h2o wallpaper](https://raw.githubusercontent.com/grunclepug/stream/master/docs/screenshot.png)

## Development

* `make run ARGS=...`: run `arcus` locally as version `dev`.
* `make test`: run the test suite; it never touches the real system.
* `make fmt`: format the code.
* `make lint`: `go vet`, staticcheck, and a check that `arcus` doesn't depend on the TUI packages.
* `make vuln`: check the code against the Go vulnerability database with govulncheck (needs network access).
* `make build`: build `bin/arcus` and `bin/arcus-install`.
* `make release`: build both and write `bin/sha256sums.txt`. Pushing a `v*` tag that matches `VERSION` in `config.mk` makes CI publish them as a GitHub release.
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
