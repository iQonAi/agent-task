package creds

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Dir is the private directory that holds account secrets. The directory has
// mode 0700 and each secret file 0600, so only the agent-task user can read
// them. The daemon reads a secret when a task starts, so a new or changed
// secret takes effect without a restart. Errors name files, never contents.
type Dir struct {
	path string
}

// NewDir creates the directory at path if needed, sets its mode to 0700, and
// returns it.
func NewDir(path string) (*Dir, error) {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return nil, fmt.Errorf("create secrets dir %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		return nil, fmt.Errorf("chmod secrets dir %s: %w", path, err)
	}
	return &Dir{path: path}, nil
}

// Write stores secret in the file name with mode 0600. It writes a temporary
// file and renames it into place, so a task that starts during the write
// reads either the old secret or the new one, never a partial file.
func (d *Dir) Write(name string, secret []byte) error {
	if err := ValidateRef(name); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(d.path, ".tmp-"+name+"-*")
	if err != nil {
		return fmt.Errorf("create secret file for %q: %w", name, err)
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod secret file for %q: %w", name, err)
	}
	if _, err := tmp.Write(secret); err != nil {
		tmp.Close()
		return fmt.Errorf("write secret file for %q: %w", name, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync secret file for %q: %w", name, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close secret file for %q: %w", name, err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(d.path, name)); err != nil {
		return fmt.Errorf("save secret file for %q: %w", name, err)
	}
	return nil
}

// Read returns the secret in the file name, with surrounding white space
// removed. A missing or empty file is an error.
func (d *Dir) Read(name string) (string, error) {
	if err := ValidateRef(name); err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(d.path, name))
	if err != nil {
		return "", fmt.Errorf("read secret file for %q: %w", name, err)
	}
	secret := strings.TrimSpace(string(data))
	if secret == "" {
		return "", fmt.Errorf("secret file for %q is empty", name)
	}
	return secret, nil
}

// Remove deletes the file name. A file that is already gone is not an error.
func (d *Dir) Remove(name string) error {
	if err := ValidateRef(name); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(d.path, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove secret file for %q: %w", name, err)
	}
	return nil
}

// Check returns nil when the file name exists, is not empty, and only its
// owner can read or write it. Otherwise it says what is wrong.
func (d *Dir) Check(name string) error {
	if err := ValidateRef(name); err != nil {
		return err
	}
	info, err := os.Stat(filepath.Join(d.path, name))
	if err != nil {
		return fmt.Errorf("secret file for %q: %w", name, err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("secret file for %q has mode %04o, want 0600", name, info.Mode().Perm())
	}
	if info.Size() == 0 {
		return fmt.Errorf("secret file for %q is empty", name)
	}
	return nil
}
