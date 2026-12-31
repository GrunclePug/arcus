# Modules, profiles and the host file

[examples/](../examples/) is a small working configuration laid out like `~/.config/arcus`, to read or copy. `arcus new editor` creates an empty module to fill in.

Only turn on modules you trust. A module copies files into `/etc` and `/usr/local` and installs packages, so it can do anything root can.

## A module

A module is a directory in `~/.config/arcus/modules/`, named after the module:

| Path | Holds |
|------|-------|
| `module.toml` | The [manifest](#moduletoml): packages, units, groups and the rest |
| `home/` | Files linked into `$HOME` |
| `system/` | Files copied into `/etc` and `/usr/local` as root |
| `pkg/<name>/PKGBUILD` | The recipe of each [own build](#own-builds) |

A module can't be named `foreign` or contain a `.arcus` directory, because arcus uses both names itself. A profile can't be named `foreign` either.

## module.toml

Every field is optional, except `url` and `sha256` in an AppImage's table. arcus refuses a key it doesn't know.

```toml
description = "Shared Wayland session pieces"
category  = "desktop"       # groups modules in arcus ls and the installer
requires  = ["base"]
dirs      = ["Pictures/Screenshots"]
links     = { ".config/app/data" = "Sync/app/data" }
conflicts = []
groups    = ["video"]

[packages]
pacman = ["foot", "wmenu", "waybar"]
aur    = []
local  = []                 # own builds, from pkg/<name>/
apt    = ["foot", "waybar"] # Debian and Ubuntu

[units]
system = []
user   = ["mako.service"]
now    = false

[appimages.editor]          # one table per AppImage, downloaded into $HOME
url    = "https://example.org/releases/1.2.0/Editor-x86_64.AppImage"
sha256 = "<the release's sha256>"
path   = "Applications/Editor.AppImage"
```

| Field | Description |
|-------|-------------|
| `requires` | Modules that are on whenever this one is |
| `conflicts` | Modules that can't be on together with this one. `arcus on` swaps out a conflicting module that the host file lists, and refuses when a profile brings it in. An enabled unit whose file such a swap replaces is enabled again |
| `dirs` | Directories in `$HOME`, created if missing. Write `code`, not `~/code` or `$HOME/code`; this goes for `links` and AppImages too. Turning the module off removes them, and those above them that arcus made, only when they are empty; one that holds another module's directory, link, AppImage or file goes with that one |
| `links` | Symlinks in `$HOME`, both sides relative to it. Turning the module off removes them only while they are unchanged. A link never replaces what is yours: if there is something at its path that the run doesn't remove, the plan asks you to move it away first. A link can't overlap a module's `home/` files or another module's link, though two modules can list the same link. A link inside another link of its module needs the outer one to lead to a directory. A directory from `dirs` at a link or inside it also needs that link to be in place already. Replacing a staying module's deployed files with a link takes two applies |
| `groups` | Groups your user joins |
| `packages.pacman`, `packages.aur` | Packages from the repositories, and from the AUR through your AUR helper |
| `packages.local` | [Own builds](#own-builds) |
| `packages.apt` | Packages on [Debian and Ubuntu](debian-ubuntu.md) |
| `units.system` | System units to enable: concrete units or instances such as `getty@tty1.service`, never bare templates such as `getty@.service`. A system or user unit that has no file, or is masked (other than with `--runtime`), is left out with a warning, and every `apply` tries it again |
| `units.user` | User units to enable, in `$XDG_CONFIG_HOME/systemd/user`. Turning the module off leaves a package's links in `/etc/systemd/user` alone, but with `now = true` it still stops the running unit |
| `units.now` | Also start the units when they are enabled, and stop them when they are disabled |
| `appimages.<name>` | [AppImages](#appimages). `path` is relative to `$HOME` and defaults to `Applications/<name>.AppImage` |

## Files

* **In `$HOME`**: files in `home/` are linked, so an edit in the module takes effect at once.
* **The keys that may log in are copied**: `~/.ssh/authorized_keys` and `authorized_keys2`, so that a pull of the dotfiles alone lets nobody in. A new key works on a machine after `arcus apply` there, and one that you removed keeps working until then. After `ssh-copy-id` to such a machine, put the key into the module too and run `arcus apply -f`, which moves [every edited file](#turning-a-module-off) that it replaces aside. Without `-f`, `off` and an `apply` that redeploys the module refuse.
* **User units are copied**: files directly in `home/.config/systemd/user/` and `home/.local/share/systemd/user/` (honoring `XDG_CONFIG_HOME` and `XDG_DATA_HOME`) are copied, so that `systemctl --user disable` doesn't delete them. After editing one in the module, run `arcus apply`, which redeploys the home layers above it too. If you edit the deployed copy instead, `off` refuses without `-f`. Drop-ins (`*.d/*.conf`) are linked like other files.
* **Links follow the unit file**: when a swap, an edited module or a layer going off changes what the `[Install]` section of an enabled unit asks for, the plan removes the links that only the old file asked for, and enables the unit again if it lacks one of the new file's. Links that you made yourself stay, and so do those of a package's file. A unit that only an `Also=` enabled keeps the links that its own file asks for when that `Also=` goes. Enabling a unit again also enables what its `Also=` names, even if you had disabled that, and starts the unit with `now = true`.
* **In `/etc` and `/usr/local`**: copies from `system/` belong to root and get mode `0644`, or `0755` if they are executable, also where they replace a stricter file.
* **Directories** arcus creates get mode `0755`, but `.ssh` and `.gnupg` get `0700`. One that it made for a module's files, link, AppImage or directory from `dirs` goes with them once it is empty, or with the last module that still has one of those in it. One that was there before stays, unless a module lists it in `dirs`.
* **Covered files**: when a module replaces an existing file or stacks over another module, the covered file is kept in `.arcus/<file>/` beside it. That directory is removed once it is empty after a turn-off.
* **Never deployed**: Python bytecode caches (`__pycache__/`) in `home/` and `system/`. The next `apply` removes those an earlier version deployed, and in `home/` also ones Python has rewritten since.

When a module that's on changes, `apply` redeploys it and the modules above it. It replaces only the files that differ, each in one step, so a file is never missing in between, and keeps their directories, so programs watching those keep working.

## Packages on Arch

A package that is already installed is taken over: it is marked explicitly installed, like the ones arcus installs. An installed package that conflicts with one to install is listed in the plan and removed right before its replacement goes in, unless a module wants it. So is a dependency that a repository package brings in the same run, if an own build conflicts with it.

### Own builds

A module can carry PKGBUILD recipes in `pkg/<name>/`. arcus builds them with makepkg as you, installs them with pacman, and builds again when a recipe changes. `arcus rebuild <package>` builds one whose recipe didn't change.

To plan a new or changed own build, arcus reads its PKGBUILD with `makepkg`, which runs the file's top-level code. That also goes for `plan`, `-n` and `doctor`, so **read a PKGBUILD that isn't yours before you turn its module on, even with `-n`**.

* **Order**: an own build that another pending one needs to build is built and installed in an earlier batch. arcus looks at `depends`, `makedepends` and `checkdepends` as `makepkg --printsrcinfo` lists them, by name or through `provides`. One that a package depends on is installed with it or before it, and unrelated builds share a batch. A batch doesn't remove what one of its builds needs. A dependency cycle is refused before anything changes.
* **Build dependencies**: arcus installs the ones that are missing before the build and removes them after it. The plan names them.
* **Moving into `local`** from `pacman` or `aur` doesn't uninstall the package: the own build replaces it in place, and arcus records that it owns it.
* **Moving out of `local`** ends the tracking as an own build. Your build stays installed until an upstream update or a manual reinstall replaces it (for a repository package, `sudo pacman -S <pkg>`).
* **Listed twice**: a package in both `local` and `pacman` or `aur` is refused when planning.
* **After an upgrade from an older arcus**, an own build that was installed over an existing package without recorded ownership is reinstalled once on the next `apply`, from the cached package when there is one and by rebuilding otherwise. From then on it counts as installed by arcus.

## AppImages

A module can pin a vendor's AppImage by URL and sha256. arcus downloads it as your user into `<path>.arcus-tmp` beside its destination, checks it against `sha256`, makes it executable, and puts it in place without replacing anything that appeared there meanwhile. Keep `path` free of the version: an app that updates itself under a new name would otherwise be downloaded again.

arcus acts on the file only while it is exactly what arcus installed:

| At the path | `apply` |
|-------------|---------|
| nothing | downloads the pin |
| the pinned file, which arcus didn't install or which isn't executable | takes it over and makes it executable |
| what arcus installed, and the pin moved | downloads the new pin over it |
| what arcus installed, changed since (the app updated itself, or you replaced it) | leaves it alone, and says so whenever it checks the file's content; remove it to get the pin |
| any other file, or a directory | refuses: move it away, then apply again |

Turning the module off, or dropping the table, removes the file while it is what arcus installed. A changed one stays, is named, and is forgotten. arcus never deletes a `<path>.arcus-tmp` left by an interrupted download: the next run refuses until you remove it.

As with home files, an AppImage can't go below a directory in `$HOME` that is a symlink, nor inside arcus's own data. Nor can it go where two modules that are on both put one, or at or below a home file or home link of a module that is on. Turning a module's home file into an AppImage at the same path takes two applies: remove the file, apply, then add the AppImage.

## Turning a module off

`arcus off` removes the packages, units, groups and files the module brought, whether arcus installed them or took them over, and restores the files it covered byte for byte. Modules can be turned off in any order. What another module still wants, or what is [protected](configuration.md#configtoml), stays.

* **Needed packages**: on Arch, a package that another installed package still needs stays, marked as a dependency, so pacman removes it with the last package that needs it. A dependency that the removal would take along although a module lists it, or it is protected, is marked explicitly installed first and stays. [Debian and Ubuntu](debian-ubuntu.md) work a little differently.
* **Units with `Also=`**: a unit whose `[Install]` section uses only `Also=` counts as enabled once all of its installable `Also=` targets are enabled. When only root can read one of these unit files, `apply` enables it every time instead.
* **Unit files that only root can read**: if somebody changes the `[Install]` section of one, arcus either doesn't notice or keeps saying that the root steps changed. Run `systemctl enable` for the unit again.
* **Units other units pull in**: a unit that another module's unit pulls in through `Also=` stays enabled. A swap that replaces the pulling unit's file by one without that `Also=` disables it. `systemctl disable` would take some staying units along through `Also=`; those are enabled again in the same step. If one can't be restored cleanly, or if disabling a bare template would wipe an instance arcus doesn't manage, the plan is refused.
* **Files you edited since** they were deployed block the turn-off. `off` names them and refuses before it asks or changes anything, and so does any other command that would remove or redeploy them. With `-f`, `off`, `apply` and `rollback` move them aside to `<dir>/.arcus/<file>/foreign`. For a system file only root can read, that comes after the question, but still before anything changes.
* **Modules that require it**: `off` refuses while another module that's on requires this one. `-f` turns those off too.

## Profiles and the host file

A profile lists modules in stacking order: when two modules bring the same file, the later one wins. The host file `~/.local/state/arcus/host.toml` picks profiles and adds the machine's own modules on top:

```toml
# ~/.config/arcus/profiles/laptop.toml
description = "Laptops: the desktop, plus battery and backlight"   # optional
modules = ["base", "machine", "shell", "desktop", "wl-base", "stream", "battery"]

# ~/.local/state/arcus/host.toml
profiles = ["laptop"]
modules  = ["aurora"]
```

`arcus on` and `arcus off` take a module or a profile, edit those two lists and leave the rest of the file as you wrote it. The host file is state: it stays on the machine, so turning modules on and off never changes a shared dotfiles repository.

Before 0.2.0 the host file was `~/.config/arcus/hosts/<hostname>.toml`. Until it is moved, arcus refuses to run and prints the command that moves it.
