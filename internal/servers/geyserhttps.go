package servers

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
)

// Consoles joining a Java server's Geyser over HTTPS. Since Minecraft
// 26.70, a console that a server list hands over to a server only asks it
// how to join over HTTPS with a certificate it trusts. The panel already
// serves that in front of Bedrock servers (package signalfront); for a Java
// server it does the same in front of Geyser's join port. Geyser's join
// port (built-in signaling) moves from port+1 to a private port, the panel
// serves HTTPS on port+1 and passes requests on, and Geyser is told to trust
// the panel's forwarded player addresses, as Geyser's own HTTPS guide does
// it with a reverse proxy (otherwise every console would look like the
// panel, and Geyser limits connections per address). Gameplay still goes
// straight to Geyser on UDP port+1.

// SetHTTPSFront tells the manager how to know whether the panel serves
// HTTPS for consoles; Java servers started while it does take console joins
// through it.
func (m *Manager) SetHTTPSFront(f func() bool) { m.httpsFront.Store(&f) }

func (m *Manager) httpsFrontReady() bool {
	f := m.httpsFront.Load()
	return f != nil && (*f)()
}

// GeyserSignalingPort is where a running Java server's Geyser takes console
// joins behind the panel's HTTPS, or 0 when it takes them itself on port+1.
func (s *Server) GeyserSignalingPort() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != StateRunning && s.state != StateStarting {
		return 0
	}
	return s.geyserSignalPort
}

// geyserConfigPath is where Geyser keeps its config for a server type.
func geyserConfigPath(loader string) string {
	switch loader {
	case LoaderFabric:
		return filepath.Join("config", "Geyser-Fabric", "config.yml")
	case LoaderNeoForge:
		return filepath.Join("config", "Geyser-NeoForge", "config.yml")
	case LoaderVelocity:
		return filepath.Join("plugins", "Geyser-Velocity", "config.yml")
	}
	return filepath.Join("plugins", "Geyser-Spigot", "config.yml")
}

// geyserBehindPanelLocked picks Geyser's private join port as a Java server
// with console players starts, when the panel serves HTTPS for consoles, and
// makes Geyser trust the panel's forwarded addresses. 0 when Geyser should
// take joins itself on port+1.
func (s *Server) geyserBehindPanelLocked() int {
	if !s.m.httpsFrontReady() {
		return 0
	}
	path := filepath.Join(s.dir(), geyserConfigPath(s.loaderLocked()))
	ok, err := trustPanelInGeyserConfig(path)
	if err != nil || !ok {
		why := "its config isn't there yet (it's made on the first start; restart once more)"
		if err != nil {
			why = err.Error()
		}
		s.addLineLocked("[Panel] Consoles on Minecraft 26.70 and later can't join this server yet: couldn't set up Geyser for the panel's HTTPS: " + why)
		return 0
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		s.addLineLocked("[Panel] Couldn't pick a port for Geyser behind the panel's HTTPS: " + err.Error())
		return 0
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

// panelProxy is the address Geyser sees the panel's HTTPS front at.
const panelProxy = "127.0.0.1"

// trustPanelInGeyserConfig makes sure Geyser's config lists the panel under
// advanced → bedrock → signaling-trusted-proxies, keeping anything already
// there. It edits only that line (and the list items under it), so the
// rest of the file, comments included, stays as Geyser wrote it. false when
// the file or the setting isn't there (Geyser makes the file on its first
// start; builds too old for NetherNet don't have the setting).
func trustPanelInGeyserConfig(path string) (bool, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	lines := strings.Split(string(b), "\n")
	key := -1
	var stack []struct {
		indent int
		name   string
	}
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "- ") || t == "-" {
			continue
		}
		indent := len(l) - len(strings.TrimLeft(l, " "))
		name, _, found := strings.Cut(t, ":")
		if !found {
			continue
		}
		for len(stack) > 0 && stack[len(stack)-1].indent >= indent {
			stack = stack[:len(stack)-1]
		}
		stack = append(stack, struct {
			indent int
			name   string
		}{indent, strings.Trim(name, `"'`)})
		if len(stack) == 3 && stack[0].name == "advanced" && stack[1].name == "bedrock" && stack[2].name == "signaling-trusted-proxies" {
			key = i
			break
		}
	}
	if key < 0 {
		return false, nil
	}
	l := lines[key]
	indent := len(l) - len(strings.TrimLeft(l, " "))
	_, value, _ := strings.Cut(l, ":")
	value = strings.TrimSpace(value)
	if i := strings.Index(value, " #"); i >= 0 {
		value = strings.TrimSpace(value[:i])
	}
	var have []string
	end := key + 1 // after the list items under the key
	switch {
	case strings.HasPrefix(value, "["):
		for _, v := range strings.Split(strings.TrimSuffix(strings.TrimPrefix(value, "["), "]"), ",") {
			if v = strings.Trim(strings.TrimSpace(v), `"'`); v != "" {
				have = append(have, v)
			}
		}
	case value == "":
		// Block list items under the key; comments and blank lines between
		// them go too, but not those after the last one (they belong to
		// what follows).
		for i := key + 1; i < len(lines); i++ {
			t := strings.TrimSpace(lines[i])
			in := len(lines[i]) - len(strings.TrimLeft(lines[i], " "))
			if t == "" || strings.HasPrefix(t, "#") {
				continue
			}
			if !strings.HasPrefix(t, "-") || in < indent {
				break
			}
			if v := strings.Trim(strings.TrimSpace(strings.TrimPrefix(t, "-")), `"'`); v != "" {
				have = append(have, v)
			}
			end = i + 1
		}
	default:
		have = append(have, strings.Trim(value, `"'`))
	}
	for _, v := range have {
		if v == panelProxy || v == panelProxy+"/32" {
			return true, nil
		}
	}
	have = append(have, panelProxy)
	quoted := make([]string, len(have))
	for i, v := range have {
		quoted[i] = fmt.Sprintf("%q", v)
	}
	newLine := strings.Repeat(" ", indent) + "signaling-trusted-proxies: [" + strings.Join(quoted, ", ") + "]"
	out := append(append(append([]string{}, lines[:key]...), newLine), lines[end:]...)
	if err := replaceFile(path, []byte(strings.Join(out, "\n"))); err != nil {
		return false, err
	}
	return true, nil
}

// replaceFile writes a file whole or not at all, keeping its permissions.
func replaceFile(path string, b []byte) error {
	mode := os.FileMode(0o644)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), mode)
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}
