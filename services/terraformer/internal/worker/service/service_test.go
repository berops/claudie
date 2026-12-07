package service

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveContentsKeepsTheDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sim-abcdefg-123", "common-networking"), os.ModePerm); err != nil {
		t.Fatalf("create leftover working directory: %v", err)
	}
	if err := os.Chmod(filepath.Dir(dir), 0o555); err != nil {
		t.Fatalf("make the parent read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(dir), 0o755) })

	if err := removeContents(dir); err != nil {
		t.Fatalf("removeContents of a directory whose parent is read-only: %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("entries left in the directory = %v (err %v), want none", entries, err)
	}
}
