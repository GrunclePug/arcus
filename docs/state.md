# State and history

arcus keeps its state as readable JSON, in `~/.local/state/arcus` for your user and in `/var/lib/arcus` for the system half.

## The history

arcus records the machine's state in a bare git repository at `~/.local/state/arcus/history`, readable only by you: the host file, both halves' state and ledgers, and the machine module's `module.toml`, as arcus read them. It records what arcus decided and did, never the contents of the files modules deploy. The system half is recorded as it was when the entry was made. Without git, arcus works and records nothing.

Each command that changes the machine adds an entry once it is past its confirmation: `on`, `off`, `apply`, `rebuild`, `rollback`, `clean`, `machine`, `mv` of a module something selects or records, and `doctor --fix` when it repairs something. The entry is named after the command line, with ` (failed)` when it failed. Plans, dry runs and declined confirmations add nothing.

A change made in between, such as a hand edit of the host file or a run without git, becomes an entry of its own, `unrecorded changes`, before the next command's. The first entry on a machine with state is `history starts`.

When `~/.config/arcus` is in a git repository, as with a dotfiles repository, each entry also notes that repository's commit, and whether the config directory had uncommitted changes. Only that repository is noted, not other `module_dirs`. Recording and rollback never check out a revision of it or edit it; git may run the helpers you configured for it, as your own `git status` would.

`arcus history [count]` lists the latest entries, with the dotfiles commit and a `*` when it had changes.

To drop the history, remove its directory: `rm -rf ~/.local/state/arcus/history`.

## Rolling back

`arcus rollback <entry>` puts the host file's profiles and modules back as they were after that entry, keeping the rest of the file, and then does what `apply` does, with the same plan, confirmation and flags. To undo the latest command, roll back to the entry before it.

It restores which modules are on, not old package versions or old module contents. When the modules' repository has moved on since the entry, it says so.

## Interrupted runs

arcus writes a ledger to disk before every file change. Ctrl-C rolls back cleanly.

* **A crash or power loss** can cut a redeploy short in a way that leaves its bookkeeping behind. `plan` and `apply` then stop until you run `arcus doctor --fix`, then `arcus apply`.
* **An interrupted `arcus mv`** is finished by running the same command again. Until then `plan` and `apply` stop, and `arcus doctor` shows it.
* **A lock in the history**, left by a killed arcus, makes the next commands warn. `arcus doctor --fix` removes it.
