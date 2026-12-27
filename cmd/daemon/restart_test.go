package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRequireRegularFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "daemon-bin")
	if err := os.WriteFile(file, []byte("bin"), 0o755); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := requireRegularFile(file); err != nil {
		t.Fatalf("regular file rejected: %v", err)
	}
	if err := requireRegularFile(dir); err == nil {
		t.Fatal("directory accepted")
	}
	if err := requireRegularFile(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing file accepted")
	}
}
