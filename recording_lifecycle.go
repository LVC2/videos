package main

import (
	"context"
	"fmt"
	"log"
	"reflect"
	"sync"
	"time"
)

// runBackgroundReconciler owns the lifecycle of VMD and recording.
// It deliberately does not depend on camera viewing or Autostart.
func (s *Server) runBackgroundReconciler(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	defer s.stopAllBackgroundCameras()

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

// stopAllBackgroundCameras releases every worker owned by the reconciler.
func (s *Server) stopAllBackgroundCameras() {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	s.mu.RLock()
	ids := make([]string, 0, len(s.backgroundRuntimes))
	for id := range s.backgroundRuntimes {
		ids = append(ids, id)
	}
	s.mu.RUnlock()

	for _, id := range ids {
		s.stopBackground(id)
	}
}

func (s *Server) syncBackgroundCameras(cameras []Camera) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	desired := make(map[string]Camera)
	enabledIDs := make(map[string]struct{})
	for _, camera := range cameras {
		if !camera.Enabled {
			continue
		}
		enabledIDs[camera.ID] = struct{}{}
		if camera.SourceType != "dvr" {
			desired[camera.ID] = camera
		}
	}

	s.mu.RLock()
	existing := make(map[string]Camera, len(s.backgroundRuntimes))
	for id, runtime := range s.backgroundRuntimes {
		existing[id] = runtime.Camera
	}
	viewingIDs := make([]string, 0, len(s.runtimes))
	for id := range s.runtimes {
		viewingIDs = append(viewingIDs, id)
	}
	s.mu.RUnlock()

	for _, id := range viewingIDs {
		if _, enabled := enabledIDs[id]; !enabled {
			s.stop(id)
		}
	}

	for id, current := range existing {
		next, ok := desired[id]
		if !ok || !reflect.DeepEqual(current, next) {
			s.stopBackground(id)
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
		s.mu.Unlock()
		cancel()
		if reflect.DeepEqual(current.Camera, camera) {
			return nil
		}
		return fmt.Errorf("camera %s background lifecycle changed during reconciliation", camera.ID)
	}
	done := make(chan struct{})
	s.backgroundRuntimes[camera.ID] = &backgroundRuntime{
		Cancel: cancel,
		Camera: camera,
		Done:   done,
	}
	if s.motionRuntimes[camera.ID] == nil {
		s.motionRuntimes[camera.ID] = &motionRuntime{}
	}
	s.mu.Unlock()

	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		s.motionLoop(ctx, camera)
	}()
	go func() {
		defer workers.Done()
		s.recordingSupervisor(ctx, camera)
	}()
	go func() {
		workers.Wait()
		close(done)
	}()
	log.Printf("camera %s background VMD/recording lifecycle started", camera.ID)
	return nil
}

func (s *Server) stopBackground(id string) {
	s.mu.Lock()
	runtime := s.backgroundRuntimes[id]
	var done <-chan struct{}
	if runtime != nil {
		delete(s.backgroundRuntimes, id)
		runtime.Cancel()
		done = runtime.Done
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
	if done != nil {
		<-done
	}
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
