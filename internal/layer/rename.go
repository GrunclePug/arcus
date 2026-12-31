package layer

import (
	"encoding/json"
	"errors"
	"fmt"
	iofs "io/fs"
	"os"
	"path/filepath"

	"github.com/grunclepug/rig/atomicfile"
)

// RenamingVersion is the rename record's format. LoadRenaming refuses any
// other.
const RenamingVersion = 1

// Renaming records a rename that has begun in this half. It is on disk from
// before the first change until after the last one, so running 'arcus mv'
// again finishes an interrupted rename from what was planned, never from
// what the ledgers happen to look like.
type Renaming struct {
	Version int    `json:"version"`
	Old     string `json:"old"`
	New     string `json:"new"`
	OldDir  string `json:"old_dir"`
	NewDir  string `json:"new_dir"`
	// Backups maps each backup named after Old to the path it moves to.
	Backups map[string]string `json:"backups,omitempty"`
}

// RenamingPath is the rename record's file.
func (s *Stacker) RenamingPath() string { return filepath.Join(s.StateDir, "rename.json") }

// LoadRenaming returns the record of the rename that has begun in this half,
// or nil if there is none.
func (s *Stacker) LoadRenaming() (*Renaming, error) {
	data, err := os.ReadFile(s.RenamingPath())
	if errors.Is(err, iofs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the rename record: %w", err)
	}
	var r Renaming
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("parsing the rename record %s: %w", s.RenamingPath(), err)
	}
	if r.Version != RenamingVersion {
		return nil, fmt.Errorf("the rename record %s has format %d; this arcus reads format %d (finish the rename with the arcus that began it)", s.RenamingPath(), r.Version, RenamingVersion)
	}
	return &r, nil
}

// CheckRenaming reports a rename that has begun in this half and isn't
// finished. Until it is, the layers, the module directory and the host file
// may disagree on the module's name, and only the record tells how. So the
// one way on is to finish it; renaming the module back undoes it.
func (s *Stacker) CheckRenaming() error {
	r, err := s.LoadRenaming()
	if err != nil || r == nil {
		return err
	}
	return fmt.Errorf("renaming %s to %s was interrupted; run 'arcus mv %s %s' to finish it", r.Old, r.New, r.Old, r.New)
}

// CheckInterrupted reports a restack or a rename that was interrupted in this
// half. No layer may be turned on or off before it is sorted out.
func (s *Stacker) CheckInterrupted() error {
	if err := s.CheckRedeploy(); err != nil {
		return err
	}
	return s.CheckRenaming()
}

// BeginRename checks a rename like CheckRename and records it. A rename that
// has already begun keeps its record.
func (s *Stacker) BeginRename(oldName, newName, oldDir, newDir string, activeStack []string) (*Renaming, error) {
	r, begun, err := s.planRename(oldName, newName, oldDir, newDir, activeStack)
	if err != nil || begun {
		return r, err
	}
	r.Version = RenamingVersion
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encoding the rename record: %w", err)
	}
	if err := atomicfile.Write(s.RenamingPath(), append(data, '\n'), 0o644); err != nil {
		return nil, fmt.Errorf("recording the rename: %w", err)
	}
	s.crashPoint()
	return r, nil
}

// FinishRename removes the rename record, once everything that names the
// module has its new name.
func (s *Stacker) FinishRename() error {
	if err := removeDurable(s.RenamingPath()); err != nil && !errors.Is(err, iofs.ErrNotExist) {
		return fmt.Errorf("removing the rename record: %w", err)
	}
	s.crashPoint()
	return nil
}
