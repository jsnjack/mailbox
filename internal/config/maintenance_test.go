package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestClearAttachmentsCache(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", filepath.Join(t.TempDir(), "cache"))

	// Missing cache dir → no error, nothing freed.
	if freed, err := ClearAttachmentsCache(); err != nil || freed != 0 {
		t.Fatalf("absent cache: freed=%d err=%v, want 0/nil", freed, err)
	}

	dir, err := AttachmentsDir()
	if err != nil {
		t.Fatalf("AttachmentsDir: %v", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a"), make([]byte, 100), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b"), make([]byte, 50), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	freed, err := ClearAttachmentsCache()
	if err != nil {
		t.Fatalf("ClearAttachmentsCache: %v", err)
	}
	if freed != 150 {
		t.Fatalf("freed = %d, want 150", freed)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("cache not empty after clear: %d entries, err=%v", len(entries), err)
	}
}

func TestClearMailCacheIncludesNestedRemoteImages(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", filepath.Join(t.TempDir(), "cache"))
	attachments, err := AttachmentsDir()
	if err != nil {
		t.Fatal(err)
	}
	remote, err := RemoteImagesDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(attachments, "aa"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(remote, "bb"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(attachments, "aa", "one"), make([]byte, 30), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remote, "bb", "two"), make([]byte, 70), 0o600); err != nil {
		t.Fatal(err)
	}
	freed, err := ClearMailCache()
	if err != nil || freed != 100 {
		t.Fatalf("ClearMailCache = %d, %v, want 100", freed, err)
	}
}
