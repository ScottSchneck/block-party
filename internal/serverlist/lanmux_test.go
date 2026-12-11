package serverlist

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/df-mc/go-nethernet"
	"github.com/df-mc/go-nethernet/discovery"
	"github.com/df-mc/go-nethernet/endpoint"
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

// fakeBDS is a server with the join endpoint a Bedrock Dedicated Server has:
// go-nethernet's HTTP handler in front of a NetherNet listener. It records
// the offers it gets.
type fakeBDS struct {
	l      *nethernet.Listener
	srv    *httptest.Server
	mu     sync.Mutex
	offers []string
}

func newFakeBDS(t *testing.T) *fakeBDS {
	t.Helper()
	h := endpoint.HandlerConfig{}.New()
	f := &fakeBDS{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.offers = append(f.offers, string(b))
			f.mu.Unlock()
			r.Body = io.NopCloser(strings.NewReader(string(b)))
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(f.srv.Close)
	l, err := nethernet.ListenConfig{DisableTrickleICE: true, AllowAnonymous: true}.Listen(h)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	f.l = l
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = c.Write([]byte("hello from the server")) }()
		}
	}()
	return f
}

// A server shown on its own under LAN Games: a console that picks it gets
// connected to the server itself, through the server's join endpoint.
func TestLANRelayJoinsTheServer(t *testing.T) {
	bds := newFakeBDS(t)
	mux, err := listenLANMux("127.0.0.1:0", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer mux.Close()
	r := newLANRelay(mux, "Family World", 19144, &Config{ListName: "Family Servers"})
	r.base = bds.srv.URL
	defer r.close()
	r.card(2)

	c := lanConsole(t, mux)
	cards := waitCards(t, c, 1)
	card := cards[r.w.id]
	if card.LevelName != "Family World" || card.ServerName != "Family Servers" || card.PlayerCount != 2 ||
		card.ConnectionType != 4 || card.Version == "" || card.Nonce == "" {
		t.Errorf("card: %+v", card)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// Like a console: no identity, addresses sent after the offer.
	conn, err := nethernet.Dialer{AllowIdentitylessServer: true}.DialContext(ctx, r.w.NetworkID(), c)
	if err != nil {
		t.Fatalf("joining the server through LAN Games: %v", err)
	}
	defer conn.Close()
	b := make([]byte, 64)
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	n, err := conn.Read(b)
	if err != nil || string(b[:n]) != "hello from the server" {
		t.Fatalf("read from the server: %q, %v", b[:n], err)
	}
	bds.mu.Lock()
	defer bds.mu.Unlock()
	if len(bds.offers) != 1 || !strings.Contains(bds.offers[0], "a=candidate:") {
		t.Errorf("offers the server got: %q", bds.offers)
	}
}

// A server that's down: the console is told, not left waiting.
func TestLANRelayServerDown(t *testing.T) {
	mux, err := listenLANMux("127.0.0.1:0", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer mux.Close()
	r := newLANRelay(mux, "Family World", 19144, &Config{ListName: "Family Servers"})
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	r.base = "http://" + ln.Addr().String()
	ln.Close() // nothing listening there now
	defer r.close()
	r.card(0)
	c := lanConsole(t, mux)
	waitCards(t, c, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	_, err = nethernet.Dialer{AllowIdentitylessServer: true}.DialContext(ctx, r.w.NetworkID(), c)
	if err == nil {
		t.Fatal("joined a server that's down")
	}
	if time.Since(start) > 8*time.Second {
		t.Errorf("took %s to give up", time.Since(start))
	}
}

func TestWithCandidates(t *testing.T) {
	sdp := "v=0\r\na=candidate:1 1 udp 1 192.168.1.20 5000 typ host\r\n"
	got := withCandidates(sdp, []string{"candidate:1 1 udp 1 192.168.1.20 5000 typ host", "a=candidate:2 1 udp 1 192.168.1.20 5001 typ host", "junk"})
	want := sdp + "a=candidate:2 1 udp 1 192.168.1.20 5001 typ host\r\n"
	if got != want {
		t.Errorf("got %q", got)
	}
	if withCandidates(sdp, nil) != sdp {
		t.Error("changed with nothing to add")
	}
}

// The relay's join goes where the server's join endpoint is.
func TestLANRelayBase(t *testing.T) {
	mux, err := listenLANMux("127.0.0.1:0", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer mux.Close()
	r := newLANRelay(mux, "x", 19144, &Config{})
	defer r.close()
	if r.base != "http://127.0.0.1:"+strconv.Itoa(19144) {
		t.Errorf("base %q", r.base)
	}
}
