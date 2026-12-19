//go:build !linux

package codex

import "path/filepath"

func syncJournalParents(dir string) error {
	for {
		if err := syncJournalDirectory(dir); err != nil {
			return err
		}
		if filepath.Dir(dir) == dir {
			return nil
		}
		dir = filepath.Dir(dir)
	}
}
