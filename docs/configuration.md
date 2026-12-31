# Configuration

## Flags

Run a command with `--help` for its flags. Flags go before arguments; `on` and `off` also accept them after the module or profile, as in `arcus off editor -f`. Existing scripts can keep using single-dash long flags.

| Flag | Default | Description |
|------|---------|-------------|
| `-y` | off | Don't ask for confirmation |
| `--yes-to-routine` | off | `apply`: ask only about a plan for which Enter [isn't a yes](#confirmation) |
| `-n` | off | Only show the plan |
| `-f` | off | `off`: also turn off modules that require it; `off`, `apply`, `rollback`: move files edited since deployment aside to `<dir>/.arcus/<file>/foreign` |
| `--json` | off | `status` emits JSON. `apply`, `on`, `off` and `rollback` emit a JSON plan when used with `-n`. |
| `--probe-sudo` | off | `status` checks passwordless sudo access to root stages |
| `--plan-hash <sha256>` | | Refuse execution if the live plan differs from the reviewed JSON plan |
| `--non-interactive` | off | Run unattended with a reviewed plan hash or, for `apply`, an approved dotfiles commit |
| `--safe-dot-rev <sha1>` | | `apply`: allow routine unattended changes from this clean dotfiles commit |
| `--fix` | off | `doctor`: apply the safe repairs |
| `--unlisted` | off | `new` (Arch only): list what this machine has that no module that's on lists |
| `--yes` | off | `arcus-install run`: don't ask to type the device name |
| `--version` | | Print the version (both binaries) |

## Confirmation

A command that changes the machine shows its plan and asks once: after a yes, neither pacman nor makepkg asks about what the plan showed. The plan names the dependencies that an installation, a build or a removal brings or takes along. If pacman would remove more than that when it comes to it, arcus asks again, or stops if the removal runs as root. AUR packages are still installed the way the AUR helper does it, with its questions.

On a terminal, Enter is a yes if the plan only installs, builds or updates something, marks packages as dependencies, turns units on, or places or takes away files that arcus owns. It is a no, and the question says why, if the plan

* removes or replaces packages, also with an own build, or removes AppImages
* disables units, removes links of units, or takes you out of groups
* touches files that arcus didn't put there, or that aren't exactly as it left them: edited, deleted or replaced since, or files that you can't read. Copies that another module's file covers count too, and so do files that are already there through a link.
* removes the files of a module that no longer exists
* touches files that decide who can log in or use sudo: `~/.ssh/authorized_keys` and `authorized_keys2`, and in `/etc` the configuration of sudo, PAM and the SSH server, `security/access.conf` and `security/access.d/`, `security/time.conf`, `nsswitch.conf`, `shells`, `passwd`, `shadow`, `group` and `gshadow`. A link in place of a directory of these counts too, but arcus doesn't look where a link leads.
* can't tell which packages come along

The files that decide about logins are the ones where a mistake can lock you out. Asking about them is no defence against a commit that means harm: [a module can do anything root can](#root-access).

`arcus apply --safe-dot-rev` asks nobody, so it changes nothing if Enter wouldn't be a yes, except that it goes on when it can't tell which packages come along. It is stricter besides, for example about a plan that takes a file, a link or a directory away or installs from the AUR. It judges plans only, and [a pulled `authorized_keys`](modules.md#files) may need none. It judges them before the run. A file that turns up during it where a module has one, such as a config file that one of the packages brings, is kept as a backup and replaced, as in any other run. The run still stops if a deployed file that it would replace was edited meanwhile, or if one in `/etc` that decides about logins was changed or deleted. If a package came along that arcus couldn't foresee, and it has the name of an own build, the own build replaces it with a warning.

`arcus rm` and `arcus claim` always take a typed `y`, and `arcus machine` does when it removes files, or lines from one, which can be your own. What you typed before the question doesn't count. Without a terminal, or with the output sent somewhere else, only a `y` on the input is a yes.

## config.toml

`~/.config/arcus/config.toml` is optional, and so is every key in it:

| Key | Default | Description |
|-----|---------|-------------|
| `aur_helper` | `yay` | AUR helper: `yay`, `paru` or `aurlock`. The installer builds yay or paru from the AUR; aurlock has to come from a module's own build. |
| `protected` | none | Extra packages arcus never removes, besides the ones it always protects. On Arch those are base, base-devel, linux, linux-firmware, sudo, pacman, systemd and the AUR helper; with APT they are apt, dpkg, sudo, sudo-rs and systemd. |
| `module_dirs` | none | Extra directories of user modules |

## Directories

| Variable | Default | Holds |
|----------|---------|-------|
| `XDG_CONFIG_HOME` | `~/.config` | `arcus/config.toml`, `arcus/profiles/` and `arcus/modules/` |
| `XDG_STATE_HOME` | `~/.local/state` | The host file (`arcus/host.toml`), and the user half's state, ledgers and [history](state.md) in `arcus/` |
| `XDG_CACHE_HOME` | `~/.cache` | Own builds, their packages and sources in `arcus/` |

The system half's state is in `/var/lib/arcus`, which remembers [the home and the directories it is managed from](state.md#whose-system-it-is), and the [machine module](existing-system.md#the-machine-module) in `/etc/arcus/modules/machine`.

## Root access

arcus runs as you and asks sudo only for root steps. The root side refuses unless it recomputes exactly the steps you confirmed, from [the account and home that the system belongs to](state.md#whose-system-it-is).

Modules and `sudo` access to `arcus` are both equivalent to root: only turn on modules you trust, and treat the user who runs `arcus` as an administrator.

### Passwordless sudo

Unattended runs need a sudoers rule. Edit it with `visudo`, and use the actual installed binary path and login name:

```sudoers
<user> ALL=(root) NOPASSWD: /usr/local/bin/arcus exec-system --proto 1 --op stage -- *
```

This rule allows passwordless execution of root stages, including changes from user-controlled modules. Grant it only to a trusted administrator. Confirm access with `arcus status --json --probe-sudo` and check that `sudo_ready` is true.

A rule from before 0.23.0, matching `arcus exec-system -stage *`, no longer works: replace it with this one.
