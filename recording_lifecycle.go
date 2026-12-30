package main

import (
	"context"
	"log"
	"reflect"
	"time"
)

// runBackgroundReconciler owns the lifecycle of VMD and recording.
// It deliberately does not depend on camera viewing or Autostart.
func (s *Server) runBackgroundReconciler(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		s.mu.RLock()
		cameras := append([]Camera(nil), s.cameras...)
		s.mu.RUnlock()

		s.syncBackgroundCameras(cameras)

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) syncBackgroundCameras(cameras []Camera) {
	desired := make(map[string]Camera)
	for _, camera := range cameras {
		if camera.Enabled && camera.SourceType != "dvr" {
			desired[camera.ID] = camera
		}
	}

	s.mu.RLock()
	existing := make(map[string]Camera, len(s.backgroundRuntimes))
	for id, runtime := range s.backgroundRuntimes {
		existing[id] = runtime.Camera
	}
	s.mu.RUnlock()

	for id, current := range existing {
		next, ok := desired[id]
		if !ok || !reflect.DeepEqual(current, next) {
			s.stopBackground(id)
			if !ok {
				// A disabled or deleted camera must stop viewing as well.
				s.stop(id)
			}
		}
	}

	for id, camera := range desired {
		if current, ok := existing[id]; ok && reflect.DeepEqual(current, camera) {
			continue
		}
		if err := s.startBackground(camera); err != nil {
			log.Printf("camera %s background lifecycle start failed: %v", id, err)
		}
	}
}

func (s *Server) startBackground(camera Camera) error {
	if !camera.Enabled || camera.SourceType == "dvr" {
		return nil
	}

	// The recording source must exist even when nobody is viewing the camera.
	if err := s.ensureGo2RTCStream(camera.ID+"_main", camera.RTSP); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	if current := s.backgroundRuntimes[camera.ID]; current != nil {
		if reflect.DeepEqual(current.Camera, camera) {
			s.mu.Unlock()
			cancel()
			return nil
		}
		current.Cancel()
	}
	s.backgroundRuntimes[camera.ID] = &backgroundRuntime{
		Cancel: cancel,
		Camera: camera,
	}
	if s.motionRuntimes[camera.ID] == nil {
		s.motionRuntimes[camera.ID] = &motionRuntime{}
	}
	s.mu.Unlock()

	go s.motionLoop(ctx, camera)
	go s.recordingSupervisor(ctx, camera)
	log.Printf("camera %s background VMD/recording lifecycle started", camera.ID)
	return nil
}

func (s *Server) stopBackground(id string) {
	s.mu.Lock()
	runtime := s.backgroundRuntimes[id]
	if runtime != nil {
		delete(s.backgroundRuntimes, id)
		runtime.Cancel()
	}
	if motion := s.motionRuntimes[id]; motion != nil {
		if motion.StopTimer != nil {
			motion.StopTimer.Stop()
		}
		motion.Active = false
		motion.MotionUntil = time.Time{}
	}
	s.mu.Unlock()

	s.stopRecording(id)
	if runtime != nil {
		log.Printf("camera %s background VMD/recording lifecycle stopped", id)
	}
}

func (s *Server) recordingSupervisor(ctx context.Context, camera Camera) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	defer s.stopRecording(camera.ID)

	lastDecisionError := ""
	for {
		now := time.Now()
		s.mu.RLock()
		motion := s.motionRuntimes[camera.ID]
		motionActive := motion != nil && motion.Active
		var motionUntil time.Time
		if motion != nil {
			motionUntil = motion.MotionUntil
		}
		recording := s.recordingRuntimes[camera.ID] != nil &&
			s.recordingRuntimes[camera.ID].Recording
		s.mu.RUnlock()

		timezone := camera.ScheduleTimezone
		if timezone == "" {
			timezone = "Asia/Almaty"
		}
		location, err := time.LoadLocation(timezone)
		if err == nil {
			mode := camera.RecordingMode
			if mode == "" {
				mode = RecordingModeMotion
			}
			var shouldRecord bool
			shouldRecord, err = ShouldRecord(
				mode,
				now,
				location,
				camera.RecordingIntervals,
				motionActive,
				motionUntil,
			)
			if err == nil {
				lastDecisionError = ""
				if shouldRecord && !recording {
					if startErr := s.startRecording(camera.ID); startErr != nil {
						log.Printf("camera %s recording start deferred: %v", camera.ID, startErr)
					}
				} else if !shouldRecord && recording {
					s.stopRecording(camera.ID)
				}
			}
		}
		if err != nil {
			message := err.Error()
			if message != lastDecisionError {
				log.Printf("camera %s recording policy: %v", camera.ID, err)
				lastDecisionError = message
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
