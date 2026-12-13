package servers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Geyser's config as Geyser writes it (Configurate, block style, indent 2),
// trimmed to what matters here: a top-level "bedrock" section that also has
// a "signaling" part, and the advanced → bedrock setting.
const geyserConfigSample = `# Geyser config
bedrock:
  # The IP address that Geyser will bind on.
  address: 0.0.0.0
  port: 19132
  signaling:
    mode: builtin
advanced:
  # Comment on the bedrock part
  bedrock:
    haproxy-protocol-whitelisted-ips: []
    # A list of reverse proxy addresses in front of built-in signaling.
    signaling-trusted-proxies: []
    # The next setting's comment.
    validate-bedrock-login: true
config-version: 12
`

func TestTrustPanelInGeyserConfig(t *testing.T) {
	cases := []struct {
		name, in, wantLine string
		wantRest           []string // lines that must still be there
	}{
		{"empty", geyserConfigSample, `    signaling-trusted-proxies: ["127.0.0.1"]`,
			[]string{"    # The next setting's comment.", "    validate-bedrock-login: true", "    haproxy-protocol-whitelisted-ips: []", "  port: 19132"}},
		{"block list kept", strings.Replace(geyserConfigSample, "    signaling-trusted-proxies: []\n",
			"    signaling-trusted-proxies:\n    - 203.0.113.9\n    - \"198.51.100.0/24\"\n", 1),
			`    signaling-trusted-proxies: ["203.0.113.9", "198.51.100.0/24", "127.0.0.1"]`,
			[]string{"    # The next setting's comment.", "    validate-bedrock-login: true"}},
		{"indented block list", strings.Replace(geyserConfigSample, "    signaling-trusted-proxies: []\n",
			"    signaling-trusted-proxies:\n      - 203.0.113.9\n", 1),
			`    signaling-trusted-proxies: ["203.0.113.9", "127.0.0.1"]`, []string{"    validate-bedrock-login: true"}},
		{"flow list kept", strings.Replace(geyserConfigSample, "signaling-trusted-proxies: []", `signaling-trusted-proxies: ["203.0.113.9"]`, 1),
			`    signaling-trusted-proxies: ["203.0.113.9", "127.0.0.1"]`, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yml")
			if err := os.WriteFile(path, []byte(c.in), 0o600); err != nil {
				t.Fatal(err)
			}
			ok, err := trustPanelInGeyserConfig(path)
			if !ok || err != nil {
				t.Fatalf("%v %v", ok, err)
			}
			got := readFile(t, path)
			lines := strings.Split(got, "\n")
			if !containsString(lines, c.wantLine) {
				t.Errorf("no %q in:\n%s", c.wantLine, got)
			}
			for _, l := range c.wantRest {
				if !containsString(lines, l) {
					t.Errorf("lost %q:\n%s", l, got)
				}
			}
			if strings.Count(got, "203.0.113.9") > 1 || strings.Contains(got, "\n    - ") || strings.Contains(got, "\n      - ") {
				t.Errorf("old list items left:\n%s", got)
			}
			if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
				t.Errorf("permissions changed: %v", st.Mode())
			}
			// A second time changes nothing.
			if ok, err := trustPanelInGeyserConfig(path); !ok || err != nil || readFile(t, path) != got {
				t.Errorf("not stable: %v %v\n%s", ok, err, readFile(t, path))
			}
		})
	}

	// Not there (yet): nothing written.
	dir := t.TempDir()
	if ok, err := trustPanelInGeyserConfig(filepath.Join(dir, "config.yml")); ok || err != nil {
		t.Errorf("missing file: %v %v", ok, err)
	}
	old := filepath.Join(dir, "old.yml")
	oldText := strings.Replace(geyserConfigSample, "    signaling-trusted-proxies: []\n", "", 1)
	_ = os.WriteFile(old, []byte(oldText), 0o644)
	if ok, err := trustPanelInGeyserConfig(old); ok || err != nil || readFile(t, old) != oldText {
		t.Errorf("too old a Geyser: %v %v", ok, err)
	}
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// A Java server with console players started while the panel serves HTTPS
// for consoles: Geyser takes joins on a private port behind it, trusting
// the panel, and the panel knows where.
func TestJavaConsolesBehindHTTPS(t *testing.T) {
	f := newFakeJavaWorld(t)
	m := newJavaManager(t, f)
	ready := true
	m.SetHTTPSFront(func() bool { return ready })
	st, err := m.CreateJava("Both Kinds", 0)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := m.Get(st.ID)
	waitFor(t, s, "running", state(StateRunning))
	// Geyser makes its config on its first start.
	cfg := filepath.Join(s.dir(), "plugins", "Geyser-Spigot", "config.yml")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte(geyserConfigSample), 0o644); err != nil {
		t.Fatal(err)
	}
	if s.GeyserSignalingPort() != 0 {
		t.Error("behind the HTTPS without Geyser's config set up")
	}
	if err := s.Restart(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, s, "running again", func(st Status) bool { return st.State == StateRunning && s.GeyserSignalingPort() != 0 })
	port := s.GeyserSignalingPort()
	waitConsole(t, s, fmt.Sprintf("-DgeyserSignalingPort=%d -DgeyserWebrtcPort=%d", port, st.Port+1))
	if !strings.Contains(readFile(t, cfg), `signaling-trusted-proxies: ["127.0.0.1"]`) {
		t.Errorf("Geyser doesn't trust the panel:\n%s", readFile(t, cfg))
	}
	if j := m.Joinable(); len(j) != 1 || j[0].GeyserSignalingPort != port || j[0].NetherNetPort != st.Port+1 {
		t.Errorf("joinable: %+v", j)
	}

	// No HTTPS for consoles: Geyser takes joins itself on port+1 again.
	ready = false
	if err := s.Restart(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, s, "running without", func(st Status) bool { return st.State == StateRunning && s.GeyserSignalingPort() == 0 })
	waitConsole(t, s, fmt.Sprintf("-DgeyserSignalingPort=%d -DgeyserWebrtcPort=%d", st.Port+1, st.Port+1))
	_ = s.Stop()
}
