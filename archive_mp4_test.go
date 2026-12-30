package main

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func makeMP4WithMovieHeader(version byte, timescale uint32, duration uint64) []byte {
	var mvhdPayload []byte
	if version == 0 {
		mvhdPayload = make([]byte, 20)
		mvhdPayload[0] = 0
		binary.BigEndian.PutUint32(mvhdPayload[12:16], timescale)
		binary.BigEndian.PutUint32(mvhdPayload[16:20], uint32(duration))
	} else {
		mvhdPayload = make([]byte, 32)
		mvhdPayload[0] = 1
		binary.BigEndian.PutUint32(mvhdPayload[20:24], timescale)
		binary.BigEndian.PutUint64(mvhdPayload[24:32], duration)
	}
	mvhd := append([]byte{}, make([]byte, 8)...)
	binary.BigEndian.PutUint32(mvhd[:4], uint32(8+len(mvhdPayload)))
	copy(mvhd[4:8], "mvhd")
	mvhd = append(mvhd, mvhdPayload...)
	moov := append([]byte{}, make([]byte, 8)...)
	binary.BigEndian.PutUint32(moov[:4], uint32(8+len(mvhd)))
	copy(moov[4:8], "moov")
	moov = append(moov, mvhd...)
	free := make([]byte, 12)
	binary.BigEndian.PutUint32(free[:4], uint32(len(free)))
	copy(free[4:8], "free")
	return append(free, moov...)
}

func TestMP4DurationVersion0(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v0.mp4")
	data := makeMP4WithMovieHeader(0, 1000, 125500)
	if err := os.WriteFile(path, data, 0600); err != nil { t.Fatal(err) }
	f, err := os.Open(path); if err != nil { t.Fatal(err) }; defer f.Close()
	got, err := mp4Duration(f, int64(len(data)))
	if err != nil { t.Fatal(err) }
	if got != 125.5 { t.Fatalf("duration = %v, want 125.5", got) }
}

func TestMP4DurationVersion1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v1.mp4")
	data := makeMP4WithMovieHeader(1, 90000, 9000000)
	if err := os.WriteFile(path, data, 0600); err != nil { t.Fatal(err) }
	f, err := os.Open(path); if err != nil { t.Fatal(err) }; defer f.Close()
	got, err := mp4Duration(f, int64(len(data)))
	if err != nil { t.Fatal(err) }
	if got != 100 { t.Fatalf("duration = %v, want 100", got) }
}

func TestMP4DurationRejectsInvalidFiles(t *testing.T) {
	for _, data := range [][]byte{nil, []byte("not mp4"), []byte{0,0,0,20,'m','o','o','v'}} {
		path := filepath.Join(t.TempDir(), "bad.mp4")
		if err := os.WriteFile(path, data, 0600); err != nil { t.Fatal(err) }
		f, err := os.Open(path); if err != nil { t.Fatal(err) }
		_, parseErr := mp4Duration(f, int64(len(data)))
		f.Close()
		if parseErr == nil { t.Fatalf("expected invalid MP4 error for %q", data) }
	}
}

func TestMP4DurationRejectsZeroTimescale(t *testing.T) {
	data := makeMP4WithMovieHeader(0, 0, 100)
	path := filepath.Join(t.TempDir(), "zero.mp4")
	if err := os.WriteFile(path, data, 0600); err != nil { t.Fatal(err) }
	f, err := os.Open(path); if err != nil { t.Fatal(err) }; defer f.Close()
	if _, err := mp4Duration(f, int64(len(data))); err == nil { t.Fatal("expected zero-timescale error") }
}
