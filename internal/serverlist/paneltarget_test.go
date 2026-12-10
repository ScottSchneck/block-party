package serverlist

import "testing"

// With HTTPS signaling set up, consoles at home go to the server by name on
// the front's port; the server's own port stays the same (it's how a pick
// is matched to the server). Consoles outside keep the address.
func TestPanelTarget(t *testing.T) {
	p := PanelServer{Name: "Flatland", Port: 19136, Running: true, HTTPSHost: "mc.example.org", HTTPSPort: 19137}
	home := panelTarget(p, "192.0.2.10", false)
	if home.Address != "mc.example.org" || home.Port != 19136 || home.NetherNetPort != 19137 {
		t.Fatalf("home = %+v", home)
	}
	out := panelTarget(p, "203.0.113.5", true)
	if out.Address != "203.0.113.5" || out.Port != 19136 || out.NetherNetPort != 0 {
		t.Fatalf("outside without an outside name = %+v", out)
	}
	p.OutsideHTTPSHost = "friends.example.org"
	if out := panelTarget(p, "203.0.113.5", true); out.Address != "friends.example.org" || out.NetherNetPort != 19137 {
		t.Fatalf("outside = %+v", out)
	}
	if home := panelTarget(p, "192.0.2.10", false); home.Address != "mc.example.org" {
		t.Fatalf("home with both names = %+v", home)
	}
	p.OutsideHTTPSHost = ""
	p.HTTPSHost, p.HTTPSPort = "", 0
	if plain := panelTarget(p, "192.0.2.10", false); plain.Address != "192.0.2.10" || plain.NetherNetPort != 0 {
		t.Fatalf("without HTTPS = %+v", plain)
	}
	java := PanelServer{Name: "Paper", Port: 19148, Running: true, NetherNetPort: 19149}
	if j := panelTarget(java, "192.0.2.10", false); j.Address != "192.0.2.10" || j.NetherNetPort != 19149 {
		t.Fatalf("java = %+v", j)
	}
}
