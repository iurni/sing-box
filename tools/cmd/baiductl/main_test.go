package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNormalizeWorkingDirectory(t *testing.T) {
	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(orig) }()

	tmp := t.TempDir()
	toolsDir := filepath.Join(tmp, "tools")
	if err := os.MkdirAll(toolsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tmp, ".github"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, ".github", "baidu-upstream-version"), []byte("v1.14.11\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(toolsDir); err != nil {
		t.Fatal(err)
	}
	if err := normalizeWorkingDirectory(); err != nil {
		t.Fatalf("normalizeWorkingDirectory: %v", err)
	}
	got, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	wantReal, _ := filepath.EvalSymlinks(tmp)
	gotReal, _ := filepath.EvalSymlinks(got)
	if gotReal != wantReal {
		t.Fatalf("wd = %s, want %s", gotReal, wantReal)
	}
}
