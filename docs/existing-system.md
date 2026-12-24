# Bringing an existing Arch system under arcus

Two modules take over what an Arch system already has: `arcus machine` writes one with what the machine needs to boot, and `arcus new --unlisted` writes one with the rest. On Debian and Ubuntu, see [Starting from an existing system](debian-ubuntu.md#starting-from-an-existing-system).

```sh
arcus machine && arcus on machine
arcus new --unlisted mine
```

Review `~/.config/arcus/modules/mine/module.toml` and delete what you don't want kept. Then:

```sh
arcus on mine              # takes over what is already there
arcus clean -n             # shows what's left: what you deleted, and dependencies nothing needs any more
```

## The machine module

`arcus machine` writes `/etc/arcus/modules/machine` from the running system: kernel, firmware, microcode, graphics drivers, bootloader, filesystem tools, swap and SSD trim. Run it again when the hardware or the boot setup changes; [`arcus doctor`](doctor.md) says when it is out of date.

It lists the filesystem tools for the root filesystem, for everything with a mount unit, which every line in `/etc/fstab` gets, and for the EFI partition of a UEFI system. So a filesystem that systemd mounts on demand counts while it is idle too, and one you or the desktop mount for the moment, such as a USB stick, doesn't. A line in `/etc/fstab` with the type `auto` counts only while it is mounted.

## What `--unlisted` lists

* **Packages** installed explicitly: those from the repositories in `pacman`, the rest in `aur`.
* **Units**: enabled system and user units, including stock system defaults such as `getty@tty1.service`, `remote-fs.target` and `systemd-userdbd.socket`, and template instances such as `wg-quick@wg0.service`. A unit that another listed unit enables through `Also=` isn't listed again. User units cover only `$XDG_CONFIG_HOME/systemd/user`, not system-wide package links in `/etc/systemd/user`.
* **Groups** your user is in, apart from its own and the usual `wheel` and `users`.

It leaves out protected packages and whatever a module that's on lists. Names a module can't hold are left out and shown. It never touches files in `/etc` or `$HOME`.

Turning the module off, or rolling back to before it was on, removes everything it lists, including `getty@tty1.service` if you left it in, so split it into real modules as you go.

A package in `aur` that isn't on the AUR, or a unit you wrote yourself, works on this machine. For another machine, the module needs its recipe or unit file.

## Reproducing a profile

A machine set up by hand ends up like a fresh install of the same profile after `arcus machine`, `arcus on machine` (unless the profile lists it), `arcus on <profile>` and `arcus clean`. `clean` removes the packages no module lists, so read its plan first.
