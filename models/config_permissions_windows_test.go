//go:build windows

package models

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRestrictConfigPermissions(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "db")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := restrictConfigDirectory(dir); err != nil {
		t.Fatalf("restrict config directory: %v", err)
	}
	file := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(file, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := restrictConfigFile(file); err != nil {
		t.Fatalf("restrict config file: %v", err)
	}
}
