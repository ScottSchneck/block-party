package servers

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A server switched to show under LAN Games starts with its own LAN
// visibility on and the helper that moves its LAN socket to a private port,
// and the panel knows the port.
func TestLANVisibleStartsWithHelper(t *testing.T) {
	helper := filepath.Join(t.TempDir(), "blockparty-lan.so")
	if err := os.WriteFile(helper, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BLOCKPARTY_LAN_HELPER", helper)
	m := newTestManager(t, newFakeMojang(t, "1.0.0.1"), time.Second)
	s := createRunning(t, m, "Family")
	if s.LANVisible() || s.LANPort() != 0 || !propertyIs(t, s, "enable-lan-visibility", "false") {
		t.Fatal("shown under LAN Games without being switched on")
	}
	if err := s.SetLANVisible(true); err != nil {
		t.Fatal(err)
	}
	if s.LANPort() != 0 || s.Status().LANShown {
		t.Error("shown before a restart")
	}
	restart(t, s)
	port := s.LANPort()
	if port == 0 || !s.Status().LANShown {
		t.Fatal("not shown after a restart")
	}
	if !propertyIs(t, s, "enable-lan-visibility", "true") {
		t.Error("the server's own LAN visibility is off")
	}
	if j := m.Joinable(); len(j) != 1 || j[0].LANPort != port {
		t.Errorf("joinable: %+v", j)
	}
	s.Command("env BLOCKPARTY_LAN_PORT")
	s.Command("env LD_PRELOAD")
	waitFor(t, s, "the LAN port in the server's environment", func(Status) bool {
		return consoleHas(s, "env BLOCKPARTY_LAN_PORT="+strconv.Itoa(port)) && consoleHas(s, "env LD_PRELOAD="+helper)
	})

	// Remembered across panel restarts.
	m.StopAll()
	m2 := New(Options{DataDir: m.opts.DataDir})
	m2.Load()
	s2, _ := m2.Get(s.ID())
	if !s2.LANVisible() {
		t.Error("forgotten after a restart")
	}

	// Off again: back to normal at the next start.
	if err := s2.SetLANVisible(false); err != nil {
		t.Fatal(err)
	}
	if err := s2.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, s2, "running", state(StateRunning))
	if s2.LANPort() != 0 || !propertyIs(t, s2, "enable-lan-visibility", "false") {
		t.Error("still shown after switching off")
	}
	s2.Command("env BLOCKPARTY_LAN_PORT")
	waitFor(t, s2, "env", func(Status) bool { return consoleHas(s2, "env BLOCKPARTY_LAN_PORT=") })
	if consoleHas(s2, "env BLOCKPARTY_LAN_PORT="+strconv.Itoa(port)) {
		t.Error("LAN port still set")
	}
	_ = s2.Stop()
}

// Without the helper (running outside the image), the switch can't take
// effect, and the console says why.
func TestLANVisibleWithoutHelper(t *testing.T) {
	t.Setenv("BLOCKPARTY_LAN_HELPER", filepath.Join(t.TempDir(), "missing.so"))
	m := newTestManager(t, newFakeMojang(t, "1.0.0.1"), time.Second)
	s := createRunning(t, m, "Family")
	_ = s.SetLANVisible(true)
	restart(t, s)
	if s.LANPort() != 0 || !propertyIs(t, s, "enable-lan-visibility", "false") {
		t.Error("shown without the helper")
	}
	if !consoleHas(s, "LAN helper is missing") {
		t.Error("no note in the console")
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

func restart(t *testing.T, s *Server) {
	t.Helper()
	if err := s.Restart(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	waitFor(t, s, "running again", state(StateRunning))
}

func propertyIs(t *testing.T, s *Server, key, want string) bool {
	t.Helper()
	text, err := os.ReadFile(filepath.Join(s.dir(), "server.properties"))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(text), "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), key+"=") {
			return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), key+"=")) == want
		}
	}
	return false
}
