package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

type Records struct {
	Dir string
}

type record struct {
	Labels  map[string]string `json:"labels"`
	Created time.Time         `json:"created"`
	Steps   map[string]string `json:"steps,omitempty"`
}

func (r Records) path(id string) string     { return filepath.Join(r.Dir, id+".json") }
func (r Records) lockPath(id string) string { return r.path(id) + ".lock" }

func (r Records) Has(id string) bool {
	_, err := os.Stat(r.path(id))
	return err == nil
}

func (r Records) withLock(id string, fn func() error) (err error) {
	if err := os.MkdirAll(r.Dir, 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(r.lockPath(id), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	return fn()
}

func (r Records) read(id string) (record, bool, error) {
	raw, err := os.ReadFile(r.path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return record{}, false, nil
	}
	if err != nil {
		return record{}, false, err
	}
	var saved record
	if err := json.Unmarshal(raw, &saved); err != nil {
		return record{}, false, fmt.Errorf("%s: %w", r.path(id), err)
	}
	return saved, true, nil
}

func (r Records) write(id string, saved record) error {
	if err := os.MkdirAll(r.Dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	return WriteFileAtomic(r.path(id), raw, 0o600)
}

func (r Records) Labels(id string, created time.Time) (map[string]string, error) {
	saved, ok, err := r.read(id)
	if err != nil || !ok || !saved.Created.Equal(created) {
		return nil, err
	}
	return saved.Labels, nil
}

func (r Records) Save(id string, labels map[string]string, created time.Time) error {
	return r.write(id, record{Labels: labels, Created: created})
}

func (r Records) Step(id, step string) (string, bool, error) {
	saved, ok, err := r.read(id)
	if err != nil || !ok {
		return "", false, err
	}
	pid, found := saved.Steps[step]
	return pid, found, nil
}

func (r Records) SaveStep(id, step, pid string) error {
	return r.withLock(id, func() error {
		saved, _, err := r.read(id)
		if err != nil {
			return err
		}
		if saved.Steps == nil {
			saved.Steps = map[string]string{}
		}
		saved.Steps[step] = pid
		return r.write(id, saved)
	})
}

func (r Records) RemoveStep(id, step string) error {
	return r.withLock(id, func() error {
		saved, ok, err := r.read(id)
		if err != nil || !ok {
			return err
		}
		if _, found := saved.Steps[step]; !found {
			return nil
		}
		delete(saved.Steps, step)
		return r.write(id, saved)
	})
}

func WriteFileAtomic(path string, data []byte, perm fs.FileMode) error {
	staged, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, writeErr := staged.Write(data)
	if err := errors.Join(writeErr, staged.Chmod(perm), staged.Close()); err != nil {
		return errors.Join(err, os.Remove(staged.Name()))
	}
	if err := os.Rename(staged.Name(), path); err != nil {
		return errors.Join(err, os.Remove(staged.Name()))
	}
	return nil
}

func (r Records) Remove(id string) error {
	remove := func(path string) error {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	return errors.Join(remove(r.path(id)), remove(r.lockPath(id)))
}

var machineName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

func CheckName(name string, limit int) error {
	if len(name) > limit || !machineName.MatchString(name) {
		return fmt.Errorf("machine name %q must be at most %d lowercase letters, digits, and inner hyphens", name, limit)
	}
	return nil
}

var bare = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func ShellQuote(words ...string) string {
	quoted := make([]string, 0, len(words))
	for _, word := range words {
		if bare.MatchString(word) {
			quoted = append(quoted, word)
			continue
		}
		quoted = append(quoted, "'"+strings.ReplaceAll(word, "'", `'\''`)+"'")
	}
	return strings.Join(quoted, " ")
}
