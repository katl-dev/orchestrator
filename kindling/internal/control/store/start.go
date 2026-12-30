package store

import (
	"log/slog"
	"os"
)

// Start takes the state lock and creates and opens the store of repo. The
// returned file holds the lock from recovery until the caller closes it, and
// the numbers are the issues whose interrupted attempts await publication.
func (s *Store) Start(repo string, log *slog.Logger) (*os.File, []int, error) {
	lock, err := LockState(s.dir)
	if err != nil {
		return nil, nil, err
	}
	created, imported, err := s.Create(repo)
	if err != nil {
		_ = s.Close()
		_ = lock.Close()
		return nil, nil, err
	}
	if imported != 0 {
		log.Info("imported the JSON store", "path", s.Path(), "documents", imported, "moved", s.LegacyArchive())
	} else if created {
		log.Info("created an empty store", "path", s.Path())
	}
	pending, err := s.Open(repo)
	if err != nil {
		_ = s.Close()
		_ = lock.Close()
		return nil, nil, err
	}
	return lock, pending, nil
}
