package traveltime

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestStatusExposesTheLastCollectError(t *testing.T) {
	schedState.mu.Lock()
	schedState.lastError, schedState.lastErrorAt = errorText("Tuyến A", errors.New("vietmap API 403: IP not allowed")), time.Now()
	schedState.mu.Unlock()
	t.Cleanup(func() {
		schedState.mu.Lock()
		schedState.lastError, schedState.lastErrorAt = "", time.Time{}
		schedState.mu.Unlock()
	})
	s := getSchedulerStatus()
	if s.LastError != "Tuyến A: vietmap API 403: IP not allowed" || s.LastErrorAt == "" {
		t.Errorf("status: %+v", s)
	}
	if long := errorText("R", errors.New(strings.Repeat("x", 2000))); len(long) > 410 {
		t.Errorf("an upstream body must not bloat the status: %d bytes", len(long))
	}
}
