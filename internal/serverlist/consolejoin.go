package serverlist

import (
	"context"
	"log/slog"
	"strings"
	"sync"

	"github.com/df-mc/go-nethernet"
	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
)

// Console joins over signaling other than the list's own HTTP endpoint: LAN
// Games (NetherNet discovery on UDP 7551) and the Xbox Friends tab
// (Minecraft's signaling service). Consoles behave the same on both, and
// unlike on the featured-server route, so both routes share this:
//
//   - Offers may carry no identity. They're accepted (sign-in is still read
//     from the login, and the game server a console picks checks it again),
//     and answered without the list's identity: a Switch given one it didn't
//     ask for never took the answer (error NetherNet or Kelp).
//   - The list's addresses go as separate signals after the answer (trickle
//     ICE), as a game hosting a world sends them. With them only inside the
//     answer, a Switch never connected.
//   - At debug (LOG_LEVEL=debug), the offer, the answer, the addresses each
//     side gave and the WebRTC library's connection checks are logged, so a
//     console that can't connect shows where it stopped.

// consoleListenConfig is the list's NetherNet settings for a console route.
// name is the route's short name in the log ("lan", "xbox").
func consoleListenConfig(conf nethernet.ListenConfig, name string, api *webrtc.API) nethernet.ListenConfig {
	conf.Log = slog.Default().With("src", "nethernet-"+name)
	conf.AllowAnonymous = true
	conf.DisableTrickleICE = false
	conf.API = api
	return conf
}

// webrtcOptions are what differs between the routes' WebRTC settings.
type webrtcOptions struct {
	// logs names the route whose connection checks are logged at debug
	// ("lan", "xbox"); empty for none.
	logs string
	// lookUpLocal looks up consoles' random ".local" names with multicast
	// DNS (consoles on the home network may hide their address behind one).
	// The list announces no name of its own. Off, multicast DNS isn't used
	// at all.
	lookUpLocal bool
	// publicIP also gives consoles the home's internet address (see
	// advertisedIP), for consoles outside the house.
	publicIP bool
}

// newWebRTCAPI is the WebRTC setup for one route: the list's WebRTC ports,
// and the options.
func newWebRTCAPI(cfg *Config, o webrtcOptions) *webrtc.API {
	var s webrtc.SettingEngine
	if o.lookUpLocal {
		s.SetICEMulticastDNSMode(ice.MulticastDNSModeQueryOnly)
	} else {
		// Consoles reach the list by IP; multicast DNS would bind 5353.
		s.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	}
	if o.logs != "" {
		s.LoggerFactory = pionLogs{route: o.logs}
	}
	if err := s.SetEphemeralUDPPortRange(cfg.RTCPortMin, cfg.RTCPortMax); err != nil {
		slog.Warn("could not limit WebRTC ports", "error", err)
	}
	if o.publicIP {
		if ip := advertisedIP(cfg); ip.IsValid() {
			// An extra (server-reflexive) address, so home devices still
			// use the home address and friends use the internet one.
			s.SetNAT1To1IPs([]string{ip.String()}, webrtc.ICECandidateTypeSrflx)
		}
	}
	return webrtc.NewAPI(webrtc.WithSettingEngine(s))
}

// consoleSignaling is a route's signaling, with the shared handling above.
type consoleSignaling struct {
	nethernet.Signaling
	// route names the route in the log ("LAN", "Friends tab").
	route string
	// signedOffers holds the connections whose offer carried an identity.
	signedOffers sync.Map
}

func newConsoleSignaling(sig nethernet.Signaling, route string) *consoleSignaling {
	return &consoleSignaling{Signaling: sig, route: route}
}

func (s *consoleSignaling) Notify(n nethernet.Notifier) (stop func()) {
	return s.Signaling.Notify(consoleNotifier{n, s})
}

// consoleNotifier sees each signal a console sends before the listener does.
type consoleNotifier struct {
	nethernet.Notifier
	s *consoleSignaling
}

func (c consoleNotifier) NotifySignal(sig *nethernet.Signal) bool {
	switch sig.Type {
	case nethernet.SignalTypeCandidate:
		slog.Debug("console offered an address", "route", c.s.route, "connectionID", sig.ConnectionID, "candidate", sig.Data)
	case nethernet.SignalTypeOffer:
		c.s.noteOffer(sig)
		slog.Debug("console's connection offer", "route", c.s.route, "connectionID", sig.ConnectionID, "from", sig.NetworkID,
			"withIdentity", hasIdentity(sig.Data), "sdp", sig.Data)
		for _, cand := range sdpCandidates(sig.Data) {
			slog.Debug("console offered an address", "route", c.s.route, "connectionID", sig.ConnectionID, "candidate", cand)
		}
	}
	return c.Notifier.NotifySignal(sig)
}

// noteOffer remembers whether a console's offer carried an identity.
func (s *consoleSignaling) noteOffer(sig *nethernet.Signal) {
	if hasIdentity(sig.Data) {
		s.signedOffers.Store(sig.ConnectionID, true)
	}
}

// outgoing is the signal as sent: a console that sent no identity gets none
// back.
func (s *consoleSignaling) outgoing(sig *nethernet.Signal) *nethernet.Signal {
	if sig.Type != nethernet.SignalTypeAnswer {
		return sig
	}
	if _, signed := s.signedOffers.LoadAndDelete(sig.ConnectionID); signed {
		return sig
	}
	c := *sig
	c.Data = withoutIdentity(sig.Data)
	return &c
}

// Signal sends a signal to a console, logging it at debug, and warns when
// sending fails.
func (s *consoleSignaling) Signal(ctx context.Context, sig *nethernet.Signal) error {
	sig = s.outgoing(sig)
	if err := s.Signaling.Signal(ctx, sig); err != nil {
		slog.Warn("could not answer a console", "route", s.route, "type", sig.Type, "connectionID", sig.ConnectionID, "error", err)
		return err
	}
	if sig.Type != nethernet.SignalTypeAnswer {
		slog.Debug("sent a console a signal", "route", s.route, "type", sig.Type, "connectionID", sig.ConnectionID, "data", sig.Data)
		return nil
	}
	cands := sdpCandidates(sig.Data)
	slog.Debug("the list's answer to a console", "route", s.route, "connectionID", sig.ConnectionID, "addresses", len(cands), "sdp", sig.Data)
	for _, cand := range cands {
		slog.Debug("told a console this address", "route", s.route, "connectionID", sig.ConnectionID, "candidate", cand)
	}
	return nil
}

func hasIdentity(sdp string) bool { return strings.Contains(sdp, "a=identity:") }

// sdpCandidates are the addresses written into an offer or answer.
func sdpCandidates(sdp string) []string {
	var out []string
	for _, line := range strings.Split(sdp, "\n") {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "a=candidate:") {
			out = append(out, strings.TrimPrefix(line, "a="))
		}
	}
	return out
}

// withoutIdentity removes the 'a=identity' line from an SDP.
func withoutIdentity(sdp string) string {
	lines := strings.SplitAfter(sdp, "\n")
	out := lines[:0]
	for _, l := range lines {
		if !strings.HasPrefix(l, "a=identity:") {
			out = append(out, l)
		}
	}
	return strings.Join(out, "")
}
