package skillslock

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"time"
)

var (
	// ErrInvalidLock marks a lockfile that cannot be read safely. Treating it as
	// empty would let the next write drop every entry.
	ErrInvalidLock = errors.New("invalid skills lockfile")
	// ErrLockBusy marks a lockfile that another process kept locked.
	ErrLockBusy = errors.New("skills lockfile is locked by another process")
)

// The mutex is held for one read and one write, so an older one was left by a
// crashed process. The stale age must stay shorter than the acquire timeout.
var (
	lockAcquireTimeout = 10 * time.Second
	lockStaleAfter     = 5 * time.Second
)

const lockFilePerm = 0o644

// MarshalSortedLock serializes a lockfile with object keys sorted at every
// level, 2-space indentation, and a trailing newline. Array order is kept.
func MarshalSortedLock(v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var generic any
	if err := decoder.Decode(&generic); err != nil {
		return nil, err
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(generic); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

// WithFileLock runs fn while holding the "<lockTargetPath>.lock" mutex, the
// same protocol the skills CLI uses across processes. It is not reentrant, and
// the parent directory must exist.
func WithFileLock(lockTargetPath string, fn func() error) error {
	abs, err := filepath.Abs(lockTargetPath)
	if err != nil {
		return err
	}
	mutex := abs + ".lock"
	owner, err := acquireMutex(mutex)
	if err != nil {
		return err
	}
	defer releaseMutex(mutex, owner)
	return fn()
}

func acquireMutex(mutex string) (os.FileInfo, error) {
	deadline := time.Now().Add(lockAcquireTimeout)
	for {
		file, err := os.OpenFile(mutex, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			info, statErr := file.Stat()
			if closeErr := file.Close(); statErr != nil || closeErr != nil {
				_ = os.Remove(mutex)
				return nil, errors.Join(statErr, closeErr)
			}
			return info, nil
		}
		// On Windows, creating a mutex that its holder is still deleting fails
		// with a permission error instead of "exists". It is still held.
		pendingDelete := runtime.GOOS == "windows" && errors.Is(err, fs.ErrPermission)
		if !pendingDelete && !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("lock %s: %w", mutex, err)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%w: %s: %w", ErrLockBusy, mutex, err)
		}
		if info, statErr := os.Stat(mutex); statErr == nil && time.Since(info.ModTime()) > lockStaleAfter {
			if breakStaleMutex(mutex, info) {
				continue
			}
		}
		time.Sleep(time.Duration(10+rand.IntN(15)) * time.Millisecond)
	}
}

// breakStaleMutex claims a stale mutex by renaming it, so that only one waiter
// removes it. If the claimed file is a newer, live mutex, it is put back.
func breakStaleMutex(mutex string, stale os.FileInfo) bool {
	claimed := fmt.Sprintf("%s.%d.%x.stale", mutex, os.Getpid(), rand.Uint64())
	if err := os.Rename(mutex, claimed); err != nil {
		return false
	}
	if moved, err := os.Stat(claimed); err == nil && !moved.ModTime().Equal(stale.ModTime()) {
		_ = os.Link(claimed, mutex)
	}
	_ = os.Remove(claimed)
	return true
}

func releaseMutex(mutex string, owner os.FileInfo) {
	// A holder that overran the stale age must not remove its successor's mutex.
	if current, err := os.Stat(mutex); err != nil || !os.SameFile(owner, current) {
		return
	}
	_ = retryOnWindows(func() error { return os.Remove(mutex) })
}

// retryOnWindows retries operations that antivirus scanners or concurrent
// readers can make fail transiently on Windows.
func retryOnWindows(operation func() error) error {
	attempts := 1
	if runtime.GOOS == "windows" {
		attempts = 10
	}
	var err error
	for attempt := 1; attempt <= attempts; attempt++ {
		if err = operation(); err == nil || errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if attempt < attempts {
			time.Sleep(time.Duration(attempt*10) * time.Millisecond)
		}
	}
	return err
}

// WriteFileAtomic replaces path through a synced temporary file in the same
// directory. A symlinked path has its target replaced, an existing file keeps
// its permissions, and a read-only file is left untouched. The parent directory
// must exist.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) (err error) {
	target := path
	if resolved, resolveErr := resolveReal(path); resolveErr == nil {
		target = resolved
	}
	if info, statErr := os.Stat(target); statErr == nil {
		// Renaming over a file only needs write access to its directory.
		file, openErr := os.OpenFile(target, os.O_WRONLY, 0)
		if openErr != nil {
			return fmt.Errorf("write %s: %w", path, openErr)
		}
		if closeErr := file.Close(); closeErr != nil {
			return closeErr
		}
		perm = info.Mode().Perm()
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return statErr
	}

	temp, err := os.CreateTemp(filepath.Dir(target), filepath.Base(target)+".*.tmp")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	defer func() {
		if err != nil {
			_ = temp.Close()
			_ = os.Remove(temp.Name())
			err = fmt.Errorf("write %s: %w", path, err)
		}
	}()

	if _, err = temp.Write(data); err != nil {
		return err
	}
	if err = temp.Sync(); err != nil {
		return err
	}
	if err = temp.Close(); err != nil {
		return err
	}
	if err = os.Chmod(temp.Name(), perm); err != nil {
		return err
	}
	return retryOnWindows(func() error { return os.Rename(temp.Name(), target) })
}

func writeLockUnlocked(path string, lock any) error {
	data, err := MarshalSortedLock(lock)
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}
	return WriteFileAtomic(path, data, lockFilePerm)
}

type lockDocument struct {
	version int
	fields  map[string]json.RawMessage
	skills  map[string]map[string]json.RawMessage
}

func invalidLock(path, format string, args ...any) error {
	return fmt.Errorf("%w %s: %s", ErrInvalidLock, path, fmt.Sprintf(format, args...))
}

// readLockDocument validates the shape shared by both lockfiles. A missing file
// returns a nil document and no error. It never writes.
func readLockDocument(path string) (*lockDocument, error) {
	var data []byte
	err := retryOnWindows(func() (readErr error) {
		data, readErr = os.ReadFile(path)
		return readErr
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	document := &lockDocument{}
	if err := json.Unmarshal(data, &document.fields); err != nil {
		return nil, invalidLock(path, "expected a JSON object: %v", err)
	}
	var version *float64
	if err := json.Unmarshal(document.fields["version"], &version); err != nil || version == nil || *version != math.Trunc(*version) {
		return nil, invalidLock(path, `expected an integer "version"`)
	}
	document.version = int(*version)
	// The callers set Version from the validated number.
	delete(document.fields, "version")
	if err := json.Unmarshal(document.fields["skills"], &document.skills); err != nil || document.skills == nil {
		return nil, invalidLock(path, `expected a "skills" object of objects`)
	}
	for name, entry := range document.skills {
		if entry == nil {
			return nil, invalidLock(path, "entry %q is not an object", name)
		}
	}
	return document, nil
}

// jsonName returns the JSON key of a struct field and whether its zero value is
// omitted. Fields tagged "-" have no key.
func jsonName(field reflect.StructField) (string, bool) {
	name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
	if name == "-" {
		return "", false
	}
	return name, options == "omitzero"
}

// decodeFields fills the tagged fields of the struct dst points to and returns
// the keys it does not know. Keys match exactly, unlike encoding/json.
func decodeFields(raw map[string]json.RawMessage, dst any) (map[string]json.RawMessage, error) {
	extra := make(map[string]json.RawMessage, len(raw))
	for key, value := range raw {
		extra[key] = value
	}
	value := reflect.ValueOf(dst).Elem()
	for i := range value.NumField() {
		name, _ := jsonName(value.Type().Field(i))
		data, ok := extra[name]
		if name == "" || !ok {
			continue
		}
		if err := json.Unmarshal(data, value.Field(i).Addr().Interface()); err != nil {
			return nil, fmt.Errorf("field %q: %w", name, err)
		}
		delete(extra, name)
	}
	if len(extra) == 0 {
		return nil, nil
	}
	return extra, nil
}

// encodeFields is the inverse of decodeFields. Known fields win over extra keys.
func encodeFields(src any, extra map[string]json.RawMessage) ([]byte, error) {
	object := make(map[string]any, len(extra))
	for key, value := range extra {
		object[key] = value
	}
	value := reflect.ValueOf(src)
	for i := range value.NumField() {
		name, omitZero := jsonName(value.Type().Field(i))
		if name == "" {
			continue
		}
		if omitZero && value.Field(i).IsZero() {
			delete(object, name)
			continue
		}
		object[name] = value.Field(i).Interface()
	}
	return json.Marshal(object)
}
