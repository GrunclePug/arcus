# The Arch installer

`arcus-install` runs on the Arch ISO and installs a clean Arch system with arcus already on it. The [quickstart](../README.md#from-the-arch-iso) shows how to get it. `arcus` must be in the same directory: it is copied to the new system.

| Command | Does |
|---------|------|
| `./arcus-install` | Opens a TUI that writes an install plan, and runs it or saves it to `/root/plan.toml` |
| `./arcus-install detect` | Shows the hardware and the modules it needs |
| `./arcus-install check plan.toml` | Validates a plan against the machine without changing anything |
| `./arcus-install run plan.toml` | Installs the plan, **erasing the disk it names**. It asks you to type the device name first; `--yes` skips that |

Input fields accept bracketed paste, and screen text wraps to the terminal width.

## Dotfiles or the starter config

If your arcus config is in a git repository, give the installer its URL, and it clones the repository and links the config to `~/.config/arcus`. Without one, it writes the starter config in [examples/](../examples/) there: `config.toml`, `profiles/` and `modules/`, including a `desktop` profile with Sway. With that profile, log in on tty1 and run `sway`.

The installer also writes the [machine module](existing-system.md#the-machine-module).
