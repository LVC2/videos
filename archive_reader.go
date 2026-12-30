package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// isSafeArchiveComponent accepts one path component only; camera IDs are database slugs.
func isSafeArchiveComponent(value string) bool {
	return value != "" && value != "." && value != ".." &&
		filepath.IsLocal(value) && filepath.Base(value) == value &&
		!strings.ContainsAny(value, "/\\")
}

// openArchiveDirectory opens a directory below ArchiveDir using descriptors
// anchored to the verified TrueNAS mount. It never follows symlinks and never
// falls back to the local mountpoint directory after an SMB unmount.
func (s *Server) openArchiveDirectory(relative string) (*os.File, error) {
	if err := s.archiveReady(); err != nil { return nil, err }
	if !filepath.IsLocal(relative) || relative == "." {
		return nil, fmt.Errorf("invalid archive directory")
	}
	mount, err := filepath.Abs(filepath.Clean(s.cfg.ArchiveMount))
	if err != nil { return nil, err }
	archiveDir, err := filepath.Abs(filepath.Clean(s.cfg.ArchiveDir))
	if err != nil { return nil, err }
	archiveRel, err := filepath.Rel(mount, archiveDir)
	if err != nil || !filepath.IsLocal(archiveRel) { return nil, fmt.Errorf("archive directory is outside archive mount") }

	rootFD, err := syscall.Open(mount, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err != nil { return nil, fmt.Errorf("open archive mount: %w", err) }
	rootMountID, err := mountIDForFD(rootFD)
	if err != nil { syscall.Close(rootFD); return nil, err }
	pathMountID, err := mountIDForPath(mount)
	if err != nil || pathMountID == "" || rootMountID != pathMountID {
		syscall.Close(rootFD)
		if err != nil { return nil, err }
		return nil, fmt.Errorf("archive mount changed while opening directory")
	}
	currentFD := rootFD
	closeAll := func() {
		if currentFD != rootFD { _ = syscall.Close(currentFD) }
		_ = syscall.Close(rootFD)
	}
	parts := strings.Split(filepath.Clean(filepath.Join(archiveRel, relative)), string(os.PathSeparator))
	for _, part := range parts {
		if part == "" || part == "." { continue }
		if part == ".." { closeAll(); return nil, fmt.Errorf("archive path traversal rejected") }
		nextFD, openErr := syscall.Openat(currentFD, part, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
		if openErr != nil { closeAll(); return nil, fmt.Errorf("open archive directory %q: %w", part, openErr) }
		if currentFD != rootFD { _ = syscall.Close(currentFD) }
		currentFD = nextFD
	}
	if currentFD == rootFD {
		closeAll()
		return nil, fmt.Errorf("archive directory cannot be mount root")
	}
	fd := currentFD
	currentFD = -1
	_ = syscall.Close(rootFD)
	return os.NewFile(uintptr(fd), relative), nil
}

// openArchiveReadFile opens a regular archive file relative to an anchored
// TrueNAS directory descriptor, with O_NOFOLLOW to reject symlink substitution.
func (s *Server) openArchiveReadFile(relative string) (*os.File, os.FileInfo, error) {
	if !filepath.IsLocal(relative) || relative == "." {
		return nil, nil, fmt.Errorf("invalid archive file path")
	}
	dir, name := filepath.Split(filepath.Clean(relative))
	name = strings.TrimSuffix(name, string(os.PathSeparator))
	if name == "" || name == "." || name == ".." { return nil, nil, fmt.Errorf("invalid archive filename") }
	dir = strings.TrimSuffix(dir, string(os.PathSeparator))
	if dir == "" { dir = "." }
	directory, err := s.openArchiveDirectory(dir)
	if err != nil { return nil, nil, err }
	defer directory.Close()
	fd, err := syscall.Openat(int(directory.Fd()), name, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err != nil { return nil, nil, fmt.Errorf("open archive file %q: %w", name, err) }
	var stat syscall.Stat_t
	if err := syscall.Fstat(fd, &stat); err != nil { syscall.Close(fd); return nil, nil, err }
	if stat.Mode&syscall.S_IFMT != syscall.S_IFREG {
		syscall.Close(fd)
		return nil, nil, fmt.Errorf("archive entry is not a regular file")
	}
	file := os.NewFile(uintptr(fd), name)
	info, err := file.Stat()
	if err != nil { file.Close(); return nil, nil, err }
	return file, info, nil
}

func (s *Server) readArchiveDirectory(relative string) ([]os.DirEntry, error) {
	directory, err := s.openArchiveDirectory(relative)
	if err != nil { return nil, err }
	defer directory.Close()
	return directory.ReadDir(-1)
}
