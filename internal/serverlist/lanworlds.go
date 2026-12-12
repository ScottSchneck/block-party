package serverlist

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/df-mc/go-nethernet"
	"github.com/df-mc/go-nethernet/discovery"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
)

// Servers shown on their own under LAN Games (a per-server switch). A
// console that picks one joins that server directly: the list passes the
// console's connection offer to the server's own join endpoint (plain HTTP,
// on this machine) and the server's answer back over LAN discovery, and the
// console then connects to the server itself. There's no hand-over from the
// menu, so none of the HTTPS a 26.70 console wants after one: like joining
// the list over LAN Games, nothing here needs a certificate.

// lanServerEntries turns on servers' own LAN Games entries. Off since
// 1.9.1: a Bedrock Dedicated Server's join endpoint refuses offers without
// the console's identity (error 37, identity not allowed), and consoles
// never send one when they pick a LAN game, so passing the offer on can't
// work. Kept for a version that carries the game traffic itself.
const lanServerEntries = false

// lanWorldsInterval is how often the shown servers are brought up to date.
const lanWorldsInterval = 2 * time.Second

// lanOfferWait is how long to collect addresses a console sends after its
// offer (trickle ICE) before passing the offer on: the server's endpoint
// takes the whole offer at once.
const lanOfferWait = 300 * time.Millisecond

// runLANWorlds keeps a LAN Games entry for each running Bedrock server with
// the switch on, until ctx ends.
func runLANWorlds(ctx context.Context, cfg *Config, mux *lanMux) {
	if cfg.PanelServers == nil {
		return
	}
	shown := map[int]*lanRelay{} // by server port
	t := time.NewTicker(lanWorldsInterval)
	defer t.Stop()
	for {
		want := map[int]PanelServer{}
		for _, p := range cfg.PanelServers() {
			if p.LANVisible && p.Running && p.NetherNetPort == 0 {
				want[p.Port] = p
			}
		}
		for port, r := range shown {
			if p, ok := want[port]; !ok || p.Name != r.name {
				r.close()
				delete(shown, port)
				slog.Info("LAN Games: server no longer shown on its own", "server", r.name)
			}
		}
		for port, p := range want {
			r := shown[port]
			if r == nil {
				r = newLANRelay(mux, p.Name, port, cfg)
				shown[port] = r
				slog.Info("LAN Games: server shown on its own", "server", p.Name, "port", port, "networkID", r.w.NetworkID())
			}
			r.card(p.Players)
		}
		select {
		case <-ctx.Done():
			for _, r := range shown {
				r.close()
			}
			return
		case <-mux.closed:
			return
		case <-t.C:
		}
	}
}

// lanRelay is one server's LAN Games entry.
type lanRelay struct {
	w      *lanWorld
	name   string
	port   int
	list   string // the list's name, shown under the server's
	nonce  string
	client *http.Client
	base   string // the server's join endpoint
	stop   func()

	mu      sync.Mutex
	offers  map[uint64]*lanOffer // by connection ID
	players int
}

type lanOffer struct {
	sig   *nethernet.Signal
	extra []string // addresses sent after the offer
	sent  bool
}

func newLANRelay(mux *lanMux, name string, port int, cfg *Config) *lanRelay {
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	r := &lanRelay{w: mux.world(), name: name, port: port, list: cfg.ListName, nonce: hex.EncodeToString(nonce),
		client: &http.Client{Timeout: 15 * time.Second},
		base:   "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port)),
		offers: map[uint64]*lanOffer{}, players: -1}
	r.stop = r.w.Notify(r)
	return r
}

func (r *lanRelay) close() {
	r.stop()
	r.w.Close()
}

// card sets the entry consoles see: the server's name on top, the list's
// name under it, and who's on.
func (r *lanRelay) card(players int) {
	r.mu.Lock()
	same := players == r.players
	r.players = players
	r.mu.Unlock()
	if same {
		return
	}
	r.w.ServerData(&discovery.ServerData{
		LevelName:             r.name,
		ServerName:            r.list,
		Protocol:              int32(protocol.CurrentProtocol),
		Version:               protocol.CurrentVersion,
		GameType:              discovery.GameTypeSurvival,
		PlayerCount:           int32(players),
		MaxPlayerCount:        int32(max(players+1, 10)),
		AcceptsOnlineAuth:     true,
		AcceptsSelfSignedAuth: false,
		Nonce:                 r.nonce,
		ConnectionType:        4,
	})
}

// NotifySignal takes a console's signals for this server.
func (r *lanRelay) NotifySignal(sig *nethernet.Signal) bool {
	switch sig.Type {
	case nethernet.SignalTypeOffer:
		r.mu.Lock()
		r.offers[sig.ConnectionID] = &lanOffer{sig: sig}
		r.mu.Unlock()
		slog.Debug("LAN Games: console's connection offer for a server", "server", r.name, "connectionID", sig.ConnectionID,
			"from", sig.NetworkID, "withIdentity", hasIdentity(sig.Data), "sdp", sig.Data)
		time.AfterFunc(lanOfferWait, func() { r.forward(sig.ConnectionID) })
	case nethernet.SignalTypeCandidate:
		r.mu.Lock()
		if o := r.offers[sig.ConnectionID]; o != nil && !o.sent {
			o.extra = append(o.extra, sig.Data)
		}
		r.mu.Unlock()
		slog.Debug("LAN Games: console offered an address", "server", r.name, "connectionID", sig.ConnectionID, "candidate", sig.Data)
	}
	return true
}

// forward passes an offer (with any addresses sent after it) to the server
// and its answer back to the console.
func (r *lanRelay) forward(connID uint64) {
	r.mu.Lock()
	o := r.offers[connID]
	if o == nil || o.sent {
		r.mu.Unlock()
		return
	}
	o.sent = true
	offer := withCandidates(o.sig.Data, o.extra)
	console := o.sig.NetworkID
	r.mu.Unlock()
	defer func() {
		// Keep the entry briefly for late addresses, then forget it.
		time.AfterFunc(time.Minute, func() {
			r.mu.Lock()
			delete(r.offers, connID)
			r.mu.Unlock()
		})
	}()

	answer, err := r.join(console, offer)
	if err != nil {
		slog.Warn("LAN Games: the server didn't take the console's join", "server", r.name, "port", r.port, "error", err)
		_ = r.w.Signal(context.Background(), &nethernet.Signal{Type: nethernet.SignalTypeError, ConnectionID: connID,
			Data: "1", NetworkID: console})
		return
	}
	if !hasIdentity(o.sig.Data) {
		answer = withoutIdentity(answer)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := r.w.Signal(ctx, &nethernet.Signal{Type: nethernet.SignalTypeAnswer, ConnectionID: connID, Data: answer, NetworkID: console}); err != nil {
		slog.Warn("LAN Games: could not answer a console", "server", r.name, "error", err)
		return
	}
	cands := sdpCandidates(answer)
	// The server's addresses also go as separate signals after the answer,
	// as a game hosting a world sends them (a Switch needs them that way).
	for _, c := range cands {
		_ = r.w.Signal(ctx, &nethernet.Signal{Type: nethernet.SignalTypeCandidate, ConnectionID: connID, Data: c, NetworkID: console})
	}
	slog.Info("LAN Games: console sent straight to a server", "server", r.name, "port", r.port, "addresses", len(cands))
	slog.Debug("LAN Games: the server's answer", "server", r.name, "connectionID", connID, "sdp", answer)
}

// join posts the offer to the server's join endpoint and returns its answer.
func (r *lanRelay) join(console, offer string) (string, error) {
	req, err := http.NewRequest(http.MethodPost, r.base+"/v1/join/"+console, strings.NewReader(offer))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/sdp")
	req.Header.Set("User-Agent", "libhttpclient/1.0.0.0")
	res, err := r.client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if res.StatusCode/100 != 2 {
		return "", fmt.Errorf("%s: %s", res.Status, strings.TrimSpace(string(b)))
	}
	if len(b) == 0 {
		return "", errors.New("no answer")
	}
	if code, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 32); err == nil {
		return "", fmt.Errorf("the server refused it (error %d)", code)
	}
	return string(b), nil
}

// withCandidates adds addresses sent after an offer to it (those it doesn't
// have yet), as "a=candidate:" lines.
func withCandidates(sdp string, extra []string) string {
	have := map[string]bool{}
	for _, c := range sdpCandidates(sdp) {
		have[c] = true
	}
	var add strings.Builder
	for _, c := range extra {
		c = strings.TrimPrefix(strings.TrimSpace(c), "a=")
		if c == "" || have[c] || !strings.HasPrefix(c, "candidate:") {
			continue
		}
		have[c] = true
		add.WriteString("a=" + c + "\r\n")
	}
	if add.Len() == 0 {
		return sdp
	}
	if !strings.HasSuffix(sdp, "\n") {
		sdp += "\r\n"
	}
	return sdp + add.String()
}
