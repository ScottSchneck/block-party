package serverlist

import (
	"context"
	"log/slog"

	"github.com/df-mc/go-nethernet"
	"github.com/sandertv/gophertunnel/minecraft"
)

// Friends tab. When the panel is signed in to an Xbox account (Settings →
// Friends outside the house), friends of that account see the list as a
// joinable world under Play → Friends, and their consoles connect through
// Minecraft's signaling service, as to a friend's world. Each connection the
// account makes to the signaling service arrives on cfg.FriendsSignaling,
// and the list listens on it until it closes. Consoles land in the same menu
// as every other way in; those outside the house see only the servers open
// to friends outside.

// serveFriendsTab listens on each signaling connection the Xbox account
// makes, until ctx is done.
func serveFriendsTab(ctx context.Context, cfg *Config, listenCfg minecraft.ListenConfig, conf nethernet.ListenConfig) {
	// See consolejoin.go for what consoles need on this route; the
	// signaling service carries the addresses sent after the answer. The
	// home's internet address is given for consoles outside the house.
	conf = consoleListenConfig(conf, "xbox", newWebRTCAPI(cfg, webrtcOptions{logs: "xbox", publicIP: true}))
	for {
		var sig nethernet.Signaling
		select {
		case <-ctx.Done():
			return
		case sig = <-cfg.FriendsSignaling:
		}
		if sig == nil {
			continue
		}
		wrapped := newConsoleSignaling(sig, "Friends tab")
		l, err := listenCfg.ListenNetwork(minecraft.NetherNet{Signaling: wrapped, ListenConfig: conf}, sig.NetworkID())
		if err != nil {
			slog.Warn("Friends tab: could not listen on the Xbox account's connection", "error", err)
			continue
		}
		slog.Info("Friends tab listener ready: friends of the panel's Xbox account can join the list")
		go acceptLoop(cfg, l, "NetherNet Xbox")
		go func() {
			select {
			case <-sig.Context().Done():
			case <-ctx.Done():
			}
			_ = l.Close()
		}()
	}
}
