package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func upload(h http.Handler, path, name, content string, c *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(content))
	r.Header.Set("X-Block-Party", "1")
	r.Header.Set("X-File-Name", url.QueryEscape(name))
	r.AddCookie(c)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestFileManagerRoutes(t *testing.T) {
	s, dir := newTestServer(t)
	addTestServer(t, s, dir, "amy", "Amy's Server", 19140)
	h := s.routes()
	owner := ownerCookie(s)
	call(h, "POST", "/api/users", `{"username":"Amy","password":"amy password 1"}`, owner)
	call(h, "POST", "/api/users", `{"username":"Sid","password":"sid password 1"}`, owner)
	call(h, "PUT", "/api/users/Amy", `{"grants":{"amy":"care"}}`, owner)
	call(h, "PUT", "/api/users/Sid", `{"grants":{"amy":"run"}}`, owner)
	amy := sessionFrom(t, call(h, "POST", "/api/auth/login", `{"username":"amy","password":"amy password 1"}`))
	sid := sessionFrom(t, call(h, "POST", "/api/auth/login", `{"username":"sid","password":"sid password 1"}`))

	if w := call(h, "GET", "/api/servers/amy/files", "", sid); w.Code != 403 {
		t.Errorf("someone who only runs the server: %d", w.Code)
	}
	w := call(h, "GET", "/api/servers/amy/files", "", amy)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "server.properties") || strings.Contains(w.Body.String(), ".blockheads.json") {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	if w := call(h, "GET", "/api/servers/amy/files?path=../..", "", amy); w.Code != 400 {
		t.Errorf("climbing out: %d", w.Code)
	}
	if w := call(h, "GET", "/api/servers/amy/files/text?path=server.properties", "", amy); w.Code != 200 || !strings.Contains(w.Body.String(), "allow-list=true") {
		t.Errorf("read: %d %s", w.Code, w.Body)
	}
	if w := call(h, "PUT", "/api/servers/amy/files/text", `{"path":"server.properties","text":"allow-list=false\n"}`, amy); w.Code != 200 {
		t.Errorf("write: %d %s", w.Code, w.Body)
	}
	if got := readFile(t, filepath.Join(dir, "servers", "amy", "server.properties")); got != "allow-list=false\n" {
		t.Errorf("written: %q", got)
	}
	if w := upload(h, "/api/servers/amy/files/upload?path=plugins", "evil.jar", "x", amy); w.Code != 403 {
		t.Errorf("a kid uploading code: %d %s", w.Code, w.Body)
	}
	if w := upload(h, "/api/servers/amy/files/upload", "notes.txt", "hello", amy); w.Code != 200 {
		t.Errorf("upload: %d %s", w.Code, w.Body)
	}
	if w := call(h, "POST", "/api/servers/amy/files/folder", `{"path":"plugins"}`, owner); w.Code != 200 {
		t.Errorf("the owner making the plugins folder: %d %s", w.Code, w.Body)
	}
	if w := upload(h, "/api/servers/amy/files/upload?path=plugins", "good.jar", "x", owner); w.Code != 200 {
		t.Errorf("the owner uploading a plugin: %d %s", w.Code, w.Body)
	}
	w = call(h, "GET", "/api/servers/amy/files/download?path=notes.txt", "", amy)
	if w.Code != 200 || w.Body.String() != "hello" || w.Header().Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") {
		t.Errorf("download: %d %v %q", w.Code, w.Header(), w.Body)
	}
	if w := call(h, "POST", "/api/servers/amy/files/delete", `{"path":"plugins"}`, amy); w.Code != 403 {
		t.Errorf("a kid deleting the plugins folder: %d", w.Code)
	}
	if w := call(h, "POST", "/api/servers/amy/files/rename", `{"from":"notes.txt","to":"notes2.txt"}`, amy); w.Code != 200 {
		t.Errorf("rename: %d %s", w.Code, w.Body)
	}
	if w := call(h, "POST", "/api/servers/amy/files/delete", `{"path":"notes2.txt"}`, amy); w.Code != 200 {
		t.Errorf("delete: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(filepath.Join(dir, "servers", "amy", "notes2.txt")); err == nil {
		t.Error("the file should be gone")
	}
	if !strings.Contains(call(h, "GET", "/api/activity?server=amy", "", owner).Body.String(), "deleted notes2.txt") {
		t.Error("file changes go in the activity log")
	}
}
