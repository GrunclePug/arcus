package system

// Packages reads package state and changes repository packages. Changes use
// the runner of the root stage that confirmed them.
type Packages interface {
	Installed() (map[string]bool, error)
	Explicit() (map[string]bool, error)
	Unrequired() (map[string]bool, error)
	Install(r *Runner, names []string) error
	Remove(r *Runner, names []string) error
	Mark(r *Runner, explicit bool, names []string) error
}

// Pacman manages repository packages on Arch. The read queries include AUR
// packages and own builds because they live in the same database.
type Pacman struct{}

func (Pacman) Installed() (map[string]bool, error)  { return Installed() }
func (Pacman) Explicit() (map[string]bool, error)   { return Explicit() }
func (Pacman) Unrequired() (map[string]bool, error) { return Unrequired() }

func (Pacman) Install(r *Runner, names []string) error { return r.PacmanInstall(names) }
func (Pacman) Remove(r *Runner, names []string) error  { return r.PacmanRemove(names) }
func (Pacman) Mark(r *Runner, explicit bool, names []string) error {
	return r.PacmanMark(explicit, names)
}
