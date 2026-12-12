package serverlist

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"

	"github.com/df-mc/go-nethernet"
	"github.com/df-mc/go-nethernet/discovery"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
)

// LAN Games on newer consoles. From Minecraft 26.60, consoles look for games
// on the home network with NetherNet's LAN discovery, a broadcast on UDP
// 7551, instead of the RakNet ping the list answers on its own port. So the
// list answers there too. A console that picks it sets up the connection over
// the same UDP channel (encrypted with the game's shared LAN key), not with a
// web request, so no certificate is involved: since 26.62, consoles refuse
// the list's own certificate for featured-server names and no longer fall
// back to plain HTTP when turned away.

// lanDiscoveryPort is where consoles broadcast their LAN search.
const lanDiscoveryPort = discovery.DefaultPort

// startLANDiscovery answers LAN searches and accepts the consoles that pick
// the list, into the same menu as every other way in. Servers switched to
// show on their own under LAN Games are announced on the same port
// (lanworlds.go).
func startLANDiscovery(ctx context.Context, cfg *Config, listenCfg minecraft.ListenConfig, conf nethernet.ListenConfig) (io.Closer, error) {
	mux, err := listenLANMux(net.JoinHostPort("", strconv.Itoa(lanDiscoveryPort)), slog.Default().With("src", "lan"))
	if err != nil {
		return nil, err
	}
	d := mux.world()
	sig := newLANSignaling(d, lanServerData(cfg))
	d.ServerData(sig.card)
	// See consolejoin.go for what consoles need on this route. multicast DNS
	// lookups are on: consoles on the home network may hide their address
	// behind a random ".local" name.
	conf = consoleListenConfig(conf, "lan", newWebRTCAPI(cfg, webrtcOptions{logs: "lan", lookUpLocal: true}))
	l, err := listenWithRetry(ctx, "NetherNet LAN", func() (*minecraft.Listener, error) {
		return listenCfg.ListenNetwork(minecraft.NetherNet{Signaling: sig, ListenConfig: conf}, d.NetworkID())
	})
	if err != nil {
		_ = mux.Close()
		return nil, err
	}
	slog.Info("LAN Games listener ready (Minecraft 26.60 and later)", "udpPort", lanDiscoveryPort, "name", cfg.ListName)
	go acceptLoop(cfg, l, "NetherNet LAN")
	if lanServerEntries {
		go runLANWorlds(ctx, cfg, mux)
	}
	return lanCloser{l, mux}, nil
}

type lanCloser struct {
	l   *minecraft.Listener
	mux *lanMux
}

func (c lanCloser) Close() error {
	err := c.l.Close()
	_ = c.mux.Close()
	return err
}

// lanSignaling is the LAN route's signaling (the discovery listener, with
// consoleSignaling's handling), keeping the list's own LAN card. The
// Minecraft listener pushes its status every few seconds, and the discovery
// library would rebuild the card from it, losing the game version (so
// consoles would call the list incompatible), the nonce and the name order.
// Only the player count is taken from it.
type lanSignaling struct {
	*consoleSignaling
	d    *lanWorld
	mu   sync.Mutex
	card *discovery.ServerData
}

func newLANSignaling(d *lanWorld, card *discovery.ServerData) *lanSignaling {
	return &lanSignaling{consoleSignaling: newConsoleSignaling(d, "LAN"), d: d, card: card}
}

func (s *lanSignaling) PongData(b []byte) {
	parts := strings.Split(string(b), ";")
	if len(parts) < 6 {
		return
	}
	players, err1 := strconv.Atoi(parts[4])
	max, err2 := strconv.Atoi(parts[5])
	if err1 != nil || err2 != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := *s.card
	c.PlayerCount, c.MaxPlayerCount = int32(players), int32(max)
	s.card = &c
	s.d.ServerData(&c)
}

// lanServerData is the list's card under LAN Games: its name on top, the
// subtitle under it.
func lanServerData(cfg *Config) *discovery.ServerData {
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	return &discovery.ServerData{
		LevelName:      cfg.ListName,
		ServerName:     cfg.ListSubtitle,
		Protocol:       int32(protocol.CurrentProtocol),
		Version:        protocol.CurrentVersion,
		GameType:       discovery.GameTypeAdventure,
		PlayerCount:    0,
		MaxPlayerCount: 100,
		// Xbox sign-in is checked as for every other way in (checkSignIn);
		// consoles signed out can only join when AUTH_OFF is set.
		AcceptsOnlineAuth:     true,
		AcceptsSelfSignedAuth: cfg.AuthOff,
		Nonce:                 hex.EncodeToString(nonce),
		ConnectionType:        4, // LAN signaling, as the game itself announces
	}
}
