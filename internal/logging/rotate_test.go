package logging

import (
	"os"
	"strings"
	"testing"
)

func TestRotatingWriterKeepsBoundedBackups(t *testing.T) {
	path := t.TempDir() + "/bettertether.log"
	w, err := NewRotatingWriter(path, 10, 2)
	if err != nil {
		t.Fatalf("NewRotatingWriter: %v", err)
	}
	defer w.Close()

	for _, s := range []string{
		"aaaaaaaaaaa",
		"bbbbbbbbbbb",
		"ccccccccccc",
		"ddddddddddd",
	} {
		if _, err := w.Write([]byte(s)); err != nil {
			t.Fatalf("Write(%q): %v", s, err)
		}
	}

	assertFile(t, path, "ddddddddddd")
	assertFile(t, path+".1", "ccccccccccc")
	assertFile(t, path+".2", "bbbbbbbbbbb")
	if _, err := os.Stat(path + ".3"); !os.IsNotExist(err) {
		t.Fatalf("backup %s.3 should not exist, err=%v", path, err)
	}
}

func TestRotatingWriterAppendsAcrossReopen(t *testing.T) {
	path := t.TempDir() + "/bettertether.log"
	w, err := NewRotatingWriter(path, 100, 2)
	if err != nil {
		t.Fatalf("NewRotatingWriter: %v", err)
	}
	if _, err := w.Write([]byte("first\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w, err = NewRotatingWriter(path, 100, 2)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer w.Close()
	if _, err := w.Write([]byte("second\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}

	assertFile(t, path, "first\nsecond\n")
}

func TestRotatingWriterZeroBackupsTruncates(t *testing.T) {
	path := t.TempDir() + "/bettertether.log"
	w, err := NewRotatingWriter(path, 4, 0)
	if err != nil {
		t.Fatalf("NewRotatingWriter: %v", err)
	}
	defer w.Close()

	for _, s := range []string{"aaaa", "bbbb"} {
		if _, err := w.Write([]byte(s)); err != nil {
			t.Fatalf("Write(%q): %v", s, err)
		}
	}
	assertFile(t, path, "bbbb")
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Fatalf("backup %s.1 should not exist, err=%v", path, err)
	}
}

func assertFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	if string(got) != want {
		t.Errorf("%s = %q, want %q", path, got, want)
	}
}

func TestRotatingWriterStillWritesWhenRotateFails(t *testing.T) {
	path := t.TempDir() + "/bettertether.log"
	if err := os.Mkdir(path+".1", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".1/pin", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	w, err := NewRotatingWriter(path, 4, 1)
	if err != nil {
		t.Fatalf("NewRotatingWriter: %v", err)
	}
	defer w.Close()

	if _, err := w.Write([]byte("aaaa")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if _, err := w.Write([]byte("bbbb")); err != nil {
		t.Fatalf("Write after failed rotation: %v", err)
	}
	assertFile(t, path, "aaaabbbb")
}

func TestRotatingWriterCreatesParentDirectory(t *testing.T) {
	dir := t.TempDir() + "/nested/logs"
	path := dir + "/bettertether.log"
	w, err := NewRotatingWriter(path, 100, 1)
	if err != nil {
		t.Fatalf("NewRotatingWriter: %v", err)
	}
	if _, err := w.Write([]byte(strings.Repeat("x", 12))); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertFile(t, path, strings.Repeat("x", 12))
}
