// Package consolejoin sets up what consoles on Minecraft 26.70 and later
// need to join a server the console list hands them over to: a domain name
// for this container's home address and a trusted certificate for it.
//
// The owner makes a free DuckDNS name and pastes it with the DuckDNS token.
// The panel then points the name at the container, gets a Let's Encrypt
// certificate through a DNS check (no ports to open), renews it before it
// runs out, and the HTTPS fronts (package signalfront) use it.
package consolejoin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/acme"
)

// renewBefore is how long before it runs out a certificate is renewed.
const renewBefore = 30 * 24 * time.Hour

// retryAfter is how long to wait after a failed attempt before trying again
// on its own (pressing the button tries straight away).
const retryAfter = time.Hour

// Options configure a Manager.
type Options struct {
	DataDir string
	// CertPath and KeyPath are where the certificate and its key go (the
	// files the HTTPS fronts read).
	CertPath, KeyPath string
	// HomeIP is this container's address at home, which the name points at.
	HomeIP func() string
	// ManualHost is CONSOLE_HOSTNAME: set by hand, with a certificate put in
	// place by hand. The panel then leaves both alone.
	ManualHost string
	// Directory is the ACME directory (ACME_DIRECTORY; Let's Encrypt by
	// default). DuckDNSURL is for tests.
	Directory  string
	DuckDNSURL string
	// LookupTXT is for tests; by default the name's DNS servers are asked.
	LookupTXT func(ctx context.Context, name string) ([]string, error)
	Now       func() time.Time
}

// settings are saved in console-joins.json. The token is never sent back to
// the browser.
type settings struct {
	Enabled bool   `json:"enabled"`
	Name    string `json:"name,omitempty"` // full name, e.g. myname.duckdns.org
	Token   string `json:"token,omitempty"`
	Email   string `json:"email,omitempty"`
}

// Status is the card in Settings.
type Status struct {
	// Mode: "off", "duckdns" (set up here) or "manual" (CONSOLE_HOSTNAME).
	Mode     string    `json:"mode"`
	Name     string    `json:"name,omitempty"`
	Email    string    `json:"email,omitempty"`
	TokenSet bool      `json:"tokenSet"`
	HomeIP   string    `json:"homeIP,omitempty"`
	PointsAt []string  `json:"pointsAt,omitempty"` // what the name looks up to from here
	Ready    bool      `json:"ready"`              // consoles are being sent by name
	Expires  time.Time `json:"expires,omitzero"`
	Busy     bool      `json:"busy"`
	Step     string    `json:"step,omitempty"`
	Error    string    `json:"error,omitempty"`
	ErrorAt  time.Time `json:"errorAt,omitzero"`
	Renewed  time.Time `json:"renewed,omitzero"`
}

// Manager keeps the name pointed at home and the certificate current.
type Manager struct {
	o     Options
	duck  *duckDNS
	kick  chan struct{}
	mu    sync.Mutex
	s     settings
	busy  bool
	step  string
	err   string
	errAt time.Time
	// lastIP is what the name was last pointed at, and when.
	lastIP   string
	lastIPAt time.Time
	nextTry  time.Time
	renewed  time.Time
}

// New loads the saved settings.
func New(o Options) *Manager {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Directory == "" {
		o.Directory = acme.LetsEncryptURL
	}
	if o.HomeIP == nil {
		o.HomeIP = func() string { return "" }
	}
	if o.LookupTXT == nil {
		o.LookupTXT = lookupTXTAtSource
	}
	m := &Manager{o: o, duck: newDuckDNS(o.DuckDNSURL), kick: make(chan struct{}, 1)}
	if b, err := os.ReadFile(m.settingsPath()); err == nil {
		if err := json.Unmarshal(b, &m.s); err != nil {
			slog.Warn("console joins: couldn't read the saved settings", "error", err)
		}
	}
	return m
}

func (m *Manager) settingsPath() string { return filepath.Join(m.o.DataDir, "console-joins.json") }

func (m *Manager) save() error {
	b, _ := json.MarshalIndent(m.s, "", "  ")
	return writeFileAtomic(m.settingsPath(), b)
}

// Host is the name consoles at home are sent by, or "" while there's no
// usable certificate for it.
func (m *Manager) Host() string {
	if m.o.ManualHost != "" {
		return m.o.ManualHost
	}
	m.mu.Lock()
	s := m.s
	m.mu.Unlock()
	if !s.Enabled || s.Name == "" {
		return ""
	}
	ci, err := readCertInfo(m.o.CertPath)
	if err != nil || !ci.covers(s.Name) || !m.o.Now().Before(ci.Expires) {
		return ""
	}
	return s.Name
}

// Status describes the setup for the Settings card.
func (m *Manager) Status() Status {
	m.mu.Lock()
	st := Status{Mode: "off", Name: m.s.Name, Email: m.s.Email, TokenSet: m.s.Token != "", HomeIP: m.o.HomeIP(),
		Busy: m.busy, Step: m.step, Error: m.err, ErrorAt: m.errAt, Renewed: m.renewed}
	if m.s.Enabled {
		st.Mode = "duckdns"
	}
	m.mu.Unlock()
	if m.o.ManualHost != "" {
		st.Mode, st.Name, st.Busy, st.Step, st.Error = "manual", m.o.ManualHost, false, "", ""
	}
	if st.Name != "" {
		if ci, err := readCertInfo(m.o.CertPath); err == nil && ci.covers(st.Name) {
			st.Expires = ci.Expires
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		st.PointsAt, _ = net.DefaultResolver.LookupHost(ctx, st.Name)
		cancel()
	}
	st.Ready = m.Host() != ""
	return st
}

// Save sets up (or changes) the DuckDNS name. An empty token keeps the saved
// one. The token is checked by pointing the name at this container straight
// away; the certificate follows in the background.
func (m *Manager) Save(ctx context.Context, name, token, email string) (Status, error) {
	if m.o.ManualHost != "" {
		return m.Status(), errors.New("CONSOLE_HOSTNAME is set on the container, so this is set up by hand; remove that variable to set it up here")
	}
	full, sub, err := normalizeName(name)
	if err != nil {
		return m.Status(), err
	}
	token = strings.TrimSpace(token)
	m.mu.Lock()
	if token == "" {
		token = m.s.Token
	}
	m.mu.Unlock()
	if token == "" {
		return m.Status(), errors.New("paste your DuckDNS token (it's at the top of duckdns.org once you sign in)")
	}
	if !validToken(token) {
		return m.Status(), errors.New("that doesn't look like a DuckDNS token: copy the long code at the top of duckdns.org")
	}
	email = strings.TrimSpace(email)
	if email != "" && (!strings.Contains(email, "@") || strings.ContainsAny(email, " <>")) {
		return m.Status(), errors.New("that email address doesn't look right (it's optional)")
	}
	ip := m.o.HomeIP()
	if ip == "" {
		return m.Status(), errors.New("the panel doesn't know its own home address yet; set LIST_IP on the container")
	}
	if err := m.duck.setIP(ctx, sub, token, ip); err != nil {
		return m.Status(), err
	}
	m.mu.Lock()
	m.s = settings{Enabled: true, Name: full, Token: token, Email: email}
	m.lastIP, m.lastIPAt = ip, m.o.Now()
	m.nextTry, m.err, m.errAt = time.Time{}, "", time.Time{}
	err = m.save()
	m.mu.Unlock()
	if err != nil {
		return m.Status(), err
	}
	slog.Info("console joins set up", "name", full, "homeIP", ip)
	m.Kick()
	return m.Status(), nil
}

// TurnOff stops sending consoles by name and forgets the token. The name
// and certificate files are left (turning it back on reuses a certificate
// that's still good).
func (m *Manager) TurnOff() (Status, error) {
	m.mu.Lock()
	m.s.Enabled, m.s.Token = false, ""
	m.err, m.errAt = "", time.Time{}
	err := m.save()
	m.mu.Unlock()
	slog.Info("console joins turned off")
	return m.Status(), err
}

// Kick runs a check now (point the name, get or renew the certificate).
func (m *Manager) Kick() {
	m.mu.Lock()
	m.nextTry = time.Time{}
	m.mu.Unlock()
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// Run keeps things current until ctx ends: hourly, and when kicked.
func (m *Manager) Run(ctx context.Context) {
	if m.o.ManualHost != "" {
		return
	}
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	m.check(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-m.kick:
		}
		m.check(ctx)
	}
}

func (m *Manager) setStep(s string) {
	m.mu.Lock()
	m.step = s
	m.mu.Unlock()
}

func (m *Manager) fail(err error) {
	m.mu.Lock()
	m.err, m.errAt = err.Error(), m.o.Now()
	m.nextTry = m.o.Now().Add(retryAfter)
	m.mu.Unlock()
	slog.Warn("console joins: certificate", "error", err)
}

// check points the name at home if needed, then gets or renews the
// certificate when it's missing, for another name, or running out.
func (m *Manager) check(ctx context.Context) {
	m.mu.Lock()
	s := m.s
	if !s.Enabled || s.Token == "" || m.busy {
		m.mu.Unlock()
		return
	}
	now := m.o.Now()
	ip := m.o.HomeIP()
	pointIP := ip != "" && (ip != m.lastIP || now.Sub(m.lastIPAt) > 24*time.Hour)
	waiting := now.Before(m.nextTry)
	m.busy = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.busy, m.step = false, ""
		m.mu.Unlock()
	}()

	_, sub, err := normalizeName(s.Name)
	if err != nil {
		m.fail(err)
		return
	}
	if pointIP {
		m.setStep("Pointing " + s.Name + " at " + ip)
		if err := m.duck.setIP(ctx, sub, s.Token, ip); err != nil {
			slog.Warn("console joins: couldn't update DuckDNS", "name", s.Name, "error", err)
		} else {
			m.mu.Lock()
			m.lastIP, m.lastIPAt = ip, now
			m.mu.Unlock()
		}
	}

	ci, err := readCertInfo(m.o.CertPath)
	if err == nil && ci.covers(s.Name) && now.Add(renewBefore).Before(ci.Expires) {
		return // good for more than a month
	}
	if waiting {
		return
	}
	is := &issuer{
		directory: m.o.Directory,
		keyPath:   filepath.Join(filepath.Dir(m.o.CertPath), "acme-account.pem"),
		email:     s.Email,
		publish:   func(ctx context.Context, v string) error { return m.duck.setTXT(ctx, sub, s.Token, v) },
		unpublish: func(ctx context.Context) error { return m.duck.clearTXT(ctx, sub, s.Token) },
		propagated: func(ctx context.Context, name, value string) {
			waitForTXT(ctx, m.o.LookupTXT, name, value, 2*time.Minute)
		},
		step: m.setStep,
	}
	octx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	slog.Info("console joins: getting a certificate", "name", s.Name)
	chain, key, err := is.obtain(octx, s.Name)
	if err != nil {
		m.fail(err)
		return
	}
	// The key first, then the chain: the fronts reload once both changed.
	if err := writeFileAtomic(m.o.KeyPath, key); err != nil {
		m.fail(err)
		return
	}
	if err := writeFileAtomic(m.o.CertPath, chain); err != nil {
		m.fail(err)
		return
	}
	m.mu.Lock()
	m.err, m.errAt, m.renewed = "", time.Time{}, m.o.Now()
	m.mu.Unlock()
	if ci, err := readCertInfo(m.o.CertPath); err == nil {
		slog.Info("console joins: certificate ready", "name", s.Name, "expires", ci.Expires.Format("2006-01-02"))
	}
}

// waitForTXT waits until name's TXT records include value, or limit passes.
func waitForTXT(ctx context.Context, lookup func(context.Context, string) ([]string, error), name, value string, limit time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		lctx, lcancel := context.WithTimeout(ctx, 5*time.Second)
		vals, _ := lookup(lctx, name)
		lcancel()
		for _, v := range vals {
			if v == value {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

// lookupTXTAtSource asks DuckDNS's own DNS servers, which is what Let's
// Encrypt does, so a cached answer elsewhere doesn't matter.
func lookupTXTAtSource(ctx context.Context, name string) ([]string, error) {
	r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, "ns1.duckdns.org:53")
	}}
	vals, err := r.LookupTXT(ctx, name)
	if err != nil {
		return net.DefaultResolver.LookupTXT(ctx, name)
	}
	return vals, nil
}
