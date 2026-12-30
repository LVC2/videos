package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func newLifecycleTestServer(t *testing.T) (*Server, string, func()) {
	t.Helper()

	go2rtc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/streams" || r.Method != http.MethodPatch {
			http.Error(w, "unexpected go2rtc request", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	cameraHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "motion endpoint unavailable in lifecycle test", http.StatusServiceUnavailable)
	}))

	s := &Server{
		cfg: Config{Go2RTC: go2rtc.URL, MotionPostSeconds: 1},
		runtimes: map[string]*cameraRuntime{},
		motionRuntimes: map[string]*motionRuntime{},
		recordingRuntimes: map[string]*recordingRuntime{},
		backgroundRuntimes: map[string]*backgroundRuntime{},
		http: go2rtc.Client(),
	}
	cleanup := func() {
		for id := range s.backgroundRuntimes {
			s.stopBackground(id)
		}
		cameraHTTP.Close()
		go2rtc.Close()
	}
	return s, cameraHTTP.Listener.Addr().String(), cleanup
}

func lifecycleTestCamera(id, ip string) Camera {
	return Camera{
		ID: id,
		Name: "Test camera",
		IP: ip,
		RTSP: "rtsp://127.0.0.1:554/Streaming/Channels/101",
		Enabled: true,
		SourceType: "ip",
		RecordingMode: RecordingModeMotion,
		ScheduleTimezone: "UTC",
	}
}

func waitForLifecycle(t *testing.T, s *Server, id string, want bool) *backgroundRuntime {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.RLock()
		got := s.backgroundRuntimes[id]
		s.mu.RUnlock()
		if (got != nil) == want {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("background runtime presence for %q did not become %v", id, want)
	return nil
}

func TestSyncBackgroundCamerasStartsEnabledIPWithoutViewing(t *testing.T) {
	s, cameraIP, cleanup := newLifecycleTestServer(t)
	defer cleanup()

	camera := lifecycleTestCamera("front-door", cameraIP)
	s.syncBackgroundCameras([]Camera{camera})

	runtime := waitForLifecycle(t, s, camera.ID, true)
	if runtime.Camera.ID != camera.ID {
		t.Fatalf("runtime camera = %q, want %q", runtime.Camera.ID, camera.ID)
	}
	s.mu.RLock()
	_, viewing := s.runtimes[camera.ID]
	s.mu.RUnlock()
	if viewing {
		t.Fatal("background lifecycle unexpectedly started a viewing runtime")
	}
}

func TestSyncBackgroundCamerasDoesNotRestartUnchangedCamera(t *testing.T) {
	s, cameraIP, cleanup := newLifecycleTestServer(t)
	defer cleanup()

	camera := lifecycleTestCamera("front-door", cameraIP)
	s.syncBackgroundCameras([]Camera{camera})
	first := waitForLifecycle(t, s, camera.ID, true)

	s.syncBackgroundCameras([]Camera{camera})
	second := waitForLifecycle(t, s, camera.ID, true)
	if first != second {
		t.Fatal("unchanged camera background runtime was restarted")
	}
}

func TestSyncBackgroundCamerasRestartsChangedCamera(t *testing.T) {
	s, cameraIP, cleanup := newLifecycleTestServer(t)
	defer cleanup()

	camera := lifecycleTestCamera("front-door", cameraIP)
	s.syncBackgroundCameras([]Camera{camera})
	first := waitForLifecycle(t, s, camera.ID, true)

	changed := camera
	changed.Name = "Renamed camera"
	s.syncBackgroundCameras([]Camera{changed})
	second := waitForLifecycle(t, s, camera.ID, true)
	if first == second {
		t.Fatal("changed camera kept its previous background runtime")
	}
	if second.Camera.Name != changed.Name {
		t.Fatalf("runtime camera name = %q, want %q", second.Camera.Name, changed.Name)
	}
}

func TestSyncBackgroundCamerasStopsDisabledAndRemovedCameras(t *testing.T) {
	tests := []struct {
		name string
		next []Camera
	}{
		{name: "disabled", next: []Camera{{ID: "front-door", Enabled: false, SourceType: "ip"}}},
		{name: "removed", next: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, cameraIP, cleanup := newLifecycleTestServer(t)
			defer cleanup()

			camera := lifecycleTestCamera("front-door", cameraIP)
			s.syncBackgroundCameras([]Camera{camera})
			waitForLifecycle(t, s, camera.ID, true)

			s.syncBackgroundCameras(tt.next)
			waitForLifecycle(t, s, camera.ID, false)
		})
	}
}

func TestSyncBackgroundCamerasSkipsDVR(t *testing.T) {
	s, cameraIP, cleanup := newLifecycleTestServer(t)
	defer cleanup()

	camera := lifecycleTestCamera("dvr-channel", cameraIP)
	camera.SourceType = "dvr"
	s.syncBackgroundCameras([]Camera{camera})

	waitForLifecycle(t, s, camera.ID, false)
}

func TestRunBackgroundReconcilerStopsOnContextCancellation(t *testing.T) {
	s, cameraIP, cleanup := newLifecycleTestServer(t)
	defer cleanup()

	camera := lifecycleTestCamera("front-door", cameraIP)
	s.cameras = []Camera{camera}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.runBackgroundReconciler(ctx)
		close(done)
	}()

	waitForLifecycle(t, s, camera.ID, true)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("background reconciler did not stop after context cancellation")
	}
	waitForLifecycle(t, s, camera.ID, false)
}
