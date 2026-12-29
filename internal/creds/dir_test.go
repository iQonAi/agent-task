package creds

import (
	"os"
	"path/filepath"
	"testing"
)

// TestDirModes checks that the secrets dir is 0700, even when it existed
// with a looser mode, and that each secret file is 0600.
func TestDirModes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := NewDir(path)
	if err != nil {
		t.Fatalf("new dir: %v", err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode = %04o, want 0700", info.Mode().Perm())
	}
	if err := d.Write("key", []byte("fake-secret")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if info, _ := os.Stat(filepath.Join(path, "key")); info.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %04o, want 0600", info.Mode().Perm())
	}
	if err := d.Check("key"); err != nil {
		t.Fatalf("check: %v", err)
	}
}

// TestDirReplaceReadRemove replaces a secret, reads it back trimmed, leaves
// no temporary file, and removes it twice without error.
func TestDirReplaceReadRemove(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets")
	d, err := NewDir(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"fake-old", "fake-new\n"} {
		if err := d.Write("key", []byte(v)); err != nil {
			t.Fatalf("write %q: %v", v, err)
		}
	}
	if got, err := d.Read("key"); err != nil || got != "fake-new" {
		t.Fatalf("read = (%q, %v), want fake-new", got, err)
	}
	entries, _ := os.ReadDir(path)
	if len(entries) != 1 {
		t.Fatalf("dir holds %d entries, want only the secret file", len(entries))
	}
	for range 2 {
		if err := d.Remove("key"); err != nil {
			t.Fatalf("remove: %v", err)
		}
	}
	if _, err := d.Read("key"); err == nil {
		t.Fatal("read after remove: want an error")
	}
}

// TestDirCheckFindsProblems covers a missing file, a file others can read,
// an empty file, and a name that is not a bare file name.
func TestDirCheckFindsProblems(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets")
	d, err := NewDir(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "open"), []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "empty"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"missing", "open", "empty", "../x"} {
		if err := d.Check(name); err == nil {
			t.Errorf("Check(%q) = nil, want an error", name)
		}
	}
	if err := d.Write("../x", []byte("fake")); err == nil {
		t.Error("Write with a path name: want an error")
	}
}
