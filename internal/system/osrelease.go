package system

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// DetectPackages reads os-release below root, which is "/" on a live host.
// A missing os-release defaults to Pacman; an existing file for an unsupported
// distribution is refused.
func DetectPackages(root string) (Packages, error) {
	data, err := os.ReadFile(filepath.Join(root, "etc/os-release"))
	if errors.Is(err, fs.ErrNotExist) {
		data, err = os.ReadFile(filepath.Join(root, "usr/lib/os-release"))
		if errors.Is(err, fs.ErrNotExist) {
			return Pacman{}, nil
		}
	}
	if err != nil {
		return nil, err
	}
	return packagesForRelease(string(data))
}

func packagesForRelease(data string) (Packages, error) {
	var id, like string
	for line := range strings.Lines(data) {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		value = strings.Trim(value, `"'`)
		switch key {
		case "ID":
			id = value
		case "ID_LIKE":
			like = value
		}
	}
	for _, list := range []string{id, like} {
		for _, name := range strings.Fields(list) {
			switch name {
			case "arch", "archlinux":
				return Pacman{}, nil
			case "debian", "ubuntu":
				return Apt{}, nil
			}
		}
	}
	if id == "" {
		return nil, errors.New("unsupported distribution: os-release does not identify Arch, Debian or Ubuntu")
	}
	return nil, fmt.Errorf("unsupported distribution %q: arcus manages Arch, Debian and Ubuntu", id)
}
