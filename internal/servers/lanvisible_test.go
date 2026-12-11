package servers

import (
	"strings"
	"testing"
	"time"
)

func TestLANVisibleSwitch(t *testing.T) {
	m := newTestManager(t, newFakeMojang(t, "1.0.0.1"), time.Second)
	s := createRunning(t, m, "Family")
	if s.LANVisible() || s.Status().LANVisible {
		t.Fatal("on for a new server")
	}
	if err := s.SetLANVisible(true); err != nil {
		t.Fatal(err)
	}
	if !s.Status().LANVisible {
		t.Error("status doesn't say it's shown")
	}
	j := m.Joinable()
	if len(j) != 1 || !j[0].LANVisible || !j[0].Bedrock {
		t.Errorf("joinable: %+v", j)
	}
	// The server's own setting stays off: only one program can answer LAN
	// searches, and that's the console server list.
	if text, _ := s.RawProperties(); !containsLine(text, "enable-lan-visibility=false") {
		t.Errorf("server.properties:\n%s", text)
	}
	// Remembered across restarts.
	m.StopAll()
	m2 := New(Options{DataDir: m.opts.DataDir})
	m2.Load()
	s2, _ := m2.Get(s.ID())
	if !s2.LANVisible() {
		t.Error("forgotten after a restart")
	}
	if err := s2.SetLANVisible(false); err != nil || s2.LANVisible() {
		t.Errorf("turning it off: %v", err)
	}
}

func TestLANVisibleBedrockOnly(t *testing.T) {
	m := newTestManager(t, newFakeMojang(t, "1.0.0.1"), time.Second)
	s := createRunning(t, m, "Family")
	s.mu.Lock()
	s.meta.Type = TypeJava
	s.mu.Unlock()
	if err := s.SetLANVisible(true); err != ErrLANBedrockOnly {
		t.Errorf("Java server: %v", err)
	}
}

func containsLine(text, line string) bool {
	for _, l := range strings.Split(text, "\n") {
		if strings.TrimSpace(l) == line {
			return true
		}
	}
	return false
}
