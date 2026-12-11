package servers

import "errors"

// A Bedrock server can also be shown on its own under LAN Games, next to
// the console server list: consoles at home then join it directly, without
// the menu. The server's own enable-lan-visibility stays off (every server
// would want the one LAN discovery port); the console server list announces
// it and passes the console's join to the server.

// ErrLANBedrockOnly: only Bedrock servers can be shown under LAN Games.
var ErrLANBedrockOnly = errors.New("only Bedrock servers can be shown on their own under LAN Games")

// LANVisible reports whether the server is shown on its own under LAN Games.
func (s *Server) LANVisible() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta.LANVisible && s.meta.Type != TypeJava && s.meta.Type != TypeHytale
}

// SetLANVisible shows the server on its own under LAN Games, or stops.
func (s *Server) SetLANVisible(on bool) error {
	s.mu.Lock()
	if s.meta.Type == TypeJava || s.meta.Type == TypeHytale {
		s.mu.Unlock()
		return ErrLANBedrockOnly
	}
	same := s.meta.LANVisible == on
	s.meta.LANVisible = on
	s.mu.Unlock()
	if same {
		return nil
	}
	if on {
		s.say("Shown on its own under LAN Games (consoles at home can join it directly while it's running).")
	} else {
		s.say("No longer shown on its own under LAN Games (it's still in the server list).")
	}
	return s.saveMeta()
}
