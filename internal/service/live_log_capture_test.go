package service

import (
	"testing"
	"time"
)

// A live-log read starts the capture window; the resolver keeps answer sections
// flowing after the dashboard hides its tab, and stops once the window lapses.
func TestLiveLogCaptureGrace(t *testing.T) {
	s := &StatsService{}
	if s.LiveLogCaptureActive() {
		t.Fatal("capture active before any dashboard read")
	}

	s.NoteLiveLogViewer()
	if !s.LiveLogCaptureActive() {
		t.Fatal("capture inactive right after a dashboard read")
	}

	// Age the timestamp past the window without sleeping for it.
	s.lastLiveLogViewer.Store(time.Now().Add(-liveLogCaptureGrace - time.Second).UnixNano())
	if s.LiveLogCaptureActive() {
		t.Fatal("capture still active past the grace window")
	}

	var nilSvc *StatsService
	if nilSvc.LiveLogCaptureActive() {
		t.Fatal("nil service reported an active capture window")
	}
	nilSvc.NoteLiveLogViewer() // must not panic
}
