package serverlist

import (
	"context"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/df-mc/go-nethernet"
	"github.com/df-mc/go-nethernet/discovery"
)

// lanConsole is a stand-in console: go-nethernet's own LAN discovery client,
// searching this machine's mux instead of broadcasting.
func lanConsole(t *testing.T, mux *lanMux) *discovery.Listener {
	t.Helper()
	c, err := discovery.ListenConfig{BroadcastAddress: mux.conn.LocalAddr().(*net.UDPAddr), Log: slog.Default()}.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// waitCards waits until the console has found n games under LAN Games.
func waitCards(t *testing.T, c *discovery.Listener, n int) map[uint64]discovery.ServerData {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		cards := map[uint64]discovery.ServerData{}
		for id, b := range c.Responses() {
			var d discovery.ServerData
			if err := d.UnmarshalBinary(b); err == nil {
				cards[id] = d
			}
		}
		if len(cards) == n {
			return cards
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("the console didn't find %d games under LAN Games", n)
	return nil
}

// One socket answers a LAN search with a card for each world, and takes
// worlds off again when they close.
func TestLANMuxShowsEachWorld(t *testing.T) {
	mux, err := listenLANMux("127.0.0.1:0", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer mux.Close()
	a, b := mux.world(), mux.world()
	a.ServerData(&discovery.ServerData{LevelName: "Family Servers", ConnectionType: 4})
	b.ServerData(&discovery.ServerData{LevelName: "Family World", ConnectionType: 4})
	c := lanConsole(t, mux)
	cards := waitCards(t, c, 2)
	if cards[a.id].LevelName != "Family Servers" || cards[b.id].LevelName != "Family World" {
		t.Errorf("cards: %+v", cards)
	}
	b.Close()
	time.Sleep(2500 * time.Millisecond) // the console forgets games not heard from
	if cards := waitCards(t, c, 1); cards[a.id].LevelName != "Family Servers" {
		t.Errorf("after closing one: %+v", cards)
	}
}

// A console's signals reach the world it picked, and that world's replies
// reach the console, reliably as 26.70 consoles expect (the console here is
// go-nethernet's discovery client, which speaks that).
func TestLANMuxRoutesSignals(t *testing.T) {
	mux, err := listenLANMux("127.0.0.1:0", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer mux.Close()
	a, b := mux.world(), mux.world()
	a.ServerData(&discovery.ServerData{LevelName: "A"})
	b.ServerData(&discovery.ServerData{LevelName: "B"})
	got := make(chan *nethernet.Signal, 4)
	b.Notify(notifierFunc(func(s *nethernet.Signal) { got <- s }))
	a.Notify(notifierFunc(func(s *nethernet.Signal) { t.Errorf("world A got %v", s) }))

	c := lanConsole(t, mux)
	waitCards(t, c, 2)
	replies := make(chan *nethernet.Signal, 4)
	c.Notify(notifierFunc(func(s *nethernet.Signal) { replies <- s }))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Signal(ctx, &nethernet.Signal{Type: nethernet.SignalTypeOffer, ConnectionID: 7, Data: "v=0", NetworkID: b.NetworkID()}); err != nil {
		t.Fatal(err)
	}
	var in *nethernet.Signal
	select {
	case in = <-got:
	case <-ctx.Done():
		t.Fatal("world B didn't get the console's signal")
	}
	if in.Type != nethernet.SignalTypeOffer || in.ConnectionID != 7 || in.NetworkID != c.NetworkID() {
		t.Errorf("signal at world B: %+v", in)
	}
	if err := b.Signal(ctx, &nethernet.Signal{Type: nethernet.SignalTypeAnswer, ConnectionID: 7, Data: "v=0 answer", NetworkID: in.NetworkID}); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-replies:
		if r.Type != nethernet.SignalTypeAnswer || r.Data != "v=0 answer" || r.NetworkID != b.NetworkID() {
			t.Errorf("reply at the console: %+v", r)
		}
	case <-ctx.Done():
		t.Fatal("the console didn't get world B's answer")
	}
	// Acknowledged, so not sent again.
	time.Sleep(300 * time.Millisecond)
	n := 0
	mux.pending.Range(func(any, any) bool { n++; return true })
	if n != 0 {
		t.Errorf("%d reliable packets still waiting for an acknowledgement", n)
	}
	select {
	case r := <-replies:
		t.Errorf("answer delivered twice: %+v", r)
	default:
	}
}

type notifierFunc func(*nethernet.Signal)

func (f notifierFunc) NotifySignal(s *nethernet.Signal) bool { f(s); return true }

// lanGameServer is a stand-in for a game server answering LAN Games itself
// on a private port, as the LAN helper leaves it: go-nethernet's own LAN
// server, which follows the game's. It takes connections without any
// sign-in proof, as LAN joins have none.
func lanGameServer(t *testing.T, name string) (port int, d *discovery.Listener) {
	t.Helper()
	free, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	port = free.LocalAddr().(*net.UDPAddr).Port
	free.Close()
	d, err := discovery.ListenConfig{BroadcastAddress: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9}}.Listen(net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	// As a Bedrock server's entry: the world's name on top, its own name
	// setting under it.
	d.ServerData(&discovery.ServerData{LevelName: "Bedrock level", ServerName: name + "'s world", ConnectionType: 4, MaxPlayerCount: 10})
	l, err := nethernet.ListenConfig{AllowAnonymous: true}.Listen(d)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = c.Write([]byte("hello from " + name)) }()
		}
	}()
	return port, d
}

// A server shown under LAN Games on its own: consoles find it next to the
// list, and a console that picks it joins it the LAN way, with no sign-in
// proof, through the list's port 7551.
func TestLANServersJoin(t *testing.T) {
	mux, err := listenLANMux("127.0.0.1:0", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer mux.Close()
	list := mux.world()
	list.ServerData(&discovery.ServerData{LevelName: "Family Servers", ConnectionType: 4})

	portA, _ := lanGameServer(t, "Family World")
	portB, _ := lanGameServer(t, "Creative")
	running := true
	var mu sync.Mutex
	cfg := &Config{PanelServers: func() []PanelServer {
		mu.Lock()
		defer mu.Unlock()
		return []PanelServer{
			{Name: "Family World", Port: 19140, Running: running, LANPort: portA, LANVisible: true},
			{Name: "Creative", Port: 19142, Running: true, LANPort: portB, LANVisible: true},
			{Name: "Not shown", Port: 19144, Running: true},
		}
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runLANServers(ctx, cfg, mux)

	c := lanConsole(t, mux)
	cards := waitCards(t, c, 3)
	var familyID uint64
	names := map[string]bool{}
	for id, d := range cards {
		names[d.LevelName] = true
		if d.LevelName == "Family World" {
			familyID = id
		}
	}
	if !names["Family Servers"] || !names["Family World"] || !names["Creative"] {
		t.Fatalf("under LAN Games: %v (want each server's name from the panel on top)", names)
	}
	for _, d := range cards {
		if d.LevelName == "Creative" && d.ServerName != "Creative's world" {
			t.Errorf("the line under the name changed: %q", d.ServerName)
		}
	}

	dctx, dcancel := context.WithTimeout(ctx, 20*time.Second)
	defer dcancel()
	// No identity, as a console picking a LAN game sends none.
	conn, err := nethernet.Dialer{AllowIdentitylessServer: true}.DialContext(dctx, strconv.FormatUint(familyID, 10), c)
	if err != nil {
		t.Fatalf("joining a server shown under LAN Games: %v", err)
	}
	defer conn.Close()
	b := make([]byte, 64)
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	n, err := conn.Read(b)
	if err != nil || string(b[:n]) != "hello from Family World" {
		t.Fatalf("read: %q, %v", b[:n], err)
	}

	// Stopped: it leaves LAN Games; the others stay.
	mu.Lock()
	running = false
	mu.Unlock()
	time.Sleep(lanServersInterval + 500*time.Millisecond)
	time.Sleep(2500 * time.Millisecond) // the console forgets games not heard from
	cards = waitCards(t, c, 2)
	for _, d := range cards {
		if d.LevelName == "Family World" {
			t.Error("still shown after stopping")
		}
	}
}

// A server that stops answering (hung, or its socket didn't move) isn't
// shown: no stale entry for consoles to fail on.
func TestLANServersNoAnswer(t *testing.T) {
	mux, err := listenLANMux("127.0.0.1:0", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer mux.Close()
	mux.world().ServerData(&discovery.ServerData{LevelName: "Family Servers"})
	silent, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer silent.Close()
	cfg := &Config{PanelServers: func() []PanelServer {
		return []PanelServer{{Name: "Family World", Running: true, LANPort: silent.LocalAddr().(*net.UDPAddr).Port, LANVisible: true}}
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runLANServers(ctx, cfg, mux)
	c := lanConsole(t, mux)
	waitCards(t, c, 1)
	time.Sleep(3 * time.Second)
	if n := len(c.Responses()); n != 1 {
		t.Errorf("%d games under LAN Games, want just the list", n)
	}
}
