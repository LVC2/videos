package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMountIDForFDMatchesMountInfo(t *testing.T) {
	root, err := os.Open("/")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	fdMountID, err := mountIDForFD(int(root.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	pathMountID, err := mountIDForPath("/")
	if err != nil {
		t.Fatal(err)
	}
	if pathMountID == "" {
		t.Fatal("root filesystem mount ID was not found")
	}
	if fdMountID != pathMountID {
		t.Fatalf("mount ID from fd = %q, path = %q", fdMountID, pathMountID)
	}
}

func TestArchiveReadyRejectsUnmountedPath(t *testing.T) {
	root := t.TempDir()
	s := &Server{cfg: Config{
		ArchiveMount: root,
		ArchiveDir:   filepath.Join(root, "recordings"),
	}}

	err := s.archiveReady()
	if err == nil || !strings.Contains(err.Error(), "not mounted") {
		t.Fatalf("archiveReady error = %v, want not-mounted error", err)
	}
}

func TestOpenArchiveTempFileRejectsUnmountedPathWithoutLocalFallback(t *testing.T) {
	root := t.TempDir()
	archiveDir := filepath.Join(root, "recordings")
	target := filepath.Join(archiveDir, "front-door", "2026-12-30", "10-00-00.mp4")
	s := &Server{cfg: Config{
		ArchiveMount: root,
		ArchiveDir:   archiveDir,
	}}

	file, publish, err := s.openArchiveTempFile(target)
	if file != nil {
		file.Close()
		t.Fatal("openArchiveTempFile unexpectedly opened a file on an unmounted path")
	}
	if publish != nil {
		t.Fatal("openArchiveTempFile returned a publish function for an unmounted path")
}
	if err == nil || !strings.Contains(err.Error(), "not mounted") {
		t.Fatalf("openArchiveTempFile error = %v, want not-mounted error", err)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("local fallback file unexpectedly exists, stat error = %v", statErr)
	}
}

func TestArchiveReadyRejectsDirectoryOutsideMount(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	s := &Server{cfg: Config{
		ArchiveMount: root,
		ArchiveDir:   outside,
	}}

	err := s.archiveReady()
	if err == nil || !strings.Contains(err.Error(), "outside archive_mount") {
		t.Fatalf("archiveReady error = %v, want outside-mount error", err)
	}
}
