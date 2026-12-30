package main

import (
	"testing"
)

func TestArchiveClipWindow(t *testing.T) {
	tests := []struct {
		name string
		start, duration, requestedStart, requestedEnd float64
		wantOffset, wantDuration float64
		wantOK bool
	}{
		{"inside segment", 100, 300, 150, 200, 50, 50, true},
		{"clip segment start", 100, 300, 50, 200, 0, 100, true},
		{"clip segment end", 100, 300, 350, 500, 250, 50, true},
		{"whole segment", 100, 300, 0, 86400, 0, 300, true},
		{"before segment", 100, 300, 0, 99, 0, 0, false},
		{"after segment", 100, 300, 401, 500, 0, 0, false},
		{"zero duration", 100, 0, 0, 500, 0, 0, false},
		{"invalid range", 100, 300, 200, 200, 0, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			offset, duration, ok := archiveClipWindow(tt.start, tt.duration, tt.requestedStart, tt.requestedEnd)
			if ok != tt.wantOK || offset != tt.wantOffset || duration != tt.wantDuration {
				t.Fatalf("got (%v, %v, %v), want (%v, %v, %v)", offset, duration, ok, tt.wantOffset, tt.wantDuration, tt.wantOK)
			}
		})
	}
}

func TestFormatArchiveClock(t *testing.T) {
	if got := formatArchiveClock(3661.234); got != "01-01-01.234" {
		t.Fatalf("formatArchiveClock = %q, want 01-01-01.234", got)
	}
}

func TestArchiveClipNeedsTrim(t *testing.T) {
	tests := []struct {
		name string
		offset, duration, segmentDuration float64
		want bool
	}{
		{"full segment", 0, 300, 300, false},
		{"partial beginning", 12.5, 287.5, 300, true},
		{"partial ending", 0, 250, 300, true},
		{"small timestamp rounding", 0.0005, 299.9995, 300, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := archiveClipNeedsTrim(tt.offset, tt.duration, tt.segmentDuration); got != tt.want {
				t.Fatalf("archiveClipNeedsTrim = %v, want %v", got, tt.want)
			}
		})
	}
}
