package web

import (
	"context"
	"net/http"
	"time"
)

// Console joins (owner only): the DuckDNS name and Let's Encrypt certificate
// consoles on Minecraft 26.70+ need to join a server. See package
// consolejoin.

func (s *Server) consoleJoinRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/console-joins", ownerOnly(s.getConsoleJoins))
	mux.HandleFunc("POST /api/console-joins", ownerOnly(s.saveConsoleJoins))
	mux.HandleFunc("POST /api/console-joins/renew", ownerOnly(s.renewConsoleJoins))
	mux.HandleFunc("POST /api/console-joins/off", ownerOnly(s.consoleJoinsOff))
}

func (s *Server) getConsoleJoins(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.joins.Status())
}

func (s *Server) saveConsoleJoins(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        string `json:"name"`
		OutsideName string `json:"outsideName"`
		Token       string `json:"token"`
		Email       string `json:"email"`
	}
	if !readBody(w, r, &req) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	st, err := s.joins.Save(ctx, req.Name, req.OutsideName, req.Token, req.Email)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	s.note(r, nil, "set up console joins with "+st.Name)
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) renewConsoleJoins(w http.ResponseWriter, r *http.Request) {
	s.joins.Kick()
	writeJSON(w, http.StatusOK, s.joins.Status())
}

func (s *Server) consoleJoinsOff(w http.ResponseWriter, r *http.Request) {
	st, err := s.joins.TurnOff()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.note(r, nil, "turned console joins off")
	writeJSON(w, http.StatusOK, st)
}
