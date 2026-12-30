USE videos;

ALTER TABLE cameras
  ADD COLUMN IF NOT EXISTS recording_mode VARCHAR(32) NULL,
  ADD COLUMN IF NOT EXISTS motion_post_seconds INT UNSIGNED NULL,
  ADD COLUMN IF NOT EXISTS schedule_timezone VARCHAR(64) NULL;

UPDATE cameras
SET
  recording_mode = COALESCE(recording_mode, 'motion'),
  schedule_timezone = COALESCE(schedule_timezone, 'Asia/Almaty')
WHERE COALESCE(source_type, 'ip') = 'ip';

CREATE TABLE IF NOT EXISTS camera_recording_intervals (
  id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  camera_id BIGINT UNSIGNED NOT NULL,
  weekday TINYINT UNSIGNED NOT NULL,
  start_time TIME NOT NULL,
  end_time TIME NOT NULL,
  created_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_recording_intervals_camera_day (camera_id, weekday),
  CONSTRAINT fk_recording_intervals_camera
    FOREIGN KEY (camera_id) REFERENCES cameras(id) ON DELETE CASCADE,
  CONSTRAINT chk_recording_intervals_weekday
    CHECK (weekday BETWEEN 1 AND 7),
  CONSTRAINT chk_recording_intervals_time
    CHECK (start_time <> end_time)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
