package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

type RecordingMode string

const (
	RecordingModeContinuous       RecordingMode = "continuous"
	RecordingModeMotion           RecordingMode = "motion"
	RecordingModeSchedule         RecordingMode = "schedule"
	RecordingModeScheduleMotion   RecordingMode = "schedule_motion"
	RecordingModeScheduleOrMotion RecordingMode = "schedule_or_motion"
)

// Weekday: Monday=1 ... Sunday=7.
// If EndTime is earlier than StartTime, the interval crosses midnight.
type RecordingInterval struct {
	Weekday   int    `json:"weekday"`
	StartTime string `json:"start_time"`
	EndTime   string `json:"end_time"`
}

func parseClockTime(value string) (int, error) {
	parts := strings.Split(value, ":")
	if len(parts) != 2 || len(parts[0]) != 2 || len(parts[1]) != 2 {
		return 0, fmt.Errorf("expected HH:MM")
	}

	hour, err := strconv.Atoi(parts[0])
	if err != nil || hour < 0 || hour > 23 {
		return 0, fmt.Errorf("hour must be between 00 and 23")
	}

	minute, err := strconv.Atoi(parts[1])
	if err != nil || minute < 0 || minute > 59 {
		return 0, fmt.Errorf("minute must be between 00 and 59")
	}

	return hour*60 + minute, nil
}

func ValidateRecordingIntervals(intervals []RecordingInterval) error {
	for i, interval := range intervals {
		if interval.Weekday < 1 || interval.Weekday > 7 {
			return fmt.Errorf("interval %d: weekday must be between 1 and 7", i)
		}

		start, err := parseClockTime(interval.StartTime)
		if err != nil {
			return fmt.Errorf("interval %d: invalid start_time: %w", i, err)
		}

		end, err := parseClockTime(interval.EndTime)
		if err != nil {
			return fmt.Errorf("interval %d: invalid end_time: %w", i, err)
		}

		if start == end {
			return fmt.Errorf("interval %d: start_time and end_time must differ", i)
		}
	}
	return nil
}

func isoWeekday(day time.Weekday) int {
	if day == time.Sunday {
		return 7
	}
	return int(day)
}

func IsWithinRecordingSchedule(
	now time.Time,
	loc *time.Location,
	intervals []RecordingInterval,
) (bool, error) {
	if loc == nil {
		return false, fmt.Errorf("schedule timezone is required")
	}

	if err := ValidateRecordingIntervals(intervals); err != nil {
		return false, err
	}

	localNow := now.In(loc)
	minuteNow := localNow.Hour()*60 + localNow.Minute()

	today := isoWeekday(localNow.Weekday())
	yesterday := today - 1
	if yesterday == 0 {
		yesterday = 7
	}

	for _, interval := range intervals {
		start, _ := parseClockTime(interval.StartTime)
		end, _ := parseClockTime(interval.EndTime)

		if start < end {
			if interval.Weekday == today &&
				minuteNow >= start && minuteNow < end {
				return true, nil
			}
			continue
		}

		// Overnight interval.
		if interval.Weekday == today && minuteNow >= start {
			return true, nil
		}

		if interval.Weekday == yesterday && minuteNow < end {
			return true, nil
		}
	}

	return false, nil
}

// motionUntil is the end of the post-motion recording period.
// The caller extends this deadline whenever a new motion event arrives.
func ShouldRecord(
	mode RecordingMode,
	now time.Time,
	loc *time.Location,
	intervals []RecordingInterval,
	motionActive bool,
	motionUntil time.Time,
) (bool, error) {
	motionWanted := motionActive ||
		(!motionUntil.IsZero() && now.Before(motionUntil))

	switch mode {
	case RecordingModeContinuous:
		return true, nil

	case RecordingModeMotion:
		return motionWanted, nil

	case RecordingModeSchedule,
		RecordingModeScheduleMotion,
		RecordingModeScheduleOrMotion:

		inSchedule, err := IsWithinRecordingSchedule(now, loc, intervals)
		if err != nil {
			return false, err
		}

		switch mode {
		case RecordingModeSchedule:
			return inSchedule, nil
		case RecordingModeScheduleMotion:
			return inSchedule && motionWanted, nil
		default:
			return inSchedule || motionWanted, nil
		}

	default:
		return false, fmt.Errorf("unknown recording mode %q", mode)
	}
}
