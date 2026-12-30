package main

import (
	"archive/zip"
	"errors"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var archiveExportSemaphore = make(chan struct{}, 1)
var errArchiveExportBusy = errors.New("экспорт архива уже выполняется; повторите попытку позже")

type archiveClip struct {
	name       string
	relative   string
	start      float64
	offset     float64
	duration         float64
	segmentDuration  float64
	modTime           time.Time
}

func archiveClipNeedsTrim(offset, clipDuration, segmentDuration float64) bool {
	return offset > 0.001 || clipDuration < segmentDuration-0.001
}

func archiveClipWindow(segmentStart, segmentDuration, requestedStart, requestedEnd float64) (offset, duration float64, ok bool) {
	if segmentDuration <= 0 || requestedEnd <= requestedStart {
		return 0, 0, false
	}
	segmentEnd := segmentStart + segmentDuration
	clipStart := max(segmentStart, requestedStart)
	clipEnd := min(segmentEnd, requestedEnd)
	if clipEnd <= clipStart {
		return 0, 0, false
	}
	return clipStart - segmentStart, clipEnd - clipStart, true
}

func (s *Server) archiveFFmpegPath() string {
	path := strings.TrimSpace(s.cfg.FFmpegPath)
	if path == "" {
		path = strings.TrimSpace(os.Getenv("VIDEOS_FFMPEG_PATH"))
	}
	if path == "" {
		path = "ffmpeg"
	}
	return path
}

type cappedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
	max int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	remaining := b.max - b.b.Len()
	if remaining > 0 {
		if len(p) > remaining { p = p[:remaining] }
		_, _ = b.b.Write(p)
	}
	return n, nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// createArchiveExport builds the ZIP before writing an HTTP response. FFmpeg
// reads each source through an already-open descriptor anchored to the verified
// TrueNAS mount; only temporary export artifacts are written to local temp.
func (s *Server) createArchiveExport(ctx context.Context, cameraID, date string, entries []os.DirEntry, requestedStart, requestedEnd float64) (*os.File, string, error) {
	select {
	case archiveExportSemaphore <- struct{}{}:
		defer func() { <-archiveExportSemaphore }()
	case <-ctx.Done():
		return nil, "", ctx.Err()
	default:
		return nil, "", errArchiveExportBusy
	}

	clips := make([]archiveClip, 0, len(entries))
	dayDir := filepath.Join(cameraID, date)
	for _, entry := range entries {
		if entry.IsDir() || strings.ToLower(filepath.Ext(entry.Name())) != ".mp4" {
			continue
		}
		info, startedAt, duration, err := s.archiveMP4Metadata(filepath.Join(dayDir, entry.Name()), date, entry.Name())
		if err != nil {
			continue
		}
		start := float64(startedAt.Hour()*3600+startedAt.Minute()*60+startedAt.Second()) + float64(startedAt.Nanosecond())/1e9
		offset, clipDuration, ok := archiveClipWindow(start, duration, requestedStart, requestedEnd)
		if !ok { continue }
		clips = append(clips, archiveClip{
			name: entry.Name(), relative: filepath.Join(dayDir, entry.Name()),
			start: start, offset: offset, duration: clipDuration, segmentDuration: duration, modTime: info.ModTime(),
		})
	}
	if len(clips) == 0 {
		return nil, "", os.ErrNotExist
	}
	slicesSortArchiveClips(clips)
	needsFFmpeg := false
	for _, clip := range clips {
		if archiveClipNeedsTrim(clip.offset, clip.duration, clip.segmentDuration) {
			needsFFmpeg = true
			break
		}
	}
	if needsFFmpeg {
		if _, err := exec.LookPath(s.archiveFFmpegPath()); err != nil {
			return nil, "", fmt.Errorf("FFmpeg не найден (%s): установите FFmpeg или задайте VIDEOS_FFMPEG_PATH", s.archiveFFmpegPath())
		}
	}

	tempDir, err := os.MkdirTemp("", "video-archive-clips-*")
	if err != nil { return nil, "", fmt.Errorf("create temporary clip directory: %w", err) }
	defer os.RemoveAll(tempDir)

	zipFile, err := os.CreateTemp("", "video-archive-*.zip")
	if err != nil { return nil, "", fmt.Errorf("create temporary ZIP: %w", err) }
	zipPath := zipFile.Name()
	ok := false
	defer func() {
		if !ok { _ = zipFile.Close(); _ = os.Remove(zipPath) }
	}()
	zipWriter := zip.NewWriter(zipFile)

	writtenClips := 0
	for index, clip := range clips {
		if err := ctx.Err(); err != nil { _ = zipWriter.Close(); return nil, "", err }
		source, sourceInfo, err := s.openArchiveReadFile(clip.relative)
		if err != nil { _ = zipWriter.Close(); return nil, "", fmt.Errorf("open archive segment %s: %w", clip.name, err) }
		actualDuration, durationErr := mp4Duration(source, sourceInfo.Size())
		if durationErr != nil {
			_ = source.Close(); _ = zipWriter.Close()
			return nil, "", fmt.Errorf("read duration for %s: %w", clip.name, durationErr)
		}
		if clip.offset >= actualDuration || clip.duration <= 0 {
			_ = source.Close()
			continue
		}
		if clip.offset+clip.duration > actualDuration {
			clip.duration = actualDuration - clip.offset
		}
		if clip.offset <= 0.001 && clip.duration >= actualDuration-0.001 {
			header := &zip.FileHeader{Name: date + "/" + clip.name, Method: zip.Store}
			header.SetModTime(clip.modTime)
			entryWriter, createErr := zipWriter.CreateHeader(header)
			if createErr == nil { _, createErr = io.Copy(entryWriter, source) }
			closeErr := source.Close()
			if createErr != nil || closeErr != nil {
				_ = zipWriter.Close()
				if createErr != nil { return nil, "", createErr }
				return nil, "", closeErr
			}
			writtenClips++
			continue
		}
		outputPath := filepath.Join(tempDir, fmt.Sprintf("clip-%06d.mp4", index))
		offsetArg := strconv.FormatFloat(clip.offset, 'f', 6, 64)
		durationArg := strconv.FormatFloat(clip.duration, 'f', 6, 64)
		stderr := &cappedBuffer{max: 16 * 1024}
		cmd := exec.CommandContext(ctx, s.archiveFFmpegPath(),
			"-nostdin", "-hide_banner", "-loglevel", "error", "-y",
			"-i", "/proc/self/fd/3", "-ss", offsetArg, "-t", durationArg,
			"-map", "0:v:0", "-map", "0:a?", "-sn", "-dn",
			"-c:v", "libx264", "-preset", "veryfast", "-crf", "22", "-threads", "2", "-pix_fmt", "yuv420p",
			"-c:a", "aac", "-b:a", "128k", "-movflags", "+faststart", "-f", "mp4", outputPath)
		cmd.ExtraFiles = []*os.File{source}
		cmd.Stderr = stderr
		runErr := cmd.Run()
		closeErr := source.Close()
		if runErr != nil {
			_ = zipWriter.Close()
			detail := strings.TrimSpace(stderr.String())
			if detail != "" { return nil, "", fmt.Errorf("FFmpeg не смог обрезать %s: %s", clip.name, detail) }
			return nil, "", fmt.Errorf("FFmpeg не смог обрезать %s: %w", clip.name, runErr)
		}
		if closeErr != nil { _ = zipWriter.Close(); return nil, "", closeErr }
		output, err := os.Open(outputPath)
		if err != nil { _ = zipWriter.Close(); return nil, "", fmt.Errorf("open trimmed clip: %w", err) }
		outputInfo, err := output.Stat()
		if err != nil || !outputInfo.Mode().IsRegular() || outputInfo.Size() == 0 {
			_ = output.Close(); _ = zipWriter.Close()
			if err != nil { return nil, "", err }
			return nil, "", fmt.Errorf("FFmpeg produced an empty clip for %s", clip.name)
		}
		clipStart := clip.start + clip.offset
		startLabel := formatArchiveClock(clipStart)
		endLabel := formatArchiveClock(clipStart + clip.duration)
		entryName := fmt.Sprintf("%s/clip-%03d_%s-%s.mp4", date, index+1, startLabel, endLabel)
		header := &zip.FileHeader{Name: entryName, Method: zip.Store}
		header.SetModTime(clip.modTime)
		entryWriter, createErr := zipWriter.CreateHeader(header)
		if createErr == nil { _, createErr = io.Copy(entryWriter, output) }
		outputCloseErr := output.Close()
		_ = os.Remove(outputPath)
		if createErr != nil || outputCloseErr != nil {
			_ = zipWriter.Close()
			if createErr != nil { return nil, "", createErr }
			return nil, "", outputCloseErr
		}
		writtenClips++
	}
	if writtenClips == 0 {
		_ = zipWriter.Close()
		return nil, "", os.ErrNotExist
	}
	if err := zipWriter.Close(); err != nil { return nil, "", fmt.Errorf("finalize archive ZIP: %w", err) }
	if err := zipFile.Sync(); err != nil { return nil, "", fmt.Errorf("sync archive ZIP: %w", err) }
	if _, err := zipFile.Seek(0, io.SeekStart); err != nil { return nil, "", err }
	ok = true
	return zipFile, zipPath, nil
}

func slicesSortArchiveClips(clips []archiveClip) {
	sort.Slice(clips, func(i, j int) bool { return clips[i].start < clips[j].start })
}

func formatArchiveClock(seconds float64) string {
	millis := int64(seconds*1000 + 0.5)
	hours := millis / 3_600_000
	minutes := (millis / 60_000) % 60
	secs := (millis / 1000) % 60
	fraction := millis % 1000
	return fmt.Sprintf("%02d-%02d-%02d.%03d", hours, minutes, secs, fraction)
}
