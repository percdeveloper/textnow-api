package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"textnow-api/internal/textnow"
	"textnow-api/internal/watcher"
)

// Server wraps a TextNow client and exposes a JSON REST API.
type Server struct {
	client  *textnow.Client
	watcher *watcher.Watcher
	mux     *http.ServeMux
}

// New constructs the REST API handler.
func New(client *textnow.Client, w *watcher.Watcher) *Server {
	s := &Server{
		client:  client,
		watcher: w,
		mux:     http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /{$}", s.handleIndex)
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("GET /contacts", s.handleContacts)
	s.mux.HandleFunc("GET /groups", s.handleGroups)
	s.mux.HandleFunc("GET /history", s.handleHistory)
	s.mux.HandleFunc("GET /inbox", s.handleInbox)
	s.mux.HandleFunc("GET /incoming", s.handleIncoming)
	s.mux.HandleFunc("GET /events", s.handleEvents)
	s.mux.HandleFunc("POST /send", s.handleSend)
	s.mux.HandleFunc("POST /read", s.handleRead)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeRawJSON(w http.ResponseWriter, status int, raw json.RawMessage) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if len(raw) == 0 {
		_, _ = w.Write([]byte("null"))
		return
	}
	_, _ = w.Write(raw)
}

func writeError(w http.ResponseWriter, err error) {
	var apiErr *textnow.APIError
	if errors.As(err, &apiErr) {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":          apiErr.Error(),
			"upstreamStatus": apiErr.StatusCode,
		})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{
		"error": err.Error(),
	})
}

func (s *Server) handleIndex(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"name":        "textnow-sms-api",
		"runtime":     "go-standalone",
		"description": "Standalone Go TextNow web SMS API (outbound + inbound, no calls).",
		"endpoints": map[string]string{
			"GET /health":                                          "check auth",
			"GET /contacts?page_size=&start=":                      "list contacts",
			"GET /groups":                                          "list conversation groups",
			"GET /history?contact=<value>&since=<msgId>&size=<n>":  "conversation history",
			"GET /inbox?since=<msgId>":                             "poll new messages (direction=future)",
			"GET /incoming":                                        "recent inbound SMS detected by background scanner",
			"GET /events":                                          "live SSE stream of new incoming SMS",
			"POST /send":                                           "body {to, message, fromName?, contactType?}",
			"POST /read":                                           "body {contact, latestMessageId}",
		},
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	username, err := s.client.ResolveUsername(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"username": username,
	})
}

func (s *Server) handleContacts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	pageSize := parseIntDefault(q.Get("page_size"), 50)
	raw, err := s.client.GetContacts(r.Context(), textnow.ContactsOptions{
		PageSize:      pageSize,
		GlobalIDStart: q.Get("start"),
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeRawJSON(w, http.StatusOK, raw)
}

func (s *Server) handleGroups(w http.ResponseWriter, r *http.Request) {
	raw, err := s.client.GetGroups(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeRawJSON(w, http.StatusOK, raw)
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	contact := strings.TrimSpace(q.Get("contact"))
	if contact == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "contact query parameter is required"})
		return
	}
	startID := parseInt64Default(q.Get("since"), 99999999999999)
	pageSize := parseIntDefault(q.Get("size"), 30)

	raw, err := s.client.GetHistory(r.Context(), textnow.HistoryOptions{
		Contact:        contact,
		StartMessageID: startID,
		PageSize:       pageSize,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeRawJSON(w, http.StatusOK, raw)
}

func (s *Server) handleInbox(w http.ResponseWriter, r *http.Request) {
	since := parseInt64Default(r.URL.Query().Get("since"), 0)
	res, err := s.client.Receive(r.Context(), since)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleIncoming(w http.ResponseWriter, _ *http.Request) {
	if s.watcher == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"scanning": false,
			"cursor":   0,
			"messages": []any{},
		})
		return
	}
	msgs, cursor, running := s.watcher.Recent()
	writeJSON(w, http.StatusOK, map[string]any{
		"scanning": running,
		"cursor":   cursor,
		"messages": msgs,
	})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if s.watcher == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "background scanner is disabled"})
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}

	// Disable write deadline for this long-lived SSE connection.
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	_, cursor, _ := s.watcher.Recent()
	_, _ = fmt.Fprintf(w, "event: ready\ndata: {\"cursor\":%d}\n\n", cursor)
	flusher.Flush()

	ch, unsubscribe := s.watcher.Subscribe()
	defer unsubscribe()

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			_, _ = fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case msg, ok := <-ch:
			if !ok {
				return
			}
			b, err := json.Marshal(msg)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "id: %d\nevent: message\ndata: %s\n\n", msg.ID, b)
			flusher.Flush()
		}
	}
}

func (s *Server) handleSend(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req textnow.SendTextRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.To) == "" || req.Message == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "`to` and `message` are required"})
		return
	}
	raw, err := s.client.SendText(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeRawJSON(w, http.StatusOK, raw)
}

func (s *Server) handleRead(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		Contact         string `json:"contact"`
		LatestMessageID int64  `json:"latestMessageId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.Contact) == "" || req.LatestMessageID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "`contact` and `latestMessageId` are required"})
		return
	}
	raw, err := s.client.MarkRead(r.Context(), req.Contact, req.LatestMessageID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeRawJSON(w, http.StatusOK, raw)
}

func parseIntDefault(s string, def int) int {
	if s == "" {
		return def
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return v
}

func parseInt64Default(s string, def int64) int64 {
	if s == "" {
		return def
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return def
	}
	return v
}
