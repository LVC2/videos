package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// mp4Duration reads the movie header (mvhd) from an ISO-BMFF/MP4 file.
// ReaderAt skips large mdat payloads without reading them into memory.
func mp4Duration(file *os.File, fileSize int64) (float64, error) {
	if file == nil || fileSize < 8 {
		return 0, fmt.Errorf("MP4 file is too small")
	}
	for offset := int64(0); offset+8 <= fileSize; {
		var header [16]byte
		if _, err := file.ReadAt(header[:8], offset); err != nil {
			return 0, fmt.Errorf("read MP4 atom header: %w", err)
		}
		size := int64(binary.BigEndian.Uint32(header[0:4]))
		kind := string(header[4:8])
		headerSize := int64(8)
		if size == 1 {
			if offset+16 > fileSize { return 0, fmt.Errorf("truncated extended MP4 atom") }
			if _, err := file.ReadAt(header[8:16], offset+8); err != nil {
				return 0, fmt.Errorf("read extended MP4 atom header: %w", err)
			}
			extended := binary.BigEndian.Uint64(header[8:16])
			if extended > uint64(fileSize-offset) || extended > uint64(^uint64(0)>>1) {
				return 0, fmt.Errorf("invalid extended MP4 atom size")
			}
			size, headerSize = int64(extended), 16
		} else if size == 0 {
			size = fileSize - offset
		}
		if size < headerSize || size > fileSize-offset {
			return 0, fmt.Errorf("invalid MP4 atom %q size", kind)
		}
		if kind == "moov" {
			return mp4MovieHeaderDuration(file, offset+headerSize, size-headerSize)
		}
		offset += size
	}
	return 0, fmt.Errorf("MP4 movie atom not found")
}

func mp4MovieHeaderDuration(file io.ReaderAt, payloadOffset, payloadSize int64) (float64, error) {
	for cursor := int64(0); cursor+8 <= payloadSize; {
		var header [16]byte
		if _, err := file.ReadAt(header[:8], payloadOffset+cursor); err != nil {
			return 0, fmt.Errorf("read moov child atom: %w", err)
		}
		size := int64(binary.BigEndian.Uint32(header[0:4]))
		kind := string(header[4:8])
		headerSize := int64(8)
		if size == 1 {
			if cursor+16 > payloadSize { return 0, fmt.Errorf("truncated extended moov child atom") }
			if _, err := file.ReadAt(header[8:16], payloadOffset+cursor+8); err != nil {
				return 0, fmt.Errorf("read extended moov child header: %w", err)
			}
			extended := binary.BigEndian.Uint64(header[8:16])
			if extended > uint64(payloadSize-cursor) || extended > uint64(^uint64(0)>>1) {
				return 0, fmt.Errorf("invalid extended moov child size")
			}
			size, headerSize = int64(extended), 16
		} else if size == 0 {
			size = payloadSize - cursor
		}
		if size < headerSize || size > payloadSize-cursor {
			return 0, fmt.Errorf("invalid moov child atom %q size", kind)
		}
		if kind == "mvhd" {
			var version [1]byte
			if _, err := file.ReadAt(version[:], payloadOffset+cursor+headerSize); err != nil {
				return 0, fmt.Errorf("read MP4 mvhd version: %w", err)
			}
			switch version[0] {
			case 0:
				var data [20]byte
				if size-headerSize < int64(len(data)) { return 0, fmt.Errorf("truncated MP4 mvhd atom") }
				if _, err := file.ReadAt(data[:], payloadOffset+cursor+headerSize); err != nil {
					return 0, fmt.Errorf("read MP4 mvhd atom: %w", err)
				}
				timescale := binary.BigEndian.Uint32(data[12:16])
				duration := binary.BigEndian.Uint32(data[16:20])
				if timescale == 0 || duration == 0 { return 0, fmt.Errorf("MP4 mvhd has zero timescale or duration") }
				return float64(duration) / float64(timescale), nil
			case 1:
				var data [32]byte
				if size-headerSize < int64(len(data)) { return 0, fmt.Errorf("truncated version 1 MP4 mvhd atom") }
				if _, err := file.ReadAt(data[:], payloadOffset+cursor+headerSize); err != nil {
					return 0, fmt.Errorf("read version 1 MP4 mvhd atom: %w", err)
				}
				timescale := binary.BigEndian.Uint32(data[20:24])
				duration := binary.BigEndian.Uint64(data[24:32])
				if timescale == 0 || duration == 0 { return 0, fmt.Errorf("MP4 mvhd has zero timescale or duration") }
				return float64(duration) / float64(timescale), nil
			default:
				return 0, fmt.Errorf("unsupported MP4 mvhd version %d", version[0])
			}
		}
		cursor += size
	}
	return 0, fmt.Errorf("MP4 mvhd atom not found")
}

// archiveMP4Metadata returns the actual movie duration and start time encoded
// by the recorder's filename. The file is opened through the verified SMB mount.
func (s *Server) archiveMP4Metadata(relative, date, name string) (os.FileInfo, time.Time, float64, error) {
	file, info, err := s.openArchiveReadFile(relative)
	if err != nil { return nil, time.Time{}, 0, err }
	defer file.Close()
	clock := strings.TrimSuffix(name, filepath.Ext(name))
	startedAt, err := time.ParseInLocation("2006-01-02 15-04-05.000", date+" "+clock, time.Local)
	if err != nil { return nil, time.Time{}, 0, fmt.Errorf("invalid archive segment timestamp %q: %w", name, err) }
	duration, err := mp4Duration(file, info.Size())
	if err != nil { return nil, time.Time{}, 0, fmt.Errorf("read duration for %q: %w", name, err) }
	return info, startedAt, duration, nil
}
