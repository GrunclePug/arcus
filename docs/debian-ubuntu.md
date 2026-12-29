# Debian and Ubuntu

arcus manages Debian and Ubuntu too, with APT. It is tested on Debian 13, Ubuntu 24.04 and Ubuntu 26.04. It checks `ID` and then `ID_LIKE` in `os-release` to select Pacman (`arch`, `archlinux`) or APT (`debian`, `ubuntu`), and refuses unsupported distributions.

AUR packages, own builds, `arcus rebuild`, `arcus new --unlisted` and `arcus machine` are Arch-only, and `arcus-install` installs only Arch, from the Arch ISO.

## Starting from an existing system

Install `curl`, and `git` for the state history, then arcus as in the [quickstart](../README.md#on-the-arch-system-you-have):

```sh
sudo apt install curl git
curl -fsSL --remote-name-all https://github.com/grunclepug/arcus/releases/latest/download/{arcus,sha256sums.txt}
sha256sum -c --ignore-missing sha256sums.txt
sudo install -m 755 arcus /usr/local/bin/arcus
```

`arcus new mine` creates an empty module to fill in. `arcus new --unlisted` is Arch-only, because the Debian and Ubuntu installers mark much of the base system as manually installed, and a module of all that couldn't be turned off safely. This lists the packages worth a look, to copy into a module by hand:

```sh
apt list -qq '?installed ?not(?automatic) ?not(?reverse-depends(?installed))
  ?not(?or(?priority(required), ?priority(important), ?priority(standard)))' 2>/dev/null | cut -d/ -f1
```

These are the manually installed packages that aren't part of the base system and that no installed package depends on. A few of the installer's own are among them, such as the kernel, the boot loader and `sudo`: leave those out of the module.

## Packages in modules shared with Arch

A module can list both sets of packages: Debian and Ubuntu use `packages.apt`, while Arch uses `packages.pacman`, `packages.aur` and `packages.local`. A module deploys its files, units, groups and AppImages even when it has no packages for the host.

Shared modules listing both sets stay quiet. For modules that list packages only for the other backend, `plan` and `on` note newly selected ones, and `apply` notes changed ones.

## How arcus uses APT

* **Names**: list concrete native or architecture-independent package names in `apt`.
* **Package lists**: arcus never runs `apt update`, so refresh them yourself before installing new packages. If they change during a run, and a listed package is gone or has another version than arcus has just seen, APT refuses and no package changes. Run the command again then. arcus names versions for this, so if two repositories have different builds of the same version, APT takes the one listed first, whatever their priorities.
* **Installing**: APT installs Recommends according to the system's settings, and arcus marks packages it installs or takes over as manual.
* **Conflicts**: installing a package that conflicts with an installed one outside the same plan is refused when planning, before anything changes. On Arch, the unowned package would be removed.
* **Replacing a package**: a plan that both installs and removes packages does it in one APT transaction, so one provider can replace another that an installed package needs, such as `mawk` by `gawk`, or one mail server by another. It removes nothing that the plan doesn't show. Dependencies are installed without being listed, also one that another package needs instead of the outgoing one.
* **Replacing a package whose dependencies conflict**: if the new package conflicts with dependencies of the outgoing one (`postfix` with the `exim4-base` and `exim4-config` of `exim4-daemon-light`), the plan stops and names them. List them where the outgoing package is listed, apply, then switch.
* **Turning a module off** uses `apt-get remove --no-auto-remove`, which leaves package configuration files, and any transitive dependencies until `arcus clean`. Packages another installed package still needs stay installed and are marked automatic.
* **`arcus clean`** marks listed and protected packages as manual and removes autoremovable unlisted dependencies in one pass. It keeps unlisted manual packages.
* **Protected packages**: `apt`, `dpkg`, `sudo`, `sudo-rs` and `systemd` by default. Add the ones you always want to keep to `protected` in [`config.toml`](configuration.md#configtoml).
* **Unfinished packages**: if a selected module lists a package that dpkg has left unfinished, every command that plans, such as `arcus plan`, `apply` and `clean`, stops and names it. Follow the recovery instructions and retry. You can still turn off the module to remove the package. `arcus doctor` reports unfinished packages even when no module lists them.
