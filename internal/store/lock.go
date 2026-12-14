package store

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"
)

func (s *Store) lock(run func() error) (err error) {
	if err := os.MkdirAll(s.Path, 0700); err != nil {
		return err
	}
	lock := flock.New(filepath.Join(s.Path, ".lazyskill.lock"))
	if err := lock.Lock(); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	return run()
}
