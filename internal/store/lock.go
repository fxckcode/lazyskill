package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
)

func (s *Store) lock(run func() error) error {
	return s.withLock(func() error {
		if _, err := s.readLinks(); err != nil {
			return fmt.Errorf("cannot mutate store; run doctor --fix: %w", err)
		}
		if err := s.recoverMutation(); err != nil {
			return err
		}
		return run()
	})
}

func (s *Store) withLock(run func() error) (err error) {
	if err := os.MkdirAll(s.Path, 0700); err != nil {
		return err
	}
	lock := flock.New(filepath.Join(s.Path, ".lazyskill.lock"))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	acquired, err := lock.TryLockContext(ctx, 50*time.Millisecond)
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("timed out waiting for skill store lock: %w", err)
	}
	if err != nil {
		return fmt.Errorf("acquire skill store lock: %w", err)
	}
	if !acquired {
		return errors.New("timed out waiting for skill store lock")
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	return run()
}
