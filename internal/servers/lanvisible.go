package servers

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
)

// A Bedrock server can also be shown on its own under LAN Games, next to
// the console server list, the way a world hosted on a console is: consoles
// at home find it there and join it the server's own LAN way, which works
// without a Microsoft account when the server's sign-in check is off.
//
// Consoles search on UDP port 7551, and only one program can answer there:
// the console server list. So a server shown under LAN Games starts with
// enable-lan-visibility on and a small helper (lanhelper/lanhelper.c,
// loaded with LD_PRELOAD) that moves its LAN socket from port 7551 to a
// private port on 127.0.0.1. The list passes consoles' searches and joins
// to it there (serverlist/lanservers.go). The game itself then goes
// straight between console and server, as with every other way in.

// ErrLANBedrockOnly: only Bedrock servers can be shown under LAN Games.
var ErrLANBedrockOnly = errors.New("only Bedrock servers can be shown on their own under LAN Games")

// lanHelperPath is where the image puts the helper. BLOCKPARTY_LAN_HELPER
// overrides it (tests, running outside the image).
func lanHelperPath() string {
	if p := strings.TrimSpace(os.Getenv("BLOCKPARTY_LAN_HELPER")); p != "" {
		return p
	}
	return "/usr/local/lib/blockparty-lan.so"
}

// LANVisible reports whether the server is switched to show under LAN Games.
func (s *Server) LANVisible() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lanVisibleLocked()
}

func (s *Server) lanVisibleLocked() bool {
	return s.meta.LANVisible && s.meta.Type != TypeJava && s.meta.Type != TypeHytale
}

// LANPort is where the running server's own LAN socket is, or 0 when it
// isn't shown under LAN Games (switched off, or not started since).
func (s *Server) LANPort() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != StateRunning && s.state != StateStarting {
		return 0
	}
	return s.lanPort
}

// SetLANVisible shows the server under LAN Games, or stops, from its next
// start.
func (s *Server) SetLANVisible(on bool) error {
	s.mu.Lock()
	if s.meta.Type == TypeJava || s.meta.Type == TypeHytale {
		s.mu.Unlock()
		return ErrLANBedrockOnly
	}
	same := s.meta.LANVisible == on
	s.meta.LANVisible = on
	running := s.state == StateRunning || s.state == StateStarting
	s.mu.Unlock()
	if same {
		return nil
	}
	switch {
	case on && running:
		s.say("Will show under LAN Games after a restart.")
	case on:
		s.say("Will show under LAN Games when it starts.")
	case running:
		s.say("Will leave LAN Games after a restart (it stays in the server list).")
	default:
		s.say("No longer shown under LAN Games (it's still in the server list).")
	}
	return s.saveMeta()
}

// lanPortForStartLocked picks the private port for the server's LAN socket
// as it starts, or 0 when it isn't to be shown under LAN Games.
func (s *Server) lanPortForStartLocked() int {
	if !s.lanVisibleLocked() {
		return 0
	}
	if _, err := os.Stat(lanHelperPath()); err != nil {
		s.addLineLocked("[Panel] Can't show this server under LAN Games: the LAN helper is missing from this install (" + lanHelperPath() + ").")
		return 0
	}
	// A free port now; the server binds it a moment later.
	c, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		s.addLineLocked("[Panel] Can't show this server under LAN Games: " + err.Error())
		return 0
	}
	port := c.LocalAddr().(*net.UDPAddr).Port
	_ = c.Close()
	return port
}

// lanEnvLocked is what the server process needs to be shown under LAN Games.
func (s *Server) lanEnvLocked() []string {
	if s.lanPort == 0 {
		return nil
	}
	preload := lanHelperPath()
	if v := os.Getenv("LD_PRELOAD"); v != "" {
		preload += ":" + v
	}
	return []string{"LD_PRELOAD=" + preload, fmt.Sprintf("BLOCKPARTY_LAN_PORT=%d", s.lanPort)}
}
