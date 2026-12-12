package serverlist

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/df-mc/go-nethernet"
	"github.com/df-mc/go-nethernet/discovery"
)

// Several worlds under LAN Games from one port. Consoles find LAN games by
// broadcasting on UDP 7551, and only one socket on the host can have that
// port. go-nethernet's discovery.Listener announces one world per socket,
// so the list (and each server shown under LAN Games on its own) shares this
// one: every world has its own network ID and card, consoles' requests get a
// response for each, and their signals are routed by the recipient ID in
// the packet. The packets themselves are go-nethernet's (Marshal,
// Unmarshal), and the reliable delivery 26.70 consoles use follows its
// discovery.Listener: acknowledge each ReliablePacket, ignore repeats,
// repeat our own until acknowledged.

// lanMux owns the LAN discovery socket.
type lanMux struct {
	conn net.PacketConn
	log  *slog.Logger

	mu      sync.Mutex
	worlds  map[uint64]*lanWorld
	remotes map[uint64]*lanServer // game servers answering for themselves, by their network ID
	peers   map[uint64]lanPeer

	nonce    uint64
	sequence atomic.Uint64
	pending  sync.Map // lanReliableKey -> struct{}: sent, not yet acknowledged
	received map[lanReliableKey]time.Time

	closed chan struct{}
	once   sync.Once
}

// lanPeer is where a console's packets came from, and whether it uses
// reliable packets (26.70 and later).
type lanPeer struct {
	addr     net.Addr
	reliable bool
	t        time.Time
}

type lanReliableKey struct {
	peer, nonce, sequence uint64
}

// lanPeerLifetime is how long a console's address is kept after its last
// packet, as vanilla does.
const lanPeerLifetime = time.Minute

// lanResendDelays are vanilla's waits before each repeat of an
// unacknowledged reliable packet.
var lanResendDelays = [...]time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond,
	500 * time.Millisecond, 500 * time.Millisecond, 500 * time.Millisecond, 500 * time.Millisecond}

// listenLANMux binds the discovery socket at addr (":7551").
func listenLANMux(addr string, log *slog.Logger) (*lanMux, error) {
	conn, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, err
	}
	m := &lanMux{conn: conn, log: log, worlds: map[uint64]*lanWorld{}, remotes: map[uint64]*lanServer{}, peers: map[uint64]lanPeer{},
		nonce: rand.Uint64(), received: map[lanReliableKey]time.Time{}, closed: make(chan struct{})}
	go m.listen()
	return m, nil
}

// world adds a world with a new network ID. Close it to remove it.
func (m *lanMux) world() *lanWorld {
	w := &lanWorld{m: m, notifiers: map[uint32]nethernet.Notifier{}, closed: make(chan struct{})}
	m.mu.Lock()
	for {
		w.id = rand.Uint64()
		if _, taken := m.worlds[w.id]; !taken && w.id != 0 {
			break
		}
	}
	m.worlds[w.id] = w
	m.mu.Unlock()
	return w
}

func (m *lanMux) Close() error {
	var err error
	m.once.Do(func() {
		close(m.closed)
		err = m.conn.Close()
		m.mu.Lock()
		ws := worldList(m.worlds)
		m.mu.Unlock()
		for _, w := range ws {
			w.Close()
		}
	})
	return err
}

func worldList(ws map[uint64]*lanWorld) []*lanWorld {
	out := make([]*lanWorld, 0, len(ws))
	for _, w := range ws {
		out = append(out, w)
	}
	return out
}

func (m *lanMux) listen() {
	b := make([]byte, 65535)
	for {
		n, addr, err := m.conn.ReadFrom(b)
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				m.log.Error("LAN discovery socket", "error", err)
			}
			_ = m.Close()
			return
		}
		if err := m.handle(b[:n], addr); err != nil {
			m.log.Debug("LAN discovery packet", "from", addr, "error", err)
		}
	}
}

func (m *lanMux) write(pk discovery.Packet, from uint64, addr net.Addr) error {
	_, err := m.conn.WriteTo(discovery.Marshal(pk, from), addr)
	return err
}

func (m *lanMux) handle(data []byte, addr net.Addr) error {
	pk, sender, err := discovery.Unmarshal(data)
	if err != nil {
		return err
	}
	m.mu.Lock()
	if _, ours := m.worlds[sender]; ours {
		m.mu.Unlock()
		return nil
	}
	if _, request := pk.(*discovery.RequestPacket); !request && sender != 0 {
		now := time.Now()
		maps.DeleteFunc(m.peers, func(_ uint64, p lanPeer) bool { return now.Sub(p.t) >= lanPeerLifetime })
		p := m.peers[sender]
		p.addr, p.t = addr, now
		switch pk.(type) {
		case *discovery.ReliablePacket, *discovery.AcknowledgementPacket:
			p.reliable = true
		}
		m.peers[sender] = p
	}
	// Packets for a game server answering for itself go to it unchanged:
	// it acknowledges, repeats and answers them itself.
	var remote *lanServer
	switch pk := pk.(type) {
	case *discovery.MessagePacket:
		remote = m.remotes[pk.RecipientID]
	case *discovery.ReliablePacket:
		remote = m.remotes[pk.RecipientID]
	case *discovery.AcknowledgementPacket:
		remote = m.remotes[pk.RecipientID]
	}
	m.mu.Unlock()
	if remote != nil {
		remote.toServer(data)
		return nil
	}

	switch pk := pk.(type) {
	case *discovery.RequestPacket:
		m.mu.Lock()
		ws := worldList(m.worlds)
		rs := make([]*lanServer, 0, len(m.remotes))
		for _, r := range m.remotes {
			rs = append(rs, r)
		}
		m.mu.Unlock()
		for _, w := range ws {
			if d := w.pong.Load(); d != nil {
				if err := m.write(&discovery.ResponsePacket{ApplicationData: *d}, w.id, addr); err != nil {
					return fmt.Errorf("response: %w", err)
				}
			}
		}
		for _, r := range rs {
			if b := r.response(); b != nil {
				_, _ = m.conn.WriteTo(b, addr)
			}
		}
	case *discovery.MessagePacket:
		m.deliver(pk, sender)
	case *discovery.ReliablePacket:
		if pk.SenderID != sender || pk.Sequence == 0 {
			return fmt.Errorf("bad reliable packet from %d", sender)
		}
		m.mu.Lock()
		_, ours := m.worlds[pk.RecipientID]
		m.mu.Unlock()
		if !ours {
			return nil
		}
		_ = m.write(&discovery.AcknowledgementPacket{RecipientID: sender, Nonce: pk.Nonce, Sequence: pk.Sequence}, pk.RecipientID, addr)
		if m.firstTime(lanReliableKey{peer: sender, nonce: pk.Nonce, sequence: pk.Sequence}) {
			msg := pk.Message
			msg.RecipientID = pk.RecipientID
			m.deliver(&msg, sender)
		}
	case *discovery.AcknowledgementPacket:
		m.pending.Delete(lanReliableKey{peer: sender, nonce: pk.Nonce, sequence: pk.Sequence})
	}
	return nil
}

// firstTime remembers a reliable packet and reports whether it's new.
func (m *lanMux) firstTime(k lanReliableKey) bool {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	maps.DeleteFunc(m.received, func(_ lanReliableKey, t time.Time) bool { return now.Sub(t) > 15*time.Second })
	if _, seen := m.received[k]; seen {
		return false
	}
	if len(m.received) >= 1024 {
		clear(m.received)
	}
	m.received[k] = now
	return true
}

// deliver hands a console's signal to the world it's for.
func (m *lanMux) deliver(pk *discovery.MessagePacket, sender uint64) {
	m.mu.Lock()
	w := m.worlds[pk.RecipientID]
	m.mu.Unlock()
	if w == nil || pk.Data == "" || pk.Data == "Ping" {
		return
	}
	sig := &nethernet.Signal{}
	if err := sig.UnmarshalText([]byte(pk.Data)); err != nil {
		m.log.Debug("LAN discovery: bad signal", "error", err)
		return
	}
	sig.NetworkID = strconv.FormatUint(sender, 10)
	w.notify(sig)
}

// peerAddr is where a console's packets come from, if it's been heard from
// lately.
func (m *lanMux) peerAddr(id uint64) net.Addr {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.peers[id]
	if !ok || time.Since(p.t) >= lanPeerLifetime {
		return nil
	}
	return p.addr
}

// send sends a world's signal to a console: reliably (repeated until
// acknowledged) to a 26.70+ console, as one message to an older one.
func (m *lanMux) send(from uint64, sig *nethernet.Signal) error {
	to, err := strconv.ParseUint(sig.NetworkID, 10, 64)
	if err != nil {
		return fmt.Errorf("network ID: %w", err)
	}
	m.mu.Lock()
	p, ok := m.peers[to]
	if ok && time.Since(p.t) >= lanPeerLifetime {
		ok = false
	}
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("no address for network ID %d", to)
	}
	msg := &discovery.MessagePacket{RecipientID: to, Data: sig.String()}
	if !p.reliable {
		return m.write(msg, from, p.addr)
	}
	k := lanReliableKey{peer: to, nonce: m.nonce, sequence: m.sequence.Add(1)}
	b := discovery.Marshal(&discovery.ReliablePacket{RecipientID: to, Nonce: k.nonce, Sequence: k.sequence, SenderID: from, Message: *msg}, from)
	m.pending.Store(k, struct{}{})
	if _, err := m.conn.WriteTo(b, p.addr); err != nil {
		m.pending.Delete(k)
		return err
	}
	go func() {
		defer m.pending.Delete(k)
		for _, d := range lanResendDelays {
			select {
			case <-m.closed:
				return
			case <-time.After(d):
			}
			if _, waiting := m.pending.Load(k); !waiting {
				return
			}
			_, _ = m.conn.WriteTo(b, p.addr)
		}
	}()
	return nil
}

// lanWorld is one world under LAN Games: its card and its signaling
// (nethernet.Signaling).
type lanWorld struct {
	m    *lanMux
	id   uint64
	pong atomic.Pointer[[]byte]

	mu        sync.Mutex
	notifiers map[uint32]nethernet.Notifier
	next      uint32
	closed    chan struct{}
	once      sync.Once
}

// ServerData sets the world's card.
func (w *lanWorld) ServerData(d *discovery.ServerData) {
	b, err := d.MarshalBinary()
	if err != nil {
		w.m.log.Error("LAN card", "error", err)
		return
	}
	w.pong.Store(&b)
}

// PongData is ignored: a world's card is set with ServerData.
func (w *lanWorld) PongData([]byte) {}

func (w *lanWorld) Signal(ctx context.Context, sig *nethernet.Signal) error {
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-w.closed:
		return net.ErrClosed
	default:
	}
	return w.m.send(w.id, sig)
}

func (w *lanWorld) Notify(n nethernet.Notifier) func() {
	w.mu.Lock()
	i := w.next
	w.next++
	w.notifiers[i] = n
	w.mu.Unlock()
	return sync.OnceFunc(func() {
		w.mu.Lock()
		delete(w.notifiers, i)
		w.mu.Unlock()
	})
}

func (w *lanWorld) notify(sig *nethernet.Signal) {
	w.mu.Lock()
	ns := make([]nethernet.Notifier, 0, len(w.notifiers))
	for _, n := range w.notifiers {
		ns = append(ns, n)
	}
	w.mu.Unlock()
	for _, n := range ns {
		_ = n.NotifySignal(sig)
	}
}

func (w *lanWorld) Context() context.Context { return lanWorldContext{w.closed} }

func (w *lanWorld) Credentials(context.Context) (*nethernet.Credentials, error) {
	select {
	case <-w.closed:
		return nil, net.ErrClosed
	default:
		return nil, nil
	}
}

func (w *lanWorld) NetworkID() string { return strconv.FormatUint(w.id, 10) }

// Close takes the world off LAN Games.
func (w *lanWorld) Close() {
	w.once.Do(func() {
		close(w.closed)
		w.m.mu.Lock()
		delete(w.m.worlds, w.id)
		w.m.mu.Unlock()
		w.mu.Lock()
		clear(w.notifiers)
		w.mu.Unlock()
	})
}

type lanWorldContext struct{ closed <-chan struct{} }

func (lanWorldContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c lanWorldContext) Done() <-chan struct{}     { return c.closed }
func (c lanWorldContext) Err() error {
	select {
	case <-c.closed:
		return net.ErrClosed
	default:
		return nil
	}
}
func (lanWorldContext) Value(any) any { return nil }
