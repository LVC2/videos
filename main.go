package main

import (
	"archive/zip"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	dac "github.com/Snawoot/go-http-digest-auth-client"
	_ "github.com/go-sql-driver/mysql"
)

type Camera struct {
	DBID               int64
	ID                 string
	Name               string
	IP                 string
	Username           string
	Password           string
	RTSP               string
	SubRTSP            string
	Enabled            bool
	Autostart          bool
	SourceType         string
	DVRDeviceID        sql.NullInt64
	DVRChannel         int
	DVRName            string
	SectionID          sql.NullInt64
	SectionName        string
	SortOrder          int
	RecordingMode      RecordingMode
	MotionPostSeconds  sql.NullInt64
	ScheduleTimezone   string
	RecordingIntervals []RecordingInterval
}

type Config struct {
	Listen            string `json:"listen"`
	Go2RTC            string `json:"go2rtc"`
	MediaDir          string `json:"media_dir"`
	ArchiveDir        string `json:"archive_dir"`
	ArchiveMount      string `json:"archive_mount"`
	SegmentSeconds    int    `json:"segment_seconds"`
	MotionPostSeconds int    `json:"motion_post_seconds"`
	DBDSN             string `json:"db_dsn"`
}

type cameraRuntime struct {
	Cancel            context.CancelFunc
	Started           time.Time
	RecordCancel      context.CancelFunc
	StopTimer         *time.Timer
	Recording         bool
	RecordingFile     string
	LastRecordAttempt time.Time
	StreamOK          bool
	StreamError       string
	LastFrame         time.Time
}

type motionRuntime struct {
	StopTimer         *time.Timer
	Active            bool
	MotionUntil       time.Time
	LastRecordAttempt time.Time
}

type recordingRuntime struct {
	Cancel        context.CancelFunc
	Recording     bool
	RecordingFile string
	Generation    uint64
}

type backgroundRuntime struct {
	Cancel context.CancelFunc
	Camera Camera
	Done   <-chan struct{}
}

type Server struct {
	cfg               Config
	db                *sql.DB
	cameras           []Camera
	runtimes           map[string]*cameraRuntime
	motionRuntimes     map[string]*motionRuntime
	recordingRuntimes  map[string]*recordingRuntime
	backgroundRuntimes map[string]*backgroundRuntime
	lifecycleMu       sync.Mutex
	mu                sync.RWMutex
	http              *http.Client
}

func main() {
	cfg, err := loadConfig("config.json")
	if err != nil {
		log.Fatal(err)
	}
	if cfg.Listen == "" {
		cfg.Listen = ":8090"
	}
	if cfg.Go2RTC == "" {
		cfg.Go2RTC = "http://127.0.0.1:1984"
	}
	cfg.Go2RTC = strings.TrimRight(cfg.Go2RTC, "/")
	if cfg.MediaDir == "" {
		cfg.MediaDir = "./runtime"
	}
	if cfg.ArchiveDir == "" {
		cfg.ArchiveDir = "/mnt/truenas/recordings"
	}
	if cfg.ArchiveMount == "" {
		cfg.ArchiveMount = "/mnt/truenas"
	}
	if cfg.SegmentSeconds <= 0 {
		cfg.SegmentSeconds = 300
	}
	if cfg.MotionPostSeconds <= 0 {
		cfg.MotionPostSeconds = 10
	}

	dsn := strings.TrimSpace(os.Getenv("VIDEOS_DB_DSN"))
	if dsn == "" {
		dsn = strings.TrimSpace(cfg.DBDSN)
	}
	if dsn == "" {
		log.Fatal("VIDEOS_DB_DSN is not configured")
	}

	db, err := sql.Open("mysql", dsn)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(30 * time.Minute)

	if err := db.Ping(); err != nil {
		log.Fatalf("MariaDB connection failed: %v", err)
	}

	cameras, err := loadCameras(db)
	if err != nil {
		log.Fatalf("loading cameras from MariaDB failed: %v", err)
	}
	if err := os.MkdirAll(cfg.MediaDir, 0755); err != nil {
		log.Fatal(err)
	}

	s := &Server{
		cfg:               cfg,
		db:                db,
		cameras:           cameras,
		runtimes:           map[string]*cameraRuntime{},
		motionRuntimes:     map[string]*motionRuntime{},
		recordingRuntimes:  map[string]*recordingRuntime{},
		backgroundRuntimes: map[string]*backgroundRuntime{},
		http:              &http.Client{Timeout: 15 * time.Second},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", s.health)
	mux.HandleFunc("/api/auth/status", s.authStatus)
	mux.HandleFunc("/api/auth/login", s.authLogin)
	mux.HandleFunc("/api/auth/logout", s.authLogout)
	mux.HandleFunc("/api/auth/bootstrap", s.authBootstrap)
	mux.HandleFunc("/api/config", s.configAPI)
	mux.HandleFunc("/api/users", s.usersAPI)
	mux.HandleFunc("/api/users/", s.userAction)
	mux.HandleFunc("/api/sections", s.sectionsAPI)
	mux.HandleFunc("/api/sections/", s.sectionAction)
	mux.HandleFunc("/api/cameras", s.camerasAPI)
	mux.HandleFunc("/api/dvrs", s.dvrsAPI)
	mux.HandleFunc("/api/dvrs/", s.dvrAction)
	mux.HandleFunc("/api/scan", s.scanAPI)
	mux.HandleFunc("/api/cameras/", s.cameraAction)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.FileServer(http.Dir("./web")).ServeHTTP(w, r)
			return
		}
		if _, ok := s.currentUser(r); !ok {
			http.ServeFile(w, r, "./web/index.html")
			return
		}
		http.FileServer(http.Dir("./web")).ServeHTTP(w, r)
	})

	log.Printf("video-core listening on %s", cfg.Listen)
	log.Printf("go2rtc API: %s", cfg.Go2RTC)

	// Background VMD and recording are independent from viewing/autostart.
	// Reconciliation also retries cameras whose go2rtc setup is temporarily unavailable.
	go s.runBackgroundReconciler(context.Background())

	// Start the HTTP API immediately. Camera autostart can take several seconds
	// per camera and must not make nginx return 502 while the service boots.
	go func() {
		for _, camera := range cameras {
			if camera.Enabled && camera.Autostart {
				if err := s.start(camera); err != nil {
					log.Printf("autostart camera %s failed: %v", camera.ID, err)
				}
			}
		}
	}()

	log.Fatal(http.ListenAndServe(cfg.Listen, withHeaders(mux)))
}

func loadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return Config{}, err
	}
	return c, nil
}

func loadCameras(db *sql.DB) ([]Camera, error) {
	const query = `SELECT c.id, c.slug, c.name, c.rtsp_url,
		COALESCE(c.rtsp_username, ''), COALESCE(c.rtsp_password, ''),
		c.enabled, c.autostart, COALESCE(c.source_type,'ip'), c.dvr_device_id, c.dvr_channel,
		COALESCE(d.name, ''), COALESCE(d.ip, ''), COALESCE(d.username, ''), COALESCE(d.password, ''),
		COALESCE(c.recording_mode, 'motion'), c.motion_post_seconds,
		COALESCE(c.schedule_timezone, 'Asia/Almaty'),
		c.section_id, COALESCE(s.name, ''), c.sort_order
		FROM cameras c
		LEFT JOIN sections s ON s.id = c.section_id
		LEFT JOIN dvr_devices d ON d.id = c.dvr_device_id
		ORDER BY c.sort_order, c.id`

	rows, err := db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var cameras []Camera
	for rows.Next() {
		var dbID int64
		var slug, name, rtspURL, username, password, sourceType, dvrName, dvrIP, dvrUser, dvrPass, sectionName string
		var enabled, autostart bool
		var dvrDeviceID, dvrChannel, sectionID, motionPostSeconds sql.NullInt64
		var recordingMode, scheduleTimezone string
		var sortOrder int
		if err := rows.Scan(&dbID, &slug, &name, &rtspURL, &username, &password, &enabled, &autostart,
			&sourceType, &dvrDeviceID, &dvrChannel, &dvrName, &dvrIP, &dvrUser, &dvrPass,
			&recordingMode, &motionPostSeconds, &scheduleTimezone,
			&sectionID, &sectionName, &sortOrder); err != nil {
			return nil, err
		}

		ip := ""
		mainURL, subURL := rtspURL, rtspURL
		dvrChannelNumber := 0
		if sourceType == "dvr" {
			if !dvrDeviceID.Valid || !dvrChannel.Valid || dvrIP == "" {
				return nil, fmt.Errorf("invalid DVR channel configuration for camera %s", slug)
			}
			dvrChannelNumber = int(dvrChannel.Int64)
			ip = dvrIP
			mainURL = buildRTSPURL(fmt.Sprintf("rtsp://%s:554/Streaming/Channels/%d", dvrIP, dvrChannelNumber*100+1), dvrUser, dvrPass)
			subURL = buildRTSPURL(fmt.Sprintf("rtsp://%s:554/Streaming/Channels/%d", dvrIP, dvrChannelNumber*100+2), dvrUser, dvrPass)
		} else {
			u, err := url.Parse(rtspURL)
			if err != nil || u.Hostname() == "" {
				return nil, fmt.Errorf("invalid RTSP URL for camera %s", slug)
			}
			u.User = nil
			ip = u.Hostname()
			mainURL = buildRTSPURL("rtsp://"+u.Host+"/Streaming/Channels/101", username, password)
			subURL = buildRTSPURL("rtsp://"+u.Host+"/Streaming/Channels/102", username, password)
		}

		cameras = append(cameras, Camera{
			DBID: dbID, ID: slug, Name: name, IP: ip, Username: username, Password: password,
			RTSP: mainURL, SubRTSP: subURL, Enabled: enabled, Autostart: autostart,
			SourceType: sourceType, DVRDeviceID: dvrDeviceID, DVRChannel: dvrChannelNumber, DVRName: dvrName,
			RecordingMode: RecordingMode(recordingMode), MotionPostSeconds: motionPostSeconds,
			ScheduleTimezone: scheduleTimezone,
			SectionID: sectionID, SectionName: sectionName, SortOrder: sortOrder,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	cameraByDBID := make(map[int64]int, len(cameras))
	for i := range cameras {
		cameraByDBID[cameras[i].DBID] = i
	}
	intervalRows, err := db.Query(`SELECT camera_id, weekday,
		TIME_FORMAT(start_time, '%H:%i'), TIME_FORMAT(end_time, '%H:%i')
		FROM camera_recording_intervals
		ORDER BY camera_id, weekday, start_time`)
	if err != nil {
		return nil, err
	}
	for intervalRows.Next() {
		var cameraID int64
		var interval RecordingInterval
		if err := intervalRows.Scan(&cameraID, &interval.Weekday, &interval.StartTime, &interval.EndTime); err != nil {
			intervalRows.Close()
			return nil, err
		}
		if index, ok := cameraByDBID[cameraID]; ok {
			cameras[index].RecordingIntervals = append(cameras[index].RecordingIntervals, interval)
		}
	}
	if err := intervalRows.Err(); err != nil {
		intervalRows.Close()
		return nil, err
	}
	if err := intervalRows.Close(); err != nil {
		return nil, err
	}

	log.Printf("loaded %d cameras from MariaDB", len(cameras))
	return cameras, nil
}

func buildRTSPURL(raw, username, password string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if username != "" {
		u.User = url.UserPassword(username, password)
	}
	return u.String()
}

func (s *Server) findCamera(id string) (Camera, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, c := range s.cameras {
		if c.ID == id {
			return c, true
		}
	}
	return Camera{}, false
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	status := "ok"
	if err := s.db.Ping(); err != nil {
		status = "database_error"
	}
	jsonResponse(w, map[string]any{
		"status": status,
		"time":   time.Now().UTC(),
	})
}

type cameraPayload struct {
	IP        string `json:"ip"`
	Username  string `json:"username"`
	Password  string `json:"password"`
	Enabled   *bool  `json:"enabled"`
	Autostart *bool  `json:"autostart"`
	SectionID *int64 `json:"section_id"`
	SortOrder *int   `json:"sort_order"`
}

type dvrPayload struct {
	Name      string `json:"name"`
	IP        string `json:"ip"`
	Username  string `json:"username"`
	Password  string `json:"password"`
	Enabled   *bool  `json:"enabled"`
	Autostart *bool  `json:"autostart"`
	SectionID *int64 `json:"section_id"`
	SortOrder *int   `json:"sort_order"`
	Channels  *int   `json:"channels"`
}

type sectionPayload struct {
	Name      string `json:"name"`
	SortOrder *int   `json:"sort_order"`
}

func (s *Server) listSections(w http.ResponseWriter, r *http.Request) {
	user, ok := s.requireAuth(w, r)
	if !ok {
		return
	}

	query := "SELECT s.id, s.name, s.sort_order FROM sections s WHERE s.is_active=1"
	args := []any{}
	if !user.Admin {
		query += " AND (EXISTS (SELECT 1 FROM user_sections us WHERE us.user_id=? AND us.section_id=s.id AND us.can_view=1) OR EXISTS (SELECT 1 FROM user_cameras uc JOIN cameras c ON c.id=uc.camera_id WHERE uc.user_id=? AND uc.can_view=1 AND c.section_id=s.id AND c.enabled=1))"
		args = []any{user.ID, user.ID}
	}
	query += " ORDER BY s.sort_order, s.id"

	rows, err := s.db.Query(query, args...)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	type item struct {
		ID        int64  `json:"id"`
		Name      string `json:"name"`
		SortOrder int    `json:"sort_order"`
	}
	out := make([]item, 0)
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.ID, &it.Name, &it.SortOrder); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	jsonResponse(w, out)
}

func (s *Server) sectionsAPI(w http.ResponseWriter, r *http.Request) {
	user, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet && !user.Admin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.listSections(w, r)
	case http.MethodPost:
		s.createSection(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) createSection(w http.ResponseWriter, r *http.Request) {
	user, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !user.Admin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var p sectionPayload
	if err := decodeJSON(r, &p); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" {
		http.Error(w, "name is required", http.StatusBadRequest)
		return
	}
	sortOrder := 0
	if p.SortOrder != nil {
		sortOrder = *p.SortOrder
	}
	if _, err := s.db.Exec("INSERT INTO sections (name, sort_order, is_active) VALUES (?, ?, 1)", p.Name, sortOrder); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	jsonResponse(w, map[string]any{"status": "ok"})
}

func (s *Server) sectionAction(w http.ResponseWriter, r *http.Request) {
	user, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !user.Admin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	idText := strings.TrimPrefix(r.URL.Path, "/api/sections/")
	if idText == "" || strings.Contains(idText, "/") {
		http.Error(w, "invalid section id", http.StatusBadRequest)
		return
	}
	var id int64
	if _, err := fmt.Sscanf(idText, "%d", &id); err != nil || id <= 0 {
		http.Error(w, "invalid section id", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPut:
		var p sectionPayload
		if err := decodeJSON(r, &p); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		p.Name = strings.TrimSpace(p.Name)
		if p.Name == "" {
			http.Error(w, "name is required", http.StatusBadRequest)
			return
		}
		sortOrder := 0
		if p.SortOrder != nil {
			sortOrder = *p.SortOrder
		}
		res, err := s.db.Exec("UPDATE sections SET name=?, sort_order=? WHERE id=? AND is_active=1", p.Name, sortOrder, id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			http.Error(w, "section not found", http.StatusNotFound)
			return
		}
		jsonResponse(w, map[string]any{"status": "ok"})
	case http.MethodDelete:
		res, err := s.db.Exec("DELETE FROM sections WHERE id=? AND is_active=1", id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			http.Error(w, "section not found", http.StatusNotFound)
			return
		}
		jsonResponse(w, map[string]any{"status": "ok"})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) dvrsAPI(w http.ResponseWriter, r *http.Request) {
	user, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !user.Admin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.listDVRs(w, r)
	case http.MethodPost:
		s.createDVR(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) listDVRs(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.Query(`SELECT d.id,d.name,d.ip,COALESCE(d.username,''),d.enabled,d.sort_order,d.section_id,COALESCE(s.name,''),d.channel_count
		FROM dvr_devices d
		LEFT JOIN sections s ON s.id=d.section_id
		ORDER BY d.sort_order,d.id`)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer rows.Close()
	type item struct {
		ID          int64  `json:"id"`
		Name        string `json:"name"`
		IP          string `json:"ip"`
		Username    string `json:"username"`
		Enabled     bool   `json:"enabled"`
		SortOrder   int    `json:"sort_order"`
		SectionID   *int64 `json:"section_id,omitempty"`
		SectionName string `json:"section_name,omitempty"`
		Channels    int    `json:"channels"`
	}
	out := make([]item, 0)
	for rows.Next() {
		var it item
		var sid sql.NullInt64
		if err := rows.Scan(&it.ID, &it.Name, &it.IP, &it.Username, &it.Enabled, &it.SortOrder, &sid, &it.SectionName, &it.Channels); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if sid.Valid {
			v := sid.Int64
			it.SectionID = &v
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	jsonResponse(w, out)
}

func (s *Server) createDVR(w http.ResponseWriter, r *http.Request) {
	var p dvrPayload
	if err := decodeJSON(r, &p); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	p.Name = strings.TrimSpace(p.Name)
	p.IP = strings.TrimSpace(p.IP)
	p.Username = strings.TrimSpace(p.Username)
	if p.Name == "" {
		http.Error(w, "name is required", 400)
		return
	}
	if net.ParseIP(p.IP) == nil || p.Username == "" || p.Password == "" {
		http.Error(w, "ip, username and password are required", 400)
		return
	}
	channels := 16
	if p.Channels != nil && *p.Channels > 0 {
		channels = *p.Channels
	}
	if channels > 32 {
		channels = 32
	}
	enabled, autostart, sortOrder := payloadDefaults(cameraPayload{Enabled: p.Enabled, Autostart: p.Autostart, SortOrder: p.SortOrder})
	var sectionID any
	if p.SectionID != nil && *p.SectionID > 0 {
		sectionID = *p.SectionID
	}

	tx, err := s.db.Begin()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer tx.Rollback()
	res, err := tx.Exec("INSERT INTO dvr_devices (section_id,name,ip,username,password,enabled,sort_order,channel_count) VALUES (?,?,?,?,?,?,?,?)", sectionID, p.Name, p.IP, p.Username, p.Password, enabled, sortOrder, channels)
	if err != nil {
		http.Error(w, err.Error(), 409)
		return
	}
	dvrID, err := res.LastInsertId()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	for ch := 1; ch <= channels; ch++ {
		slug := fmt.Sprintf("dvr-%d-ch-%02d", dvrID, ch)
		camName := fmt.Sprintf("%s / CH%02d", p.Name, ch)
		mainRTSP := fmt.Sprintf("rtsp://%s:554/Streaming/Channels/%d", p.IP, ch*100+1)
		if _, err := tx.Exec("INSERT INTO cameras (section_id,slug,name,rtsp_url,enabled,autostart,sort_order,source_type,dvr_device_id,dvr_channel) VALUES (?,?,?,?,?,?,?,?,?,?)", sectionID, slug, camName, mainRTSP, enabled, autostart, sortOrder+ch-1, "dvr", dvrID, ch); err != nil {
			http.Error(w, err.Error(), 409)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if err := s.reloadCameras(); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if enabled && autostart {
		for ch := 1; ch <= channels; ch++ {
			slug := fmt.Sprintf("dvr-%d-ch-%02d", dvrID, ch)
			if cam, ok := s.findCamera(slug); ok {
				if err := s.start(cam); err != nil {
					log.Printf("DVR channel %s autostart failed: %v", slug, err)
				}
			}
		}
	}
	jsonResponse(w, map[string]any{"status": "ok", "id": dvrID, "channels": channels})
}

func (s *Server) dvrAction(w http.ResponseWriter, r *http.Request) {
	user, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !user.Admin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/dvrs/")
	if strings.HasSuffix(path, "/channels") {
		idText := strings.TrimSuffix(path, "/channels")
		var id int64
		if _, err := fmt.Sscanf(idText, "%d", &id); err != nil || id <= 0 {
			http.Error(w, "invalid dvr id", 400)
			return
		}
		switch r.Method {
		case http.MethodGet:
			rows, err := s.db.Query("SELECT id, dvr_channel, name, enabled, sort_order FROM cameras WHERE dvr_device_id=? AND source_type='dvr' ORDER BY dvr_channel,id", id)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			defer rows.Close()
			type channelItem struct {
				ID        int64  `json:"id"`
				Channel   int    `json:"channel"`
				Name      string `json:"name"`
				Enabled   bool   `json:"enabled"`
				SortOrder int    `json:"sort_order"`
			}
			out := make([]channelItem, 0)
			for rows.Next() {
				var it channelItem
				if err := rows.Scan(&it.ID, &it.Channel, &it.Name, &it.Enabled, &it.SortOrder); err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				out = append(out, it)
			}
			if err := rows.Err(); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			jsonResponse(w, out)
			return
		case http.MethodPut:
			var p struct {
				Channel int  `json:"channel"`
				Enabled bool `json:"enabled"`
			}
			if err := decodeJSON(r, &p); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			res, err := s.db.Exec("UPDATE cameras SET enabled=? WHERE dvr_device_id=? AND source_type='dvr' AND dvr_channel=?", p.Enabled, id, p.Channel)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			if n, _ := res.RowsAffected(); n == 0 {
				http.Error(w, "channel not found", 404)
				return
			}
			var slug string
			if err := s.db.QueryRow("SELECT slug FROM cameras WHERE dvr_device_id=? AND source_type='dvr' AND dvr_channel=?", id, p.Channel).Scan(&slug); err == nil {
				if !p.Enabled {
					s.stop(slug)
				} else {
					var autostart bool
					if err := s.db.QueryRow("SELECT autostart FROM cameras WHERE slug=?", slug).Scan(&autostart); err == nil && autostart {
						if cam, ok := s.findCamera(slug); ok {
							if err := s.start(cam); err != nil {
								log.Printf("DVR channel %s start failed: %v", slug, err)
							}
						}
					}
				}
			}
			jsonResponse(w, map[string]any{"status": "ok", "channel": p.Channel, "enabled": p.Enabled, "camera_id": slug})
			return
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
	}
	idText := path
	if idText == "" || strings.Contains(idText, "/") {
		http.Error(w, "invalid dvr id", 400)
		return
	}
	var id int64
	if _, err := fmt.Sscanf(idText, "%d", &id); err != nil || id <= 0 {
		http.Error(w, "invalid dvr id", 400)
		return
	}
	switch r.Method {
	case http.MethodPut:
		var p dvrPayload
		if err := decodeJSON(r, &p); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		p.Name = strings.TrimSpace(p.Name)
		p.IP = strings.TrimSpace(p.IP)
		p.Username = strings.TrimSpace(p.Username)
		if p.Name == "" || net.ParseIP(p.IP) == nil || p.Username == "" {
			http.Error(w, "name, ip and username are required", 400)
			return
		}
		enabled, autostart, sortOrder := payloadDefaults(cameraPayload{Enabled: p.Enabled, Autostart: p.Autostart, SortOrder: p.SortOrder})
		channels := 16
		if p.Channels != nil && *p.Channels > 0 {
			channels = *p.Channels
		}
		if channels > 32 {
			channels = 32
		}
		var sectionID any
		if p.SectionID != nil && *p.SectionID > 0 {
			sectionID = *p.SectionID
		}
		res, err := s.db.Exec("UPDATE dvr_devices SET section_id=?,name=?,ip=?,username=?,password=CASE WHEN ?<>'' THEN ? ELSE password END,enabled=?,sort_order=?,channel_count=? WHERE id=?", sectionID, p.Name, p.IP, p.Username, p.Password, p.Password, enabled, sortOrder, channels, id)
		if err != nil {
			http.Error(w, err.Error(), 409)
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			http.Error(w, "DVR not found", 404)
			return
		}
		_, _ = s.db.Exec("UPDATE cameras SET section_id=?,name=CONCAT(?, ' / CH', LPAD(dvr_channel,2,'0')),autostart=? WHERE dvr_device_id=? AND source_type='dvr'", sectionID, p.Name, autostart, id)
		_, _ = s.db.Exec("UPDATE cameras SET enabled=0 WHERE dvr_device_id=? AND source_type='dvr' AND dvr_channel>?", id, channels)
		var dvrIP, dvrUser, dvrPass string
		if err := s.db.QueryRow("SELECT ip,COALESCE(username,''),COALESCE(password,'') FROM dvr_devices WHERE id=?", id).Scan(&dvrIP, &dvrUser, &dvrPass); err == nil && dvrIP != "" {
			for ch := 1; ch <= channels; ch++ {
				var n int
				if err := s.db.QueryRow("SELECT COUNT(*) FROM cameras WHERE dvr_device_id=? AND source_type='dvr' AND dvr_channel=?", id, ch).Scan(&n); err != nil || n > 0 {
					continue
				}
				slug := fmt.Sprintf("dvr-%d-ch-%02d", id, ch)
				camName := fmt.Sprintf("%s / CH%02d", p.Name, ch)
				mainRTSP := fmt.Sprintf("rtsp://%s:554/Streaming/Channels/%d", dvrIP, ch*100+1)
				if _, err := s.db.Exec("INSERT INTO cameras (section_id,slug,name,rtsp_url,enabled,autostart,sort_order,source_type,dvr_device_id,dvr_channel) VALUES (?,?,?,?,?,?,?,?,?,?)", sectionID, slug, camName, mainRTSP, enabled, autostart, sortOrder+ch-1, "dvr", id, ch); err != nil {
					http.Error(w, err.Error(), 409)
					return
				}
			}
		}
		if err := s.stopDVRChannels(id); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if err := s.reloadCameras(); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if enabled && autostart {
			rows, err := s.db.Query("SELECT slug FROM cameras WHERE dvr_device_id=? AND source_type='dvr'", id)
			if err == nil {
				defer rows.Close()
				for rows.Next() {
					var slug string
					if rows.Scan(&slug) == nil {
						if cam, ok := s.findCamera(slug); ok {
							if err := s.start(cam); err != nil {
								log.Printf("DVR channel %s start failed: %v", slug, err)
							}
						}
					}
				}
			}
		}
		jsonResponse(w, map[string]any{"status": "ok"})
	case http.MethodDelete:
		if err := s.stopDVRChannels(id); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		res, err := s.db.Exec("DELETE FROM dvr_devices WHERE id=?", id)
		if err != nil {
			http.Error(w, err.Error(), 409)
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			http.Error(w, "DVR not found", 404)
			return
		}
		if err := s.reloadCameras(); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		jsonResponse(w, map[string]any{"status": "ok"})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) stopDVRChannels(dvrID int64) error {
	rows, err := s.db.Query("SELECT slug FROM cameras WHERE dvr_device_id=? AND source_type='dvr'", dvrID)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rErr := rows.Err()
	rows.Close()
	if rErr != nil {
		return rErr
	}
	for _, id := range ids {
		s.stop(id)
	}
	return nil
}

func (s *Server) camerasAPI(w http.ResponseWriter, r *http.Request) {
	user, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet && !user.Admin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.listCameras(w, r)
	case http.MethodPost:
		s.createCamera(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) createCamera(w http.ResponseWriter, r *http.Request) {
	user, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !user.Admin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var p cameraPayload
	if err := decodeJSON(r, &p); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	p.IP = strings.TrimSpace(p.IP)
	p.Username = strings.TrimSpace(p.Username)
	if net.ParseIP(p.IP) == nil || p.Username == "" || p.Password == "" {
		http.Error(w, "ip, username and password are required", http.StatusBadRequest)
		return
	}

	enabled, autostart, sortOrder := payloadDefaults(p)
	var sectionID any
	if p.SectionID != nil && *p.SectionID > 0 {
		sectionID = *p.SectionID
	}
	slug := strings.ReplaceAll(p.IP, ".", "-")
	name := "Камера " + p.IP
	rtspURL := "rtsp://" + p.IP + ":554/Streaming/Channels/101"

	if _, err := s.db.Exec(
		"INSERT INTO cameras (section_id, slug, name, rtsp_url, rtsp_username, rtsp_password, enabled, autostart, sort_order) VALUES (?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?)",
		sectionID, slug, name, rtspURL, p.Username, p.Password, enabled, autostart, sortOrder,
	); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err := s.reloadCameras(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if enabled && autostart {
		if camera, ok := s.findCamera(slug); ok {
			if err := s.start(camera); err != nil {
				log.Printf("camera %s autostart after creation failed: %v", slug, err)
				jsonResponseStatus(w, http.StatusAccepted, map[string]any{"status": "ok", "autostart": false, "start_error": err.Error()})
				return
			}
		}
	}
	jsonResponse(w, map[string]any{"status": "ok", "autostart": enabled && autostart})
}

func (s *Server) cameraDetails(w http.ResponseWriter, id string) {
	var rtspURL, username string
	err := s.db.QueryRow("SELECT rtsp_url, COALESCE(rtsp_username, '') FROM cameras WHERE slug=?", id).Scan(&rtspURL, &username)
	if err == sql.ErrNoRows {
		http.Error(w, "camera not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	u, err := url.Parse(rtspURL)
	if err != nil || u.Hostname() == "" {
		http.Error(w, "invalid camera RTSP URL", http.StatusInternalServerError)
		return
	}
	jsonResponse(w, map[string]any{"id": id, "ip": u.Hostname(), "username": username})
}

func (s *Server) updateCamera(w http.ResponseWriter, r *http.Request, id string) {
	var p cameraPayload
	if err := decodeJSON(r, &p); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	p.IP = strings.TrimSpace(p.IP)
	p.Username = strings.TrimSpace(p.Username)
	if net.ParseIP(p.IP) == nil || p.Username == "" {
		http.Error(w, "ip and username are required", http.StatusBadRequest)
		return
	}
	if _, ok := s.findCamera(id); !ok {
		http.Error(w, "camera not found", http.StatusNotFound)
		return
	}

	enabled, autostart, sortOrder := payloadDefaults(p)
	var sectionID any
	if p.SectionID != nil && *p.SectionID > 0 {
		sectionID = *p.SectionID
	}
	rtspURL := "rtsp://" + p.IP + ":554/Streaming/Channels/101"
	name := "Камера " + p.IP

	if _, err := s.db.Exec(
		"UPDATE cameras SET section_id=?, name=?, rtsp_url=?, rtsp_username=NULLIF(?, ''), rtsp_password=CASE WHEN ? <> '' THEN ? ELSE rtsp_password END, enabled=?, autostart=?, sort_order=? WHERE slug=?",
		sectionID, name, rtspURL, p.Username, p.Password, p.Password, enabled, autostart, sortOrder, id,
	); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}

	s.stop(id)
	if err := s.reloadCameras(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	jsonResponse(w, map[string]any{"status": "ok"})
}

func (s *Server) deleteCamera(w http.ResponseWriter, id string) {
	if _, ok := s.findCamera(id); !ok {
		http.Error(w, "camera not found", http.StatusNotFound)
		return
	}
	s.stop(id)
	if _, err := s.db.Exec("DELETE FROM cameras WHERE slug=?", id); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err := s.reloadCameras(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	jsonResponse(w, map[string]any{"status": "ok"})
}

func (s *Server) reloadCameras() error {
	cameras, err := loadCameras(s.db)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.cameras = cameras
	s.mu.Unlock()
	go s.syncBackgroundCameras(cameras)
	return nil
}

func (s *Server) listCameras(w http.ResponseWriter, r *http.Request) {
	user, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	type item struct {
		DBID          int64  `json:"db_id"`
		ID            string `json:"id"`
		Name          string `json:"name"`
		Enabled       bool   `json:"enabled"`
		Autostart     bool   `json:"autostart"`
		Running       bool   `json:"running"`
		Recording     bool   `json:"recording"`
		Started       string `json:"started,omitempty"`
		RecordingFile string `json:"recording_file,omitempty"`
		StreamOK      bool   `json:"stream_ok"`
		StreamError   string `json:"stream_error,omitempty"`
		LastFrame     string `json:"last_frame,omitempty"`
		SectionID     *int64 `json:"section_id,omitempty"`
		SectionName   string `json:"section_name,omitempty"`
		SortOrder     int    `json:"sort_order"`
		MainStream    string `json:"main_stream"`
		SubStream     string `json:"sub_stream"`
		SourceType    string `json:"source_type"`
		DVRName       string `json:"dvr_name,omitempty"`
		DVRChannel    int    `json:"dvr_channel,omitempty"`
	}
	showAll := r.URL.Query().Get("all") == "1" && user.Admin
	s.mu.RLock()
	out := make([]item, 0, len(s.cameras))
	for _, c := range s.cameras {
		if !s.userCanViewCamera(user, c.ID) {
			continue
		}
		if !showAll && !c.Enabled {
			continue
		}
		rt := s.runtimes[c.ID]
		recording := s.recordingRuntimes[c.ID]
		it := item{
			DBID: c.DBID, ID: c.ID, Name: c.Name, Enabled: c.Enabled, Autostart: c.Autostart,
			Running: rt != nil, SectionName: c.SectionName, SortOrder: c.SortOrder,
			MainStream: c.ID + "_main", SubStream: c.ID + "_sub", SourceType: c.SourceType, DVRName: c.DVRName, DVRChannel: c.DVRChannel,
		}
		if c.SectionID.Valid {
			v := c.SectionID.Int64
			it.SectionID = &v
		}
		if rt != nil {
			it.Started = rt.Started.Format(time.RFC3339)
			it.StreamOK = rt.StreamOK
			it.StreamError = rt.StreamError
			if !rt.LastFrame.IsZero() {
				it.LastFrame = rt.LastFrame.Format(time.RFC3339)
			}
		}
		if recording != nil {
			it.Recording = recording.Recording
			it.RecordingFile = recording.RecordingFile
		}
		out = append(out, it)
	}
	s.mu.RUnlock()
	jsonResponse(w, out)
}

type scanResult struct {
	IP     string `json:"ip"`
	RTSP   bool   `json:"rtsp"`
	HTTP   bool   `json:"http"`
	HTTPS  bool   `json:"https"`
	Server string `json:"server,omitempty"`
}

func (s *Server) scanAPI(w http.ResponseWriter, r *http.Request) {
	user, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !user.Admin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	cidr := strings.TrimSpace(r.URL.Query().Get("cidr"))
	if cidr == "" {
		cidr = "10.120.10.0/24"
	}
	ip, network, err := net.ParseCIDR(cidr)
	ones, bits := 0, 0
	if network != nil {
		ones, bits = network.Mask.Size()
	}
	if err != nil || ip.To4() == nil || ones != 24 || bits != 32 {
		http.Error(w, "cidr must be an IPv4 /24 network", http.StatusBadRequest)
		return
	}
	if !isPrivateIPv4(ip) {
		http.Error(w, "only private IPv4 networks are allowed", http.StatusBadRequest)
		return
	}

	results := make([]scanResult, 0, 32)
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 32)

	for host := network.IP.Mask(network.Mask); network.Contains(host); incIPv4(host) {
		if host.Equal(network.IP.Mask(network.Mask)) || host[3] == 255 {
			continue
		}
		h := append(net.IP(nil), host...)
		wg.Add(1)
		go func(ip string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r := scanHost(ip)
			if r.RTSP || r.HTTP || r.HTTPS {
				mu.Lock()
				results = append(results, r)
				mu.Unlock()
			}
		}(h.String())
	}
	wg.Wait()
	slices.SortFunc(results, func(a, b scanResult) int { return strings.Compare(a.IP, b.IP) })
	jsonResponse(w, results)
}

func isPrivateIPv4(ip net.IP) bool {
	v := ip.To4()
	if v == nil {
		return false
	}
	return v[0] == 10 || (v[0] == 172 && v[1] >= 16 && v[1] <= 31) || (v[0] == 192 && v[1] == 168)
}

func incIPv4(ip net.IP) {
	for i := len(ip) - 1; i >= 0; i-- {
		ip[i]++
		if ip[i] != 0 {
			break
		}
	}
}

func scanHost(ip string) scanResult {
	r := scanResult{IP: ip}
	r.RTSP = tcpOpen(ip, 554)
	r.HTTP = tcpOpen(ip, 80)
	r.HTTPS = tcpOpen(ip, 443)
	if r.HTTP {
		client := &http.Client{Timeout: 800 * time.Millisecond}
		if resp, err := client.Get("http://" + ip + "/"); err == nil {
			r.Server = resp.Header.Get("Server")
			resp.Body.Close()
		}
	}
	return r
}

func tcpOpen(ip string, port int) bool {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(ip, strconv.Itoa(port)), 350*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func (s *Server) cameraAction(w http.ResponseWriter, r *http.Request) {
	user, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/cameras/"), "/")
	if len(parts) != 2 || parts[0] == "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	id, action := parts[0], parts[1]

	if action == "snapshot" && r.Method == http.MethodGet {
		if !s.userCanViewCamera(user, id) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		s.cameraSnapshot(w, r, id)
		return
	}

	if action == "webrtc" && r.Method == http.MethodPost {
		if !s.userCanViewCamera(user, id) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		s.cameraWebRTC(w, r, id)
		return
	}
	if action == "archive" && r.Method == http.MethodGet {
		if !s.userCanViewCamera(user, id) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		s.cameraArchive(w, r, id)
		return
	}
	if action == "details" && r.Method == http.MethodGet {
		if !user.Admin {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		s.cameraDetails(w, id)
		return
	}
	if action == "update" && r.Method == http.MethodPut {
		if !user.Admin {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		s.updateCamera(w, r, id)
		return
	}
	if action == "delete" && r.Method == http.MethodDelete {
		if !user.Admin {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		s.deleteCamera(w, id)
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	camera, ok := s.findCamera(id)
	if !ok {
		http.Error(w, "camera not found", http.StatusNotFound)
		return
	}
	switch action {
	case "start":
		if !user.Admin && !user.CanControl {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if !s.userCanViewCamera(user, camera.ID) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if !camera.Enabled {
			http.Error(w, "camera disabled", http.StatusConflict)
			return
		}
		if err := s.start(camera); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	case "stop":
		if !user.Admin && !user.CanControl {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if !s.userCanViewCamera(user, camera.ID) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		s.stop(id)
	default:
		http.Error(w, "unknown action", http.StatusNotFound)
		return
	}
	jsonResponse(w, map[string]any{"status": "ok"})
}

func (s *Server) cameraSnapshot(w http.ResponseWriter, r *http.Request, id string) {
	camera, ok := s.findCamera(id)
	if !ok {
		http.Error(w, "camera not found", http.StatusNotFound)
		return
	}

	// Hikvision can provide a JPEG snapshot directly over HTTP. This avoids
	// requiring go2rtc/FFmpeg to decode the substream just for the monitor.
	u := "http://" + camera.IP + "/ISAPI/Streaming/channels/102/picture"
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, u, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if camera.Username != "" {
		req.SetBasicAuth(camera.Username, camera.Password)
	}

	client := &http.Client{
		Transport: dac.NewDigestTransport(camera.Username, camera.Password, http.DefaultTransport),
		Timeout:   15 * time.Second,
	}
	resp, err := client.Do(req)
	if err != nil {
		message := "Не удалось подключиться к камере."
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
			message = "Таймаут подключения к камере."
		}
		s.setStreamError(id, message)
		http.Error(w, message, http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		message := "Ошибка авторизации камеры: проверьте логин и пароль."
		s.setStreamError(id, message)
		http.Error(w, message, http.StatusBadGateway)
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		message := fmt.Sprintf("Камера вернула HTTP %d.", resp.StatusCode)
		s.setStreamError(id, message)
		http.Error(w, message, http.StatusBadGateway)
		return
	}

	contentType := resp.Header.Get("Content-Type")
	mediaType, _, _ := mime.ParseMediaType(contentType)
	if mediaType != "" && mediaType != "image/jpeg" {
		message := "Камера вернула не JPEG-снимок."
		s.setStreamError(id, message)
		http.Error(w, message, http.StatusBadGateway)
		return
	}

	s.setStreamOK(id)
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = io.Copy(w, resp.Body)
}

func (s *Server) setStreamOK(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rt, ok := s.runtimes[id]; ok {
		rt.StreamOK = true
		rt.StreamError = ""
		rt.LastFrame = time.Now()
	}
}

func (s *Server) setStreamError(id, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rt, ok := s.runtimes[id]; ok {
		rt.StreamOK = false
		rt.StreamError = message
	}
}

func (s *Server) probeSnapshot(id string) {
	camera, ok := s.findCamera(id)
	if !ok {
		s.setStreamError(id, "Камера не найдена.")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	u := "http://" + camera.IP + "/ISAPI/Streaming/channels/102/picture"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		s.setStreamError(id, "Не удалось подготовить запрос к камере.")
		return
	}
	if camera.Username != "" {
		req.SetBasicAuth(camera.Username, camera.Password)
	}

	client := &http.Client{
		Transport: dac.NewDigestTransport(camera.Username, camera.Password, http.DefaultTransport),
		Timeout:   6 * time.Second,
	}
	resp, err := client.Do(req)
	if err != nil {
		s.setStreamError(id, "Не удалось подключиться к камере.")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		s.setStreamError(id, "Ошибка авторизации камеры: проверьте логин и пароль.")
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		s.setStreamError(id, fmt.Sprintf("Камера вернула HTTP %d.", resp.StatusCode))
		return
	}

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mediaType != "" && mediaType != "image/jpeg" {
		s.setStreamError(id, "Камера вернула не JPEG-снимок.")
		return
	}

	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	s.setStreamOK(id)
}

func (s *Server) start(camera Camera) error {
	s.mu.Lock()
	if _, ok := s.runtimes[camera.ID]; ok {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	// Keep the original MAIN source for recording and expose a separate H264 source
	// only for browsers that cannot decode the camera's H265 stream over WebRTC.
	if err := s.ensureGo2RTCStream(camera.ID+"_main", camera.RTSP); err != nil {
		return fmt.Errorf("go2rtc main stream: %w", err)
	}
	mainH264 := "ffmpeg:" + camera.RTSP + "#video=h264#audio=opus"
	if err := s.ensureGo2RTCStream(camera.ID+"_main_h264", mainH264); err != nil {
		return fmt.Errorf("go2rtc main H264 stream: %w", err)
	}
	if err := s.ensureGo2RTCStream(camera.ID+"_sub", camera.SubRTSP); err != nil {
		return fmt.Errorf("go2rtc sub stream: %w", err)
	}

	_, cancel := context.WithCancel(context.Background())
	rt := &cameraRuntime{Cancel: cancel, Started: time.Now()}

	s.mu.Lock()
	if existing, ok := s.runtimes[camera.ID]; ok {
		s.mu.Unlock()
		cancel()
		_ = existing
		return nil
	}
	s.runtimes[camera.ID] = rt
	s.mu.Unlock()

	if camera.SourceType == "dvr" {
		s.mu.Lock()
		if current := s.runtimes[camera.ID]; current != nil {
			current.StreamOK = true
		}
		s.mu.Unlock()
	} else {
		s.probeSnapshot(camera.ID)
	}
	log.Printf("camera %s started via go2rtc: main=%s sub=%s source=%s", camera.ID, camera.ID+"_main", camera.ID+"_sub", camera.SourceType)
	return nil
}

func (s *Server) stop(id string) {
	s.mu.Lock()
	rt, ok := s.runtimes[id]
	if !ok {
		s.mu.Unlock()
		return
	}
	delete(s.runtimes, id)
	if rt.StopTimer != nil {
		rt.StopTimer.Stop()
	}
	rt.Cancel()
	s.mu.Unlock()
	log.Printf("camera %s stopped", id)
}

func (s *Server) ensureGo2RTCStream(name, source string) error {
	u, err := url.Parse(s.cfg.Go2RTC + "/api/streams")
	if err != nil {
		return err
	}
	q := u.Query()
	q.Set("name", name)
	q.Set("src", source)
	u.RawQuery = q.Encode()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Existing streams must be updated with PATCH. PUT creates a stream but
	// does not reliably replace an already registered source in the running go2rtc.
	patchReq, err := http.NewRequestWithContext(ctx, http.MethodPatch, u.String(), nil)
	if err != nil {
		return err
	}
	resp, err := s.http.Do(patchReq)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		resp.Body.Close()
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body.Close()

	// First creation: PATCH may return 404 when the stream does not exist yet.
	if resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("PATCH HTTP %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, u.String(), nil)
	if err != nil {
		return err
	}
	resp, err = s.http.Do(putReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("PUT HTTP %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

type hikEvent struct {
	EventType  string `xml:"eventType"`
	EventState string `xml:"eventState"`
	ChannelID  string `xml:"channelID"`
}

func (s *Server) motionLoop(ctx context.Context, camera Camera) {
	for {
		err := s.readMotionStream(ctx, camera)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("camera %s motion stream: %v", camera.ID, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

func (s *Server) readMotionStream(ctx context.Context, camera Camera) error {
	eventURL := "http://" + camera.IP + "/ISAPI/Event/notification/alertStream"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, eventURL, nil)
	if err != nil {
		return err
	}
	client := &http.Client{
		Transport: dac.NewDigestTransport(camera.Username, camera.Password, http.DefaultTransport),
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("HTTP %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	if mediaType, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err == nil && strings.HasPrefix(mediaType, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			return fmt.Errorf("multipart response has no boundary")
		}
		reader := multipart.NewReader(resp.Body, boundary)
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			data, err := io.ReadAll(part)
			part.Close()
			if err != nil {
				return err
			}
			s.handleMotionXML(camera.ID, data)
		}
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	s.handleMotionXML(camera.ID, data)
	return nil
}

func (s *Server) handleMotionXML(id string, data []byte) {
	start := strings.Index(string(data), "<EventNotificationAlert")
	end := strings.LastIndex(string(data), "</EventNotificationAlert>")
	if start < 0 || end < 0 {
		return
	}
	data = data[start : end+len("</EventNotificationAlert>")]

	var event hikEvent
	if err := xml.Unmarshal(data, &event); err != nil {
		return
	}
	if event.EventType != "VMD" {
		return
	}
	switch strings.ToLower(event.EventState) {
	case "active":
		s.motionActive(id)
	case "inactive":
		s.motionInactive(id)
	}
}

func (s *Server) motionActive(id string) {
	s.mu.Lock()
	motion := s.motionRuntimes[id]
	if motion == nil {
		motion = &motionRuntime{}
		s.motionRuntimes[id] = motion
	}

	if motion.StopTimer != nil {
		motion.StopTimer.Stop()
		motion.StopTimer = nil
	}

	motion.Active = true
	motion.MotionUntil = time.Now()
	s.mu.Unlock()
}

func (s *Server) motionInactive(id string) {
	camera, cameraOK := s.findCamera(id)
	delaySeconds := s.cfg.MotionPostSeconds
	if cameraOK && camera.MotionPostSeconds.Valid {
		delaySeconds = int(camera.MotionPostSeconds.Int64)
	}
	if delaySeconds < 0 {
		delaySeconds = 0
	}

	s.mu.Lock()
	motion := s.motionRuntimes[id]
	if motion == nil {
		motion = &motionRuntime{}
		s.motionRuntimes[id] = motion
	}

	motion.Active = false
	motion.MotionUntil = time.Now().Add(time.Duration(delaySeconds) * time.Second)
	s.mu.Unlock()
}

func (s *Server) startRecording(id string) error {
	camera, ok := s.findCamera(id)
	if !ok {
		return fmt.Errorf("camera not found")
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()

	if s.backgroundRuntimes[id] == nil {
		s.mu.Unlock()
		cancel()
		return fmt.Errorf("camera background lifecycle is not running")
	}

	recording := s.recordingRuntimes[id]
	if recording == nil {
		recording = &recordingRuntime{}
		s.recordingRuntimes[id] = recording
	}
	if recording.Recording {
		s.mu.Unlock()
		cancel()
		return nil
	}

	recording.Generation++
	generation := recording.Generation
	recording.Recording = true
	recording.Cancel = cancel
	recording.RecordingFile = ""
	s.mu.Unlock()

	go s.recordLoop(ctx, camera, generation)
	log.Printf("camera %s recording started in segmented archive mode", id)
	return nil
}

func (s *Server) recordLoop(ctx context.Context, camera Camera, generation uint64) {
	defer func() {
		s.mu.Lock()
		if recording := s.recordingRuntimes[camera.ID]; recording != nil &&
			recording.Generation == generation {
			recording.Recording = false
			recording.Cancel = nil
			recording.RecordingFile = ""
		}
		s.mu.Unlock()
		log.Printf("camera %s recording stopped", camera.ID)
	}()

	for {
		if ctx.Err() != nil {
			return
		}
		if err := s.archiveReady(); err != nil {
			log.Printf("camera %s recording paused: %v", camera.ID, err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			continue
		}

		// Directory creation is performed by openArchiveFile relative to an
		// already-open archive mount descriptor. Do not use MkdirAll here:
		// a concurrent SMB unmount could redirect it to the local mountpoint.
		started := time.Now()
		dir := filepath.Join(s.cfg.ArchiveDir, camera.ID, started.Format("2006-01-02"))
		path := filepath.Join(dir, started.Format("15-04-05.000")+".mp4")
		s.mu.Lock()
		if recording := s.recordingRuntimes[camera.ID]; recording != nil &&
			recording.Generation == generation {
			recording.RecordingFile = path
		}
		s.mu.Unlock()

		if err := s.recordSegment(ctx, camera, path); err != nil && ctx.Err() == nil {
			log.Printf("camera %s recording segment: %v", camera.ID, err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
				continue
			}
		}
	}
}

func (s *Server) recordSegment(parent context.Context, camera Camera, path string) error {
	// go2rtc's duration controls the media segment; allow additional time for
	// response setup and transfer completion so the client timeout does not
	// cut off a valid segment at the same instant.
	ctx, cancel := context.WithTimeout(parent, time.Duration(s.cfg.SegmentSeconds+15)*time.Second)
	defer cancel()

	u := s.cfg.Go2RTC + "/api/stream.mp4?src=" + url.QueryEscape(camera.ID+"_main") +
		"&duration=" + strconv.Itoa(s.cfg.SegmentSeconds) +
		"&filename=" + url.QueryEscape(filepath.Base(path))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}

	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		if parent.Err() != nil {
			return nil
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("go2rtc HTTP %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	if err := s.archiveReady(); err != nil {
		return err
	}

	f, publish, err := s.openArchiveTempFile(path)
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			_ = publish(false)
		}
	}()

	written, copyErr := io.Copy(f, resp.Body)
	closeErr := f.Close()
	if parent.Err() != nil {
		return nil
	}
	if copyErr != nil {
		return copyErr
	}
	if written == 0 {
		return fmt.Errorf("go2rtc returned an empty recording segment")
	}
	if closeErr != nil {
		return closeErr
	}
	if err := publish(true); err != nil {
		return err
	}
	published = true
	return nil
}

func (s *Server) stopRecording(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	recording := s.recordingRuntimes[id]
	if recording == nil || !recording.Recording {
		return
	}
	if recording.Cancel != nil {
		recording.Cancel()
	}
}

func (s *Server) archiveReady() error {
	mount := filepath.Clean(strings.TrimSpace(s.cfg.ArchiveMount))
	dir := filepath.Clean(strings.TrimSpace(s.cfg.ArchiveDir))
	if mount == "." || dir == "." || mount == "/" {
		return fmt.Errorf("archive mount/path is not configured safely")
	}
	mount, err := filepath.Abs(mount)
	if err != nil {
		return err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(mount, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("archive_dir %q is outside archive_mount %q", dir, mount)
	}
	mounted, err := isMountPoint(mount)
	if err != nil {
		return err
	}
	if !mounted {
		return fmt.Errorf("archive storage is not mounted: %s", mount)
	}
	return nil
}

func isMountPoint(path string) (bool, error) {
	id, err := mountIDForPath(path)
	return id != "", err
}

// mountIDForPath returns the Linux mount ID for an exact mount point.
func mountIDForPath(path string) (string, error) {
	path, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		if decodeMountInfoPath(fields[4]) == path {
			return fields[0], nil
		}
	}
	return "", nil
}

// mountIDForFD identifies the mount holding an already-open directory.
// Keeping that directory descriptor open prevents a later SMB unmount from
// redirecting writes into the local directory underneath the mount point.
func mountIDForFD(fd int) (string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", fd))
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "mnt_id:" {
			return fields[1], nil
		}
	}
	return "", fmt.Errorf("mount ID is missing from fdinfo for descriptor %d", fd)
}

// openArchiveTempFile creates a temporary segment relative to an anchored
// archive directory descriptor. The returned publish function either atomically
// renames the completed file into place or removes the incomplete temporary.
func (s *Server) openArchiveTempFile(path string) (*os.File, func(bool) error, error) {
	if err := s.archiveReady(); err != nil {
		return nil, nil, err
	}

	mount, err := filepath.Abs(filepath.Clean(strings.TrimSpace(s.cfg.ArchiveMount)))
	if err != nil {
		return nil, nil, err
	}
	archiveDir, err := filepath.Abs(filepath.Clean(strings.TrimSpace(s.cfg.ArchiveDir)))
	if err != nil {
		return nil, nil, err
	}
	target, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return nil, nil, err
	}
	archiveRel, err := filepath.Rel(mount, archiveDir)
	if err != nil || !filepath.IsLocal(archiveRel) {
		return nil, nil, fmt.Errorf("archive directory is outside archive mount")
	}
	targetRel, err := filepath.Rel(archiveDir, target)
	if err != nil || !filepath.IsLocal(targetRel) || targetRel == "." {
		return nil, nil, fmt.Errorf("archive file is outside archive directory")
	}

	rootFD, err := syscall.Open(mount, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open archive mount: %w", err)
	}
	currentFD := rootFD
	closeFDs := func() {
		if currentFD != rootFD {
			_ = syscall.Close(currentFD)
		}
		_ = syscall.Close(rootFD)
	}

	fdMountID, err := mountIDForFD(rootFD)
	if err != nil {
		closeFDs()
		return nil, nil, err
	}
	pathMountID, err := mountIDForPath(mount)
	if err != nil {
		closeFDs()
		return nil, nil, err
	}
	if pathMountID == "" || fdMountID != pathMountID {
		closeFDs()
		return nil, nil, fmt.Errorf("archive mount changed while opening destination")
	}

	directories := strings.Split(filepath.Clean(filepath.Join(archiveRel, filepath.Dir(targetRel))), string(os.PathSeparator))
	for _, part := range directories {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			closeFDs()
			return nil, nil, fmt.Errorf("archive path contains parent traversal")
		}
		nextFD, openErr := syscall.Openat(currentFD, part, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
		if openErr == syscall.ENOENT {
			if mkdirErr := syscall.Mkdirat(currentFD, part, 0755); mkdirErr != nil && mkdirErr != syscall.EEXIST {
				closeFDs()
				return nil, nil, fmt.Errorf("create archive directory %q: %w", part, mkdirErr)
			}
			nextFD, openErr = syscall.Openat(currentFD, part, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
		}
		if openErr != nil {
			closeFDs()
			return nil, nil, fmt.Errorf("open archive directory %q: %w", part, openErr)
		}
		if currentFD != rootFD {
			_ = syscall.Close(currentFD)
		}
		currentFD = nextFD
	}

	filename := filepath.Base(targetRel)
	if filename == "." || filename == string(os.PathSeparator) || filename == "" {
		closeFDs()
		return nil, nil, fmt.Errorf("archive filename is invalid")
	}
	var tempName string
	fileFD := -1
	for attempt := 0; attempt < 5; attempt++ {
		var suffix [8]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			closeFDs()
			return nil, nil, fmt.Errorf("generate temporary archive name: %w", err)
		}
		tempName = filename + "." + hex.EncodeToString(suffix[:]) + ".part"
		fileFD, err = syscall.Openat(currentFD, tempName, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0644)
		if err == nil {
			break
		}
		if err != syscall.EEXIST {
			closeFDs()
			return nil, nil, fmt.Errorf("create temporary archive segment: %w", err)
		}
	}
	if fileFD < 0 {
		closeFDs()
		return nil, nil, fmt.Errorf("could not allocate a unique temporary archive filename")
	}

	var once sync.Once
	var publishErr error
	publish := func(commit bool) error {
		once.Do(func() {
			if commit {
				publishErr = syscall.Renameat(currentFD, tempName, currentFD, filename)
				if publishErr == nil {
					publishErr = syscall.Fsync(currentFD)
				}
			} else {
				publishErr = syscall.Unlinkat(currentFD, tempName)
				if publishErr == syscall.ENOENT {
					publishErr = nil
				}
			}
			if currentFD != rootFD {
				_ = syscall.Close(currentFD)
			}
			_ = syscall.Close(rootFD)
		})
		return publishErr
	}
	return os.NewFile(uintptr(fileFD), tempName), publish, nil
}
func decodeMountInfoPath(value string) string {
	var b strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] != '\\' || i+3 >= len(value) {
			b.WriteByte(value[i])
			continue
		}
		oct, err := strconv.ParseUint(value[i+1:i+4], 8, 8)
		if err == nil {
			b.WriteByte(byte(oct))
			i += 3
			continue
		}
		b.WriteByte(value[i])
	}
	return b.String()
}

func decodeJSON(r *http.Request, v any) error {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		return fmt.Errorf("content-type must be application/json")
	}
	defer r.Body.Close()
	return json.NewDecoder(r.Body).Decode(v)
}

func payloadDefaults(p cameraPayload) (bool, bool, int) {
	enabled := true
	if p.Enabled != nil {
		enabled = *p.Enabled
	}
	autostart := false
	if p.Autostart != nil {
		autostart = *p.Autostart
	}
	sortOrder := 0
	if p.SortOrder != nil {
		sortOrder = *p.SortOrder
	}
	return enabled, autostart, sortOrder
}

func jsonResponse(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func withHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		next.ServeHTTP(w, r)
	})
}

// --- Authentication and access control ---

type authUser struct {
	ID          int64
	Username    string
	DisplayName string
	Admin       bool
	CanControl  bool
	AllSections bool
	AllCameras  bool
}

// Login persists until the user explicitly logs out.
// The session is also refreshed on authenticated requests so it cannot expire during normal use.
const sessionDuration = 3650 * 24 * time.Hour

func sessionTokenHash(r *http.Request) (string, bool) {
	c, err := r.Cookie("video_session")
	if err != nil || c.Value == "" {
		return "", false
	}
	sum := sha256.Sum256([]byte(c.Value))
	return fmt.Sprintf("%x", sum[:]), true
}

func (s *Server) currentUser(r *http.Request) (authUser, bool) {
	tokenHash, ok := sessionTokenHash(r)
	if !ok {
		return authUser{}, false
	}
	var u authUser
	var admin, canControl, allSections, allCameras int
	err := s.db.QueryRow("SELECT u.id,u.username,u.display_name,EXISTS(SELECT 1 FROM user_roles ur JOIN roles rr ON rr.id=ur.role_id WHERE ur.user_id=u.id AND rr.code='admin'),EXISTS(SELECT 1 FROM user_roles ur JOIN roles rr ON rr.id=ur.role_id JOIN role_permissions rp ON rp.role_id=rr.id WHERE ur.user_id=u.id AND rp.permission='camera.control'),u.all_sections,u.all_cameras FROM sessions se JOIN users u ON u.id=se.user_id WHERE se.token_hash=? AND u.is_active=1", tokenHash).Scan(&u.ID, &u.Username, &u.DisplayName, &admin, &canControl, &allSections, &allCameras)
	if err != nil {
		return authUser{}, false
	}
	u.Admin = admin != 0
	u.CanControl = canControl != 0
	u.AllSections = allSections != 0
	u.AllCameras = allCameras != 0
	return u, true
}

func (s *Server) refreshSession(w http.ResponseWriter, r *http.Request) {
	tokenHash, ok := sessionTokenHash(r)
	if !ok {
		return
	}
	if _, err := s.db.Exec("UPDATE sessions SET expires_at=? WHERE token_hash=?", time.Now().Add(sessionDuration), tokenHash); err != nil {
		return
	}
	if c, err := r.Cookie("video_session"); err == nil && c.Value != "" {
		setSessionCookie(w, c.Value)
	}
}

func (s *Server) requireAuth(w http.ResponseWriter, r *http.Request) (authUser, bool) {
	u, ok := s.currentUser(r)
	if !ok {
		jsonResponseStatus(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return authUser{}, false
	}
	s.refreshSession(w, r)
	return u, true
}

func jsonResponseStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func randomBytes(n int) ([]byte, error) { b := make([]byte, n); _, err := rand.Read(b); return b, err }

func pbkdf2SHA256(password string, salt []byte, iterations, keyLen int) []byte {
	out := make([]byte, 0, keyLen)
	for block := 1; len(out) < keyLen; block++ {
		m := hmac.New(sha256.New, []byte(password))
		m.Write(salt)
		m.Write([]byte{byte(block >> 24), byte(block >> 16), byte(block >> 8), byte(block)})
		u := m.Sum(nil)
		t := append([]byte(nil), u...)
		for i := 1; i < iterations; i++ {
			m = hmac.New(sha256.New, []byte(password))
			m.Write(u)
			u = m.Sum(nil)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		out = append(out, t...)
	}
	return out[:keyLen]
}

func hashPassword(password string) (string, error) {
	salt, err := randomBytes(16)
	if err != nil {
		return "", err
	}
	key := pbkdf2SHA256(password, salt, 120000, 32)
	return fmt.Sprintf("pbkdf2-sha256$120000$%x$%x", salt, key), nil
}

func verifyPassword(password, encoded string) bool {
	p := strings.Split(encoded, "$")
	if len(p) != 4 || p[0] != "pbkdf2-sha256" {
		return false
	}
	it, err := strconv.Atoi(p[1])
	if err != nil || it < 10000 || it > 1000000 {
		return false
	}
	salt, err := hex.DecodeString(p[2])
	if err != nil {
		return false
	}
	want, err := hex.DecodeString(p[3])
	if err != nil {
		return false
	}
	got := pbkdf2SHA256(password, salt, it, len(want))
	return subtle.ConstantTimeCompare(got, want) == 1
}

func (s *Server) createSession(userID int64) (string, error) {
	b, err := randomBytes(32)
	if err != nil {
		return "", err
	}
	token := fmt.Sprintf("%x", b)
	sum := sha256.Sum256([]byte(token))
	_, err = s.db.Exec("INSERT INTO sessions(user_id,token_hash,expires_at) VALUES(?,?,?)", userID, fmt.Sprintf("%x", sum[:]), time.Now().Add(sessionDuration))
	return token, err
}

func setSessionCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{Name: "video_session", Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: int(sessionDuration.Seconds())})
}

func (s *Server) authStatus(w http.ResponseWriter, r *http.Request) {
	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM users").Scan(&n); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	u, ok := s.currentUser(r)
	var user any = nil
	if ok {
		s.refreshSession(w, r)
		user = map[string]any{"id": u.ID, "username": u.Username, "display_name": u.DisplayName, "admin": u.Admin, "can_control": u.CanControl}
	}
	jsonResponse(w, map[string]any{"setup_required": n == 0, "authenticated": ok, "user": user})
}

func (s *Server) authLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(405)
		return
	}
	var p struct {
		Username string
		Password string
	}
	if err := decodeJSON(r, &p); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	var id int64
	var hash string
	var active bool
	err := s.db.QueryRow("SELECT id,password_hash,is_active FROM users WHERE username=?", strings.TrimSpace(p.Username)).Scan(&id, &hash, &active)
	if err != nil || !active || !verifyPassword(p.Password, hash) {
		jsonResponseStatus(w, 401, map[string]any{"error": "Неверный логин или пароль"})
		return
	}
	token, err := s.createSession(id)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	setSessionCookie(w, token)
	jsonResponse(w, map[string]any{"status": "ok"})
}

func (s *Server) authLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie("video_session"); err == nil {
		sum := sha256.Sum256([]byte(c.Value))
		_, _ = s.db.Exec("DELETE FROM sessions WHERE token_hash=?", fmt.Sprintf("%x", sum[:]))
	}
	http.SetCookie(w, &http.Cookie{Name: "video_session", Value: "", Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1})
	jsonResponse(w, map[string]any{"status": "ok"})
}

func (s *Server) authBootstrap(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(405)
		return
	}
	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM users").Scan(&n); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if n != 0 {
		http.Error(w, "setup already completed", 409)
		return
	}
	var p struct {
		Username    string
		Password    string
		DisplayName string
	}
	if err := decodeJSON(r, &p); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	p.Username = strings.TrimSpace(p.Username)
	p.DisplayName = strings.TrimSpace(p.DisplayName)
	if p.Username == "" || len(p.Password) < 8 {
		http.Error(w, "username and password (8+ chars) are required", 400)
		return
	}
	if p.DisplayName == "" {
		p.DisplayName = p.Username
	}
	hash, err := hashPassword(p.Password)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	res, err := s.db.Exec("INSERT INTO users(username,password_hash,display_name,all_sections,all_cameras) VALUES(?,?,?,1,1)", p.Username, hash, p.DisplayName)
	if err != nil {
		http.Error(w, err.Error(), 409)
		return
	}
	id, _ := res.LastInsertId()
	var roleID int64
	if err = s.db.QueryRow("SELECT id FROM roles WHERE code='admin'").Scan(&roleID); err == nil {
		_, err = s.db.Exec("INSERT INTO user_roles(user_id,role_id) VALUES(?,?)", id, roleID)
	}
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	token, err := s.createSession(id)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	setSessionCookie(w, token)
	jsonResponse(w, map[string]any{"status": "ok"})
}

func (s *Server) userCanViewCamera(u authUser, cameraID string) bool {
	if u.Admin || u.AllCameras {
		return true
	}
	var sectionID sql.NullInt64
	if err := s.db.QueryRow("SELECT section_id FROM cameras WHERE slug=?", cameraID).Scan(&sectionID); err != nil {
		return false
	}
	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM user_cameras uc JOIN cameras c ON c.id=uc.camera_id WHERE uc.user_id=? AND c.slug=?", u.ID, cameraID).Scan(&n); err == nil && n > 0 {
		return true
	}
	if sectionID.Valid {
		_ = s.db.QueryRow("SELECT COUNT(*) FROM user_sections WHERE user_id=? AND section_id=?", u.ID, sectionID.Int64).Scan(&n)
		if n > 0 {
			return true
		}
	}
	return false
}

type userPayload struct {
	Username    string
	Password    string
	DisplayName string
	Role        string
	Scope       string
	SectionIDs  []int64
	CameraIDs   []int64
	Active      *bool
}

func (s *Server) usersAPI(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !u.Admin {
		http.Error(w, "forbidden", 403)
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.listUsers(w, r)
	case http.MethodPost:
		s.createUser(w, r)
	default:
		w.WriteHeader(405)
	}
}

func (s *Server) listUsers(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.Query("SELECT u.id,u.username,u.display_name,u.is_active,u.all_sections,u.all_cameras,COALESCE((SELECT r.code FROM user_roles ur JOIN roles r ON r.id=ur.role_id WHERE ur.user_id=u.id ORDER BY r.code LIMIT 1),'viewer') FROM users u ORDER BY u.username")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer rows.Close()
	out := []any{}
	for rows.Next() {
		var id int64
		var username, name, role string
		var active, allSec, allCam bool
		if err := rows.Scan(&id, &username, &name, &active, &allSec, &allCam, &role); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		scope := "selected"
		if allCam {
			scope = "all_cameras"
		} else if allSec {
			scope = "section"
		}
		out = append(out, map[string]any{"id": id, "username": username, "display_name": name, "active": active, "role": role, "scope": scope})
	}
	jsonResponse(w, out)
}

func (s *Server) userDetails(w http.ResponseWriter, id int64) {
	var username, name, role string
	var active, allSec, allCam bool
	if err := s.db.QueryRow("SELECT username,display_name,is_active,all_sections,all_cameras FROM users WHERE id=?", id).Scan(&username, &name, &active, &allSec, &allCam); err != nil {
		http.Error(w, "user not found", 404)
		return
	}
	role = "viewer"
	_ = s.db.QueryRow("SELECT r.code FROM user_roles ur JOIN roles r ON r.id=ur.role_id WHERE ur.user_id=? ORDER BY r.code LIMIT 1", id).Scan(&role)
	scope := "selected"
	if allCam {
		scope = "all_cameras"
	} else if allSec {
		scope = "section"
	}
	sectionIDs := []int64{}
	cameraIDs := []int64{}
	rows, _ := s.db.Query("SELECT section_id FROM user_sections WHERE user_id=?", id)
	if rows != nil {
		for rows.Next() {
			var x int64
			_ = rows.Scan(&x)
			sectionIDs = append(sectionIDs, x)
		}
		rows.Close()
	}
	rows, _ = s.db.Query("SELECT camera_id FROM user_cameras WHERE user_id=?", id)
	if rows != nil {
		for rows.Next() {
			var x int64
			_ = rows.Scan(&x)
			cameraIDs = append(cameraIDs, x)
		}
		rows.Close()
	}
	jsonResponse(w, map[string]any{"username": username, "display_name": name, "active": active, "role": role, "scope": scope, "section_ids": sectionIDs, "camera_ids": cameraIDs})
}

func (s *Server) createUser(w http.ResponseWriter, r *http.Request) {
	var p userPayload
	if err := decodeJSON(r, &p); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if err := s.saveUser(0, p); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	jsonResponse(w, map[string]any{"status": "ok"})
}

func (s *Server) userAction(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !u.Admin {
		http.Error(w, "forbidden", 403)
		return
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/api/users/"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid user id", 400)
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.userDetails(w, id)
	case http.MethodPut:
		var p userPayload
		if err := decodeJSON(r, &p); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if err := s.saveUser(id, p); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		jsonResponse(w, map[string]any{"status": "ok"})
	case http.MethodDelete:
		if id == u.ID {
			http.Error(w, "cannot delete current user", 409)
			return
		}
		_, err = s.db.Exec("DELETE FROM users WHERE id=?", id)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		jsonResponse(w, map[string]any{"status": "ok"})
	default:
		w.WriteHeader(405)
	}
}

func (s *Server) saveUser(id int64, p userPayload) error {
	p.Username = strings.TrimSpace(p.Username)
	p.DisplayName = strings.TrimSpace(p.DisplayName)
	if p.Username == "" || p.DisplayName == "" {
		return fmt.Errorf("username and display name are required")
	}
	if id == 0 && len(p.Password) < 8 {
		return fmt.Errorf("password must contain at least 8 characters")
	}
	if p.Role != "admin" && p.Role != "operator" && p.Role != "viewer" {
		p.Role = "viewer"
	}
	if p.Scope != "all_cameras" && p.Scope != "section" && p.Scope != "selected" && p.Scope != "none" {
		p.Scope = "selected"
	}
	active := true
	if p.Active != nil {
		active = *p.Active
	}
	hash := ""
	var err error
	if p.Password != "" {
		hash, err = hashPassword(p.Password)
		if err != nil {
			return err
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if id == 0 {
		if hash == "" {
			return fmt.Errorf("password is required")
		}
		res, e := tx.Exec("INSERT INTO users(username,password_hash,display_name,is_active,all_sections,all_cameras) VALUES(?,?,?,?,?,?)", p.Username, hash, p.DisplayName, active, p.Scope == "section", p.Scope == "all_cameras")
		if e != nil {
			return e
		}
		id, _ = res.LastInsertId()
	} else {
		if hash != "" {
			_, err = tx.Exec("UPDATE users SET username=?,password_hash=?,display_name=?,is_active=?,all_sections=?,all_cameras=? WHERE id=?", p.Username, hash, p.DisplayName, active, p.Scope == "section", p.Scope == "all_cameras", id)
		} else {
			_, err = tx.Exec("UPDATE users SET username=?,display_name=?,is_active=?,all_sections=?,all_cameras=? WHERE id=?", p.Username, p.DisplayName, active, p.Scope == "section", p.Scope == "all_cameras", id)
		}
		if err != nil {
			return err
		}
	}
	if _, err = tx.Exec("DELETE FROM user_roles WHERE user_id=?", id); err != nil {
		return err
	}
	var roleID int64
	if err = tx.QueryRow("SELECT id FROM roles WHERE code=?", p.Role).Scan(&roleID); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO user_roles(user_id,role_id) VALUES(?,?)", id, roleID); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM user_sections WHERE user_id=?", id); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM user_cameras WHERE user_id=?", id); err != nil {
		return err
	}
	if p.Scope == "section" {
		for _, sid := range p.SectionIDs {
			if _, err = tx.Exec("INSERT IGNORE INTO user_sections(user_id,section_id) VALUES(?,?)", id, sid); err != nil {
				return err
			}
		}
	}
	if p.Scope == "selected" {
		for _, cid := range p.CameraIDs {
			if _, err = tx.Exec("INSERT IGNORE INTO user_cameras(user_id,camera_id) VALUES(?,?)", id, cid); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (s *Server) configAPI(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !u.Admin {
		http.Error(w, "forbidden", 403)
		return
	}
	switch r.Method {
	case http.MethodGet:
		jsonResponse(w, map[string]any{"archive_dir": s.cfg.ArchiveDir, "archive_mount": s.cfg.ArchiveMount, "segment_seconds": s.cfg.SegmentSeconds, "motion_post_seconds": s.cfg.MotionPostSeconds})
	case http.MethodPut:
		var p struct {
			ArchiveDir        string `json:"archive_dir"`
			ArchiveMount      string `json:"archive_mount"`
			SegmentSeconds    int    `json:"segment_seconds"`
			MotionPostSeconds int    `json:"motion_post_seconds"`
		}
		if err := decodeJSON(r, &p); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		p.ArchiveDir = strings.TrimSpace(p.ArchiveDir)
		p.ArchiveMount = strings.TrimSpace(p.ArchiveMount)
		if p.ArchiveDir == "" || p.ArchiveMount == "" {
			http.Error(w, "archive_dir and archive_mount are required", 400)
			return
		}
		if p.SegmentSeconds < 30 {
			p.SegmentSeconds = 30
		}
		if p.SegmentSeconds > 900 {
			p.SegmentSeconds = 900
		}
		if p.MotionPostSeconds < 0 {
			p.MotionPostSeconds = 0
		}
		s.cfg.ArchiveDir = p.ArchiveDir
		s.cfg.ArchiveMount = p.ArchiveMount
		s.cfg.SegmentSeconds = p.SegmentSeconds
		s.cfg.MotionPostSeconds = p.MotionPostSeconds
		data, err := json.MarshalIndent(s.cfg, "", "  ")
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if err = os.WriteFile("config.json", append(data, '\n'), 0644); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		jsonResponse(w, map[string]any{"status": "ok", "archive_dir": s.cfg.ArchiveDir, "archive_mount": s.cfg.ArchiveMount, "segment_seconds": s.cfg.SegmentSeconds, "motion_post_seconds": s.cfg.MotionPostSeconds})
	default:
		w.WriteHeader(405)
	}
}

func (s *Server) cameraArchive(w http.ResponseWriter, r *http.Request, id string) {
	if !isSafeArchiveComponent(id) {
		http.Error(w, "invalid camera id", http.StatusBadRequest)
		return
	}
	if err := s.archiveReady(); err != nil {
		if r.URL.Query().Get("file") == "" && r.URL.Query().Get("download") != "1" {
			jsonResponse(w, map[string]any{"storage_mounted": false, "date": strings.TrimSpace(r.URL.Query().Get("date")), "items": []any{}, "error": err.Error()})
			return
		}
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}

	if relFile := strings.TrimSpace(r.URL.Query().Get("file")); relFile != "" {
		if !filepath.IsLocal(relFile) || filepath.Clean(relFile) != relFile || strings.Contains(relFile, "\\") {
			http.Error(w, "invalid archive file", http.StatusBadRequest)
			return
		}
		if strings.ToLower(filepath.Ext(relFile)) != ".mp4" {
			http.Error(w, "archive file is not playable", http.StatusBadRequest)
			return
		}
		f, info, err := s.openArchiveReadFile(filepath.Join(id, relFile))
		if err != nil {
			if errors.Is(err, syscall.ENOENT) { http.NotFound(w, r); return }
			if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
				http.Error(w, "invalid archive file", http.StatusBadRequest); return
			}
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, info.Name(), info.ModTime(), f)
		return
	}

	date := strings.TrimSpace(r.URL.Query().Get("date"))
	if date == "" { date = time.Now().Format("2006-01-02") }
	if parsedDate, err := time.Parse("2006-01-02", date); err != nil || parsedDate.Format("2006-01-02") != date {
		http.Error(w, "date must be YYYY-MM-DD", http.StatusBadRequest)
		return
	}
	dayDir := filepath.Join(id, date)

	if r.URL.Query().Get("download") == "1" {
		startSecond, endSecond := 0, 86400
		if r.URL.Query().Get("day") != "1" {
			var parseErr error
			startSecond, parseErr = strconv.Atoi(r.URL.Query().Get("start"))
			if parseErr != nil || startSecond < 0 || startSecond >= 86400 {
				http.Error(w, "start must be seconds from 00:00 to 86399", http.StatusBadRequest); return
			}
			endSecond, parseErr = strconv.Atoi(r.URL.Query().Get("end"))
			if parseErr != nil || endSecond <= startSecond || endSecond > 86400 {
				http.Error(w, "end must be greater than start and at most 86400", http.StatusBadRequest); return
			}
		}
		entries, readErr := s.readArchiveDirectory(dayDir)
		if readErr != nil {
			if errors.Is(readErr, syscall.ENOENT) { http.Error(w, "за выбранный период записей нет", http.StatusNotFound); return }
			http.Error(w, readErr.Error(), http.StatusServiceUnavailable); return
		}
		type archiveFile struct { name string; start int; mod time.Time }
		selected := make([]archiveFile, 0, len(entries))
		segmentSeconds := s.cfg.SegmentSeconds
		if segmentSeconds <= 0 { segmentSeconds = 300 }
		for _, entry := range entries {
			if entry.IsDir() || strings.ToLower(filepath.Ext(entry.Name())) != ".mp4" { continue }
			info, infoErr := entry.Info()
			if infoErr != nil || !info.Mode().IsRegular() { continue }
			clock := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
			startedAt, parseErr := time.ParseInLocation("2006-01-02 15-04-05.000", date+" "+clock, time.Local)
			if parseErr != nil { continue }
			seconds := startedAt.Hour()*3600 + startedAt.Minute()*60 + startedAt.Second()
			if seconds < endSecond && seconds+segmentSeconds > startSecond {
				selected = append(selected, archiveFile{name: entry.Name(), start: seconds, mod: info.ModTime()})
			}
		}
		if len(selected) == 0 { http.Error(w, "за выбранный период записей нет", http.StatusNotFound); return }
		slices.SortFunc(selected, func(a, b archiveFile) int { return a.start-b.start })
		filename := "video-archive-" + id + "-" + date + ".zip"
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", "attachment; filename="+strconv.Quote(filename))
		zw := zip.NewWriter(w)
		for _, item := range selected {
			f, info, openErr := s.openArchiveReadFile(filepath.Join(dayDir, item.name))
			if openErr != nil {
				log.Printf("archive download open %s/%s: %v", dayDir, item.name, openErr)
				_ = zw.Close()
				return
			}
			header := &zip.FileHeader{Name: date + "/" + item.name, Method: zip.Store}
			header.SetModTime(info.ModTime())
			entryWriter, createErr := zw.CreateHeader(header)
			if createErr == nil { _, createErr = io.Copy(entryWriter, f) }
			closeErr := f.Close()
			if createErr != nil || closeErr != nil {
				log.Printf("archive download %s/%s: copy=%v close=%v", dayDir, item.name, createErr, closeErr)
				_ = zw.Close()
				return
			}
		}
		if err := zw.Close(); err != nil { log.Printf("archive ZIP finalize: %v", err) }
		return
	}

	entries, err := s.readArchiveDirectory(dayDir)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			jsonResponse(w, map[string]any{"storage_mounted": true, "date": date, "items": []any{}})
			return
		}
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	items := make([]map[string]any, 0, len(entries))
	segmentSeconds := s.cfg.SegmentSeconds
	if segmentSeconds <= 0 { segmentSeconds = 300 }
	for _, entry := range entries {
		if entry.IsDir() || strings.ToLower(filepath.Ext(entry.Name())) != ".mp4" { continue }
		info, infoErr := entry.Info()
		if infoErr != nil || !info.Mode().IsRegular() { continue }
		clock := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		startedAt, parseErr := time.ParseInLocation("2006-01-02 15-04-05.000", date+" "+clock, time.Local)
		if parseErr != nil { startedAt = info.ModTime() }
		relPath := filepath.Join(date, entry.Name())
		items = append(items, map[string]any{
			"name": entry.Name(), "file": relPath,
			"url": "/api/cameras/" + url.PathEscape(id) + "/archive?file=" + url.QueryEscape(relPath),
			"size": info.Size(), "started": startedAt.Format(time.RFC3339),
			"duration_seconds": segmentSeconds,
		})
	}
	slices.SortFunc(items, func(a, b map[string]any) int {
		return strings.Compare(fmt.Sprint(a["started"]), fmt.Sprint(b["started"]))
	})
	jsonResponse(w, map[string]any{"storage_mounted": true, "date": date, "items": items})
}

func (s *Server) cameraWebRTC(w http.ResponseWriter, r *http.Request, id string) {
	if _, ok := s.findCamera(id); !ok {
		http.Error(w, "camera not found", http.StatusNotFound)
		return
	}

	stream := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("stream")))
	var sources []string
	switch stream {
	case "main":
		sources = []string{id + "_main", id + "_main_h264"}
	case "", "sub":
		sources = []string{id + "_sub"}
	default:
		http.Error(w, "stream must be main or sub", http.StatusBadRequest)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 1024*1024))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	for index, source := range sources {
		u := s.cfg.Go2RTC + "/api/webrtc?src=" + url.QueryEscape(source)
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, u, strings.NewReader(string(body)))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		req.Header.Set("Content-Type", "application/sdp")
		resp, err := s.http.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			message := strings.TrimSpace(string(data))
			if index+1 < len(sources) && strings.Contains(message, "codecs not matched") {
				continue
			}
			http.Error(w, message, resp.StatusCode)
			return
		}

		defer resp.Body.Close()
		contentType := resp.Header.Get("Content-Type")
		if contentType == "" {
			contentType = "application/sdp"
		}
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return
	}
}
