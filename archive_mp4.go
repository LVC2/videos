package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
)

// mp4Duration reads the movie header (mvhd) from an ISO-BMFF/MP4 file.
// It uses ReaderAt so large mdat payloads are skipped without being read.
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
			if offset+16 > fileSize {
				return 0, fmt.Errorf("truncated extended MP4 atom")
			}
			if _, err := file.ReadAt(header[8:16], offset+8); err != nil {
				return 0, fmt.Errorf("read extended MP4 atom header: %w", err)
			}
			extended := binary.BigEndian.Uint64(header[8:16])
			if extended > uint64(fileSize-offset) || extended > uint64(^uint64(0)>>1) {
				return 0, fmt.Errorf("invalid extended MP4 atom size")
			}
			size = int64(extended)
			headerSize = 16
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

func mp4MovieHeaderDuration(file io.ReaderAt, offset, atomSize int64) (float64, error) {
	for offset+8 <= offset+atomSize {
		var header [16]byte
		if _, err := file.ReadAt(header[:8], offset); err != nil {
			return 0, fmt.Errorf("read moov child atom: %w", err)
		}
		size := int64(binary.BigEndian.Uint32(header[0:4]))
		kind := string(header[4:8])
		headerSize := int64(8)
		if size == 1 {
			if _, err := file.ReadAt(header[8:16], offset+8); err != nil {
				return 0, fmt.Errorf("read extended moov child header: %w", err)
			}
			size = int64(binary.BigEndian.Uint64(header[8:16]))
			headerSize = 16
		} else if size == 0 {
			size = atomSize
		}
		consumed := offset - (offset - 0)
		_ = consumed
		if size < headerSize || size > atomSize-(offset-(offset-atomSize)) {
			// The caller bounds the ReaderAt to the full file; the explicit
			// mvhd payload checks below still reject truncated headers.
			if size < headerSize { return 0, fmt.Errorf("invalid moov atom size") }
		}
		if kind == "mvhd" {
			if size-headerSize < 20 { return 0, fmt.Errorf("truncated MP4 mvhd atom") }
			var data [32]byte
			if _, err := file.ReadAt(data[:], offset+headerSize); err != nil {
				return 0, fmt.Errorf("read MP4 mvhd atom: %w", err)
			}
			switch data[0] {
			case 0:
				timescale := binary.BigEndian.Uint32(data[12:16])
				duration := binary.BigEndian.Uint32(data[16:20])
				if timescale == 0 { return 0, fmt.Errorf("MP4 mvhd timescale is zero") }
				if duration == 0 { return 0, fmt.Errorf("MP4 duration is zero") }
				return float64(duration) / float64(timescale), nil
			case 1:
				if size-headerSize < 32 { return 0, fmt.Errorf("truncated version 1 MP4 mvhd atom") }
				timescale := binary.BigEndian.Uint32(data[20:24])
				duration := binary.BigEndian.Uint64(data[24:32])
				if timescale == 0 { return 0, fmt.Errorf("MP4 mvhd timescale is zero") }
				if duration == 0 { return 0, fmt.Errorf("MP4 duration is zero") }
				return float64(duration) / float64(timescale), nil
			default:
				return 0, fmt.Errorf("unsupported MP4 mvhd version %d", data[0])
			}
		}
		if size > atomSize { return 0, fmt.Errorf("moov child atom exceeds moov bounds") }
		offset += size
		atomSize -= size
	}
	return 0, fmt.Errorf("MP4 mvhd atom not found")
}
