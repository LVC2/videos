package main

import (
	"testing"
	"time"
)

func testTime(value string) time.Time {
	t, err := time.Parse("2006-01-02 15:04", value)
	if err != nil {
		panic(err)
	}
	return t
}

func TestRecordingModes(t *testing.T) {
	loc := time.UTC
	intervals := []RecordingInterval{
		{Weekday: 1, StartTime: "09:00", EndTime: "17:00"},
	}

	tests := []struct {
		name   string
		mode   RecordingMode
		now    string
		motion bool
		until  time.Time
		want   bool
	}{
		{"continuous without motion", RecordingModeContinuous, "2026-12-28 20:00", false, time.Time{}, true},
		{"motion inactive", RecordingModeMotion, "2026-12-28 10:00", false, time.Time{}, false},
		{"motion active", RecordingModeMotion, "2026-12-28 10:00", true, time.Time{}, true},
		{"motion post delay", RecordingModeMotion, "2026-12-28 10:00", false, testTime("2026-12-28 10:00").Add(time.Minute), true},
		{"motion delay expired", RecordingModeMotion, "2026-12-28 10:02", false, testTime("2026-12-28 10:00").Add(time.Minute), false},
		{"schedule inside", RecordingModeSchedule, "2026-12-28 12:00", false, time.Time{}, true},
		{"schedule outside", RecordingModeSchedule, "2026-12-28 20:00", true, time.Time{}, false},
		{"schedule motion inside", RecordingModeScheduleMotion, "2026-12-28 12:00", true, time.Time{}, true},
		{"schedule motion no motion", RecordingModeScheduleMotion, "2026-12-28 12:00", false, time.Time{}, false},
		{"schedule motion outside", RecordingModeScheduleMotion, "2026-12-28 20:00", true, time.Time{}, false},
		{"schedule or motion inside", RecordingModeScheduleOrMotion, "2026-12-28 12:00", false, time.Time{}, true},
		{"schedule or motion outside with motion", RecordingModeScheduleOrMotion, "2026-12-28 20:00", true, time.Time{}, true},
		{"schedule or motion outside no motion", RecordingModeScheduleOrMotion, "2026-12-28 20:00", false, time.Time{}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ShouldRecord(tt.mode, testTime(tt.now), loc, intervals, tt.motion, tt.until)
			if err != nil {
				t.Fatalf("ShouldRecord error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("ShouldRecord() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRecordingScheduleOvernight(t *testing.T) {
	loc := time.UTC
	intervals := []RecordingInterval{
		{Weekday: 1, StartTime: "22:00", EndTime: "06:00"},
	}

	tests := []struct {
		name string
		now  string
		want bool
	}{
		{"Monday before start", "2026-12-28 21:59", false},
		{"Monday after start", "2026-12-28 22:00", true},
		{"Tuesday before end", "2026-12-29 05:59", true},
		{"Tuesday at end", "2026-12-29 06:00", false},
		{"Sunday before Monday interval", "2027-01-03 23:00", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := IsWithinRecordingSchedule(testTime(tt.now), loc, intervals)
			if err != nil {
				t.Fatalf("schedule error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("schedule = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRecordingScheduleValidation(t *testing.T) {
	tests := []struct {
		name      string
		interval  RecordingInterval
		wantError bool
	}{
		{"valid", RecordingInterval{1, "09:00", "17:00"}, false},
		{"invalid weekday", RecordingInterval{8, "09:00", "17:00"}, true},
		{"invalid hour", RecordingInterval{1, "25:00", "17:00"}, true},
		{"invalid minute", RecordingInterval{1, "09:70", "17:00"}, true},
		{"equal times", RecordingInterval{1, "09:00", "09:00"}, true},
		{"bad format", RecordingInterval{1, "9:00", "17:00"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateRecordingIntervals([]RecordingInterval{tt.interval})
			if (err != nil) != tt.wantError {
				t.Fatalf("error = %v, wantError = %v", err, tt.wantError)
			}
		})
	}
}

func TestRecordingScheduleRequiresTimezone(t *testing.T) {
	_, err := IsWithinRecordingSchedule(
		testTime("2026-12-28 12:00"),
		nil,
		nil,
	)
	if err == nil {
		t.Fatal("expected timezone error")
	}
}

func TestRecordingScheduleMultipleIntervals(t *testing.T) {
	loc := time.UTC
	intervals := []RecordingInterval{
		{Weekday: 1, StartTime: "08:00", EndTime: "12:00"},
		{Weekday: 1, StartTime: "14:00", EndTime: "18:00"},
	}

	tests := []struct {
		now  string
		want bool
	}{
		{"2026-12-28 07:59", false},
		{"2026-12-28 08:00", true},
		{"2026-12-28 12:00", false},
		{"2026-12-28 13:59", false},
		{"2026-12-28 14:00", true},
		{"2026-12-28 18:00", false},
	}

	for _, tt := range tests {
		got, err := IsWithinRecordingSchedule(testTime(tt.now), loc, intervals)
		if err != nil {
			t.Fatal(err)
		}
		if got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.now, got, tt.want)
		}
	}
}
