package web

import (
	"strings"
	"testing"
)

func TestModpacksAreTheOwners(t *testing.T) {
	s, _ := newTestServer(t)
	h := s.routes()
	owner := ownerCookie(s)
	call(h, "POST", "/api/users", `{"username":"Sid","password":"sid password 1","canAdd":true}`, owner)
	sid := sessionFrom(t, call(h, "POST", "/api/auth/login", `{"username":"sid","password":"sid password 1"}`))
	if w := call(h, "POST", "/api/servers", `{"name":"Pack","edition":"java","acceptEula":true,"modpack":"abc"}`, sid); w.Code != 403 {
		t.Errorf("a kid adding a modpack: %d %s", w.Code, w.Body)
	}
	if w := call(h, "GET", "/api/modpacks?q=x", "", sid); w.Code != 403 {
		t.Errorf("a kid searching modpacks: %d", w.Code)
	}
	if w := upload(h, "/api/modpacks/upload?name=x", "pack.mrpack", "zip", sid); w.Code != 403 {
		t.Errorf("a kid uploading a modpack: %d", w.Code)
	}
	if w := upload(h, "/api/modpacks/upload?name=x", "pack.zip", "zip", owner); w.Code != 400 || !strings.Contains(w.Body.String(), "mrpack") {
		t.Errorf("only .mrpack: %d %s", w.Code, w.Body)
	}
	if w := call(h, "POST", "/api/servers", `{"name":"Odd","edition":"java","acceptEula":true,"loader":"bukkit"}`, sid); w.Code != 400 {
		t.Errorf("an unknown type: %d %s", w.Code, w.Body)
	}
	if w := call(h, "GET", "/api/java/versions?loader=nope", "", sid); w.Code != 502 && w.Code != 400 {
		t.Errorf("versions of an unknown type: %d", w.Code)
	}
}
