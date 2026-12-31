# State and history

arcus keeps its state as readable JSON, in `~/.local/state/arcus` for your user and in `/var/lib/arcus` for the system half.

## Whose system it is

A machine has one system half, and arcus plans it from the host file in your home. Planned from another home, such as a temporary `HOME` in a script, every module that home doesn't have on would look turned off. So `/var/lib/arcus/state.json` records the account and the directories it is managed from: the home, `~/.config/arcus` and `~/.local/state/arcus`, or where the [XDG variables](configuration.md#directories) put them. From any other, arcus refuses to change the system or its AUR packages, also with `-y` and `-f`, and the root side checks it again. Dry runs still work, and those that show a plan for the host file (`plan`, and `-n` with `on`, `off`, `apply`, `rebuild` and `rollback`) say that a real run would be refused.

The first root step records it. Until then, on a machine set up with an older arcus, an account that has a config or a host file in the usual place of its home, by its passwd entry, can't use another one. If either of yours is elsewhere, `arcus claim` records them at once.

To manage the system from another account or home from now on, also one you renamed, set that one up and run `arcus claim` there. It shows what changes and always asks, so there is no `-y`. Then look at `arcus plan`: the next `apply` turns off what the new host file doesn't have on.

## The history

arcus records the machine's state in a bare git repository at `~/.local/state/arcus/history`, readable only by you: the host file, both halves' state and ledgers, and the machine module's `module.toml`, as arcus read them. It records what arcus decided and did, never the contents of the files modules deploy. The system half is recorded as it was when the entry was made. Without git, arcus works and records nothing.

Each command that changes the machine adds an entry once it is past its confirmation: `on`, `off`, `apply`, `rebuild`, `rollback`, `clean`, `machine`, `mv` of a module something selects or records, `doctor --fix` when it repairs something, and `claim`. The entry is named after the command line, with ` (failed)` when it failed. Plans, dry runs and declined confirmations add nothing.

A change made in between, such as a hand edit of the host file or a run without git, becomes an entry of its own, `unrecorded changes`, before the next command's. The first entry on a machine with state is `history starts`.

When `~/.config/arcus` is in a git repository, as with a dotfiles repository, each entry also notes that repository's commit, and whether the config directory had uncommitted changes. Only that repository is noted, not other `module_dirs`. Recording and rollback never check out a revision of it or edit it; git may run the helpers you configured for it, as your own `git status` would.

`arcus history [count]` lists the latest entries, with the dotfiles commit and a `*` when it had changes.

To drop the history, remove its directory: `rm -rf ~/.local/state/arcus/history`.

## Rolling back

`arcus rollback <entry>` puts the host file's profiles and modules back as they were after that entry, keeping the rest of the file, and then does what `apply` does, with the same plan, confirmation and flags. To undo the latest command, roll back to the entry before it.

It restores which modules are on, not old package versions or old module contents. When the modules' repository has moved on since the entry, it says so.

## Interrupted runs

arcus writes a ledger to disk before every file change. Ctrl-C rolls back cleanly, or lets a redeploy that is already replacing files finish.

* **A crash or power loss** can cut a redeploy short. Each of its files is then still there, as the old or the new one. Only a file that arcus covers for the first time and can't hard-link may already be in `.arcus`. `plan` and `apply` stop until you run `arcus doctor --fix`, which finishes the redeploy, or undoes it if it had only prepared the new files. Then run `arcus apply`.
* **An interrupted `arcus mv`** is finished by running the same command again. Until then `plan` and `apply` stop, and `arcus doctor` shows it.
* **A lock in the history**, left by a killed arcus, makes the next commands warn. `arcus doctor --fix` removes it.
