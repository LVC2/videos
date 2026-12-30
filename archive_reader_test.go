package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsSafeArchiveComponent(t *testing.T) {
	for _, value := range []string{"front-door", "cam_01", "camera.2"} {
		if !isSafeArchiveComponent(value) { t.Errorf("%q should be accepted", value) }
	}
	for _, value := range []string{"", ".", "..", "../escape", "a/b", "a\\b", "/tmp"} {
		if isSafeArchiveComponent(value) { t.Errorf("%q should be rejected", value) }
	}
}

func TestOpenArchiveDirectoryRejectsUnmountedPath(t *testing.T) {
	root := t.TempDir()
	s := &Server{cfg: Config{ArchiveMount: root, ArchiveDir: filepath.Join(root, "recordings")}}
	if _, err := s.openArchiveDirectory("camera/2026-12-30"); err == nil || !strings.Contains(err.Error(), "not mounted") {
		t.Fatalf("openArchiveDirectory error = %v, want not-mounted error", err)
	}
}

func TestOpenArchiveReadFileRejectsUnmountedPathWithoutLocalFallback(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "recordings", "camera", "2026-12-30", "10-00-00.000.mp4")
	s := &Server{cfg: Config{ArchiveMount: root, ArchiveDir: filepath.Join(root, "recordings")}}
	if file, _, err := s.openArchiveReadFile(filepath.Join("camera", "2026-12-30", "10-00-00.000.mp4")); err == nil {
		file.Close()
		t.Fatal("openArchiveReadFile unexpectedly opened a file on an unmounted path")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) { t.Fatalf("unexpected local file: %v", err) }
}
