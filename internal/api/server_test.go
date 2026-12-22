package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

type fakeProvider struct {
	starts          int
	stops           int
	hotspotStarts   int
	hotspotStops    int
	hotspotStatus   HotspotStatus
	hotspotStartErr error
	hotspotStopErr  error
	logsCleared     int
}

func (f *fakeProvider) Status() DaemonStatus {
	return DaemonStatus{Running: true, Hotspot: f.hotspotStatus}
}

func (f *fakeProvider) StartDaemon() error {
	f.starts++
	return nil
}

func (f *fakeProvider) StopDaemon() error {
	f.stops++
	return nil
}

func (f *fakeProvider) StartHotspot() error {
	f.hotspotStarts++
	if f.hotspotStartErr != nil {
		return f.hotspotStartErr
	}
	f.hotspotStatus = HotspotStatus{Enabled: true, Mode: "direct", Upstream: "utun6", ShareDevice: "en0"}
	return nil
}

func (f *fakeProvider) StopHotspot() error {
	f.hotspotStops++
	if f.hotspotStopErr != nil {
		return f.hotspotStopErr
	}
	f.hotspotStatus = HotspotStatus{}
	return nil
}

func (f *fakeProvider) HotspotStatus() HotspotStatus {
	return f.hotspotStatus
}

func (f *fakeProvider) ClearLogs() error {
	f.logsCleared++
	return nil
}

func newTestHandler(provider StatusProvider) http.Handler {
	s := New("127.0.0.1", 9400, provider)
	return s.server.Handler
}

func TestStatusAllowsLocalRequest(t *testing.T) {
	h := newTestHandler(&fakeProvider{})
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9400/api/status", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
}

func TestCORSPreflightAllowsLocalhostOrigin(t *testing.T) {
	h := newTestHandler(&fakeProvider{})
	req := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:9400/api/status", nil)
	req.Header.Set("Origin", "http://localhost:5173")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:5173" {
		t.Errorf("Access-Control-Allow-Origin = %q, want echoed localhost origin", got)
	}
}

func TestCrossOriginPostIsBlocked(t *testing.T) {
	p := &fakeProvider{}
	h := newTestHandler(p)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9400/api/daemon/stop", nil)
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if p.stops != 0 {
		t.Fatal("StopDaemon was called for a cross-origin request")
	}
}

func TestNullOriginIsBlocked(t *testing.T) {
	p := &fakeProvider{}
	h := newTestHandler(p)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9400/api/daemon/start", nil)
	req.Header.Set("Origin", "null")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if p.starts != 0 {
		t.Fatal("StartDaemon was called for a null-origin request")
	}
}

func TestForeignHostHeaderIsBlocked(t *testing.T) {
	h := newTestHandler(&fakeProvider{})
	req := httptest.NewRequest(http.MethodGet, "http://evil.example/api/status", nil)
	req.Host = "evil.example"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
}

func TestHotspotStartStop(t *testing.T) {
	p := &fakeProvider{}
	h := newTestHandler(p)

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9400/api/hotspot/start", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("start status = %d, want 200", rec.Code)
	}
	if p.hotspotStarts != 1 {
		t.Fatalf("hotspotStarts = %d, want 1", p.hotspotStarts)
	}

	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9400/api/hotspot/stop", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("stop status = %d, want 200", rec.Code)
	}
	if p.hotspotStops != 1 {
		t.Fatalf("hotspotStops = %d, want 1", p.hotspotStops)
	}
}

func TestClearLogs(t *testing.T) {
	p := &fakeProvider{}
	h := newTestHandler(p)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9400/api/logs/clear", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if p.logsCleared != 1 {
		t.Fatalf("logsCleared = %d, want 1", p.logsCleared)
	}
}

func TestLocalPostWithoutOriginIsAllowed(t *testing.T) {
	p := &fakeProvider{}
	h := newTestHandler(p)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9400/api/daemon/start", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if p.starts != 1 {
		t.Fatalf("starts = %d, want 1", p.starts)
	}
}
