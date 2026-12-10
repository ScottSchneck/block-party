package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The console joins page reports "off" to the owner, turns down a bad name
// or token with a message, and keeps everyone else out.
func TestConsoleJoinsRoutes(t *testing.T) {
	s, _ := newTestServer(t)
	h := s.routes()
	do := func(method, path, body string, signedIn bool) (int, map[string]any) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-Block-Party", "1")
		r.Header.Set("Content-Type", "application/json")
		if signedIn {
			signIn(r, s)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var v map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		return w.Code, v
	}
	if code, v := do("GET", "/api/console-joins", "", true); code != http.StatusOK || v["mode"] != "off" || v["ready"] != false {
		t.Errorf("GET: %d %v", code, v)
	}
	if code, v := do("POST", "/api/console-joins", `{"name":"not a name","token":"x"}`, true); code != http.StatusBadRequest || v["error"] == "" {
		t.Errorf("bad name: %d %v", code, v)
	}
	if code, v := do("POST", "/api/console-joins", `{"name":"ourblockparty","token":"nope"}`, true); code != http.StatusBadRequest || !strings.Contains(v["error"].(string), "token") {
		t.Errorf("bad token: %d %v", code, v)
	}
	if code, v := do("POST", "/api/console-joins/off", "", true); code != http.StatusOK || v["mode"] != "off" {
		t.Errorf("off: %d %v", code, v)
	}
	if code, _ := do("GET", "/api/console-joins", "", false); code != http.StatusUnauthorized {
		t.Errorf("signed out of the panel: %d", code)
	}
	if b, _ := json.Marshal(s.joins.Status()); strings.Contains(string(b), "token\":\"") {
		t.Error("status carries the token")
	}
}
