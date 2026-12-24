# What `arcus doctor` checks

`arcus doctor` changes nothing. It prints problems with `✗` and notes with `·`, and fails when there is a problem.

`arcus doctor --fix` applies the repairs that are safe, marked below. The rest is for you to decide.

## Deployed files and state

Checked separately for your files (`User half`) and the system's (`System half`):

* Turn-ons, turn-offs and redeploys that were [interrupted](state.md#interrupted-runs). `--fix` rolls them back or finishes them.
* Deployed files that were changed or are missing.
* Things arcus recorded that are gone, such as a package removed by hand. `--fix` forgets them.
* Backups nothing refers to any more.
* As a note, files of known modules that `-f` moved aside, until you have looked at them and removed them.
* As a note, system files in directories only root can read, such as `/etc/sudoers.d`. `--fix` looks at them as root when it has system repairs to run.

## Host file

* Whether the system matches the host file. If it doesn't, run `arcus apply`.
* As a note, packages no module lists. [`arcus clean`](../README.md#usage) removes them, or marks them as dependencies.

## Machine

What the modules don't account for. `--fix` leaves all of it alone: it never disables a unit, removes a dangling symlink, leaves a group or rewrites the machine module.

* A machine module older than what `arcus machine` would write (Arch).
* Enabled system units in `/etc/systemd/system`, and user units in `$XDG_CONFIG_HOME/systemd/user`, that no module that's on lists. `Also=` in the unit files is followed.
* Groups no module that's on lists.
* Dangling systemd symlinks in both of those directories.
* With aurlock, approvals no module lists.
* On Debian and Ubuntu, packages in an unfinished dpkg state.
* As a note, an arcus binary your user can write to.
* As a note, a newer release of arcus on GitHub.

## History

* A [history](state.md#the-history) that others can read, or with a lock a killed arcus left. `--fix` repairs both.

## After upgrading from an older arcus

If your `base` module predates the check for units, add the system defaults you want kept (`getty@tty1.service`, `remote-fs.target`, `systemd-userdbd.socket`) to it.

A user unit that a module adopted through a global `/etc/systemd/user` link is enabled once in `$XDG_CONFIG_HOME/systemd/user` on the next `apply`.
