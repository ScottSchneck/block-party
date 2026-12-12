package serverlist

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net"
	"sync"
	"time"

	"github.com/df-mc/go-nethernet/discovery"
)

// Servers shown under LAN Games on their own. Each answers LAN searches and
// joins itself, the way a world hosted on a console does, so consoles join
// it the LAN way: no hand-over, no certificate, and no Microsoft account
// when the server's sign-in check is off. Its LAN socket is on a private
// port (servers/lanvisible.go) because port 7551 is the list's; the list
// passes consoles' packets to it there and its packets back, unchanged. The
// game itself then goes straight between the console and the server.

// lanServersInterval is how often each server is asked for its LAN Games
// entry, and the shown servers are brought up to date.
const lanServersInterval = 2 * time.Second

// lanServerFresh is how long a server's entry is shown after its last
// answer: a server that stops answering (stopped, hung) drops off.
const lanServerFresh = 3 * lanServersInterval

// runLANServers keeps a lanServer for each running server shown under LAN
// Games, until ctx ends.
func runLANServers(ctx context.Context, cfg *Config, mux *lanMux) {
	if cfg.PanelServers == nil {
		return
	}
	shown := map[int]*lanServer{} // by private LAN port
	t := time.NewTicker(lanServersInterval)
	defer t.Stop()
	defer func() {
		for _, s := range shown {
			s.close()
		}
	}()
	for {
		want := map[int]PanelServer{}
		for _, p := range cfg.PanelServers() {
			if p.LANPort > 0 && p.Running && p.NetherNetPort == 0 {
				want[p.LANPort] = p
			}
		}
		for port, s := range shown {
			if _, ok := want[port]; !ok {
				s.close()
				delete(shown, port)
			}
		}
		for port, p := range want {
			s := shown[port]
			if s == nil {
				var err error
				if s, err = newLANServer(mux, p.Name, port); err != nil {
					slog.Warn("LAN Games: can't reach a server's LAN socket", "server", p.Name, "error", err)
					continue
				}
				shown[port] = s
			}
			s.search()
		}
		select {
		case <-ctx.Done():
			return
		case <-mux.closed:
			return
		case <-t.C:
		}
	}
}

// lanServer is the list's line to one server's own LAN socket.
type lanServer struct {
	mux  *lanMux
	name string // as in the panel; set before listen starts, read-only after
	conn *net.UDPConn
	dst  *net.UDPAddr
	me   uint64 // the network ID the list searches with

	mu         sync.Mutex
	id         uint64 // the server's network ID, from its answers
	answer     []byte // its last answer to a search, as sent
	answeredAt time.Time
	logged     bool
}

func newLANServer(mux *lanMux, name string, port int) (*lanServer, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	s := &lanServer{mux: mux, name: name, conn: conn, dst: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}, me: rand.Uint64() | 1}
	go s.listen()
	return s, nil
}

// search asks the server for its LAN Games entry.
func (s *lanServer) search() {
	_, _ = s.conn.WriteToUDP(discovery.Marshal(&discovery.RequestPacket{}, s.me), s.dst)
}

// response is the server's entry, as it sent it, while it's fresh.
func (s *lanServer) response() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.answer == nil || time.Since(s.answeredAt) > lanServerFresh {
		return nil
	}
	return s.answer
}

// toServer passes a console's packet to the server.
func (s *lanServer) toServer(b []byte) {
	if _, err := s.conn.WriteToUDP(b, s.dst); err != nil {
		slog.Debug("LAN Games: couldn't pass a packet to a server", "server", s.name, "error", err)
	}
}

// listen takes the server's packets: its entry, and its messages to
// consoles, which go on to them unchanged.
func (s *lanServer) listen() {
	b := make([]byte, 65535)
	for {
		n, from, err := s.conn.ReadFromUDP(b)
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				slog.Debug("LAN Games: server socket", "server", s.name, "error", err)
			}
			return
		}
		if !from.IP.Equal(s.dst.IP) || from.Port != s.dst.Port {
			continue
		}
		data := bytes.Clone(b[:n])
		pk, sender, err := discovery.Unmarshal(data)
		if err != nil {
			slog.Debug("LAN Games: bad packet from a server", "server", s.name, "error", err)
			continue
		}
		var to uint64
		switch pk := pk.(type) {
		case *discovery.ResponsePacket:
			s.answered(sender, s.named(pk, sender, data))
			continue
		case *discovery.MessagePacket:
			to = pk.RecipientID
		case *discovery.ReliablePacket:
			to = pk.RecipientID
		case *discovery.AcknowledgementPacket:
			to = pk.RecipientID
		default:
			continue
		}
		if to == s.me {
			continue
		}
		addr := s.mux.peerAddr(to)
		if addr == nil {
			slog.Debug("LAN Games: a server's message for a console that's gone", "server", s.name, "to", to)
			continue
		}
		_, _ = s.mux.conn.WriteTo(data, addr)
	}
}

// named puts the server's name from the panel on the top line of its entry,
// where the game shows the world's name ("Bedrock level" unless someone
// renamed it). The line under it, the server's own name setting, stays.
// If the entry has anything this panel doesn't know how to write back
// exactly (a newer game's format), it's passed on as it came.
func (s *lanServer) named(pk *discovery.ResponsePacket, sender uint64, data []byte) []byte {
	var d discovery.ServerData
	if err := d.UnmarshalBinary(pk.ApplicationData); err != nil {
		return data
	}
	if same, err := d.MarshalBinary(); err != nil || !bytes.Equal(same, pk.ApplicationData) {
		return data
	}
	if d.LevelName == s.name {
		return data
	}
	d.LevelName = s.name
	b, err := d.MarshalBinary()
	if err != nil {
		return data
	}
	return discovery.Marshal(&discovery.ResponsePacket{ApplicationData: b}, sender)
}

// answered records the server's entry and its network ID, so consoles'
// packets for it come here.
func (s *lanServer) answered(id uint64, data []byte) {
	s.mu.Lock()
	old := s.id
	s.id, s.answer, s.answeredAt = id, data, time.Now()
	first := !s.logged
	s.logged = true
	s.mu.Unlock()
	s.mux.mu.Lock()
	if old != 0 && old != id && s.mux.remotes[old] == s {
		delete(s.mux.remotes, old)
	}
	s.mux.remotes[id] = s
	s.mux.mu.Unlock()
	if first {
		slog.Info("LAN Games: server shown on its own", "server", s.name, "networkID", id)
	}
}

func (s *lanServer) close() {
	_ = s.conn.Close()
	s.mu.Lock()
	id := s.id
	s.mu.Unlock()
	s.mux.mu.Lock()
	if s.mux.remotes[id] == s {
		delete(s.mux.remotes, id)
	}
	s.mux.mu.Unlock()
	slog.Info("LAN Games: server no longer shown on its own", "server", s.name)
}
