package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const authCookieName = "hopscotch_auth"

type SSEHub struct {
	mu      sync.Mutex
	clients map[chan struct{}]struct{}
	closed  bool
}

func NewSSEHub() *SSEHub {
	return &SSEHub{
		clients: make(map[chan struct{}]struct{}),
	}
}

func (h *SSEHub) Subscribe() chan struct{} {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	if h.closed {
		close(ch)
	} else {
		h.clients[ch] = struct{}{}
	}
	h.mu.Unlock()
	return ch
}

func (h *SSEHub) Unsubscribe(ch chan struct{}) {
	h.mu.Lock()
	if _, ok := h.clients[ch]; ok {
		delete(h.clients, ch)
		close(ch)
	}
	h.mu.Unlock()
}

func (h *SSEHub) Broadcast() {
	h.mu.Lock()
	for ch := range h.clients {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	h.mu.Unlock()
}

func (h *SSEHub) CloseAll() {
	h.mu.Lock()
	h.closed = true
	for ch := range h.clients {
		close(ch)
		delete(h.clients, ch)
	}
	h.mu.Unlock()
}

type Server struct {
	cfg   Config
	store *Store
	webFS fs.FS
	hub   *SSEHub
}

func NewServer(cfg Config, store *Store, webFS fs.FS) *Server {
	return &Server{
		cfg:   cfg,
		store: store,
		webFS: webFS,
		hub:   NewSSEHub(),
	}
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()

	// Embedded UI assets
	mux.HandleFunc("/", s.handleIndex)
	mux.Handle("/assets/", http.StripPrefix("/assets/", http.FileServer(http.FS(s.webFS))))

	// Public config & PIN login
	mux.HandleFunc("/api/config", s.handleConfig)
	mux.HandleFunc("/api/auth", s.handleAuth)

	// Protected API endpoints
	mux.HandleFunc("/api/files", s.requireAuth(s.handleFiles))
	mux.HandleFunc("/api/files/", s.requireAuth(s.handleFileByID))
	mux.HandleFunc("/api/events", s.requireAuth(s.handleEvents))
	mux.HandleFunc("/api/uploads", s.requireAuth(s.handleCreateUpload))
	mux.HandleFunc("/api/uploads/", s.requireAuth(s.handleUploadByID))
	mux.HandleFunc("/api/upload", s.requireAuth(s.handleDirectUpload))

	// Direct file download (allows cookie OR per-file signed token when PIN is set)
	mux.HandleFunc("/d/", s.handleDownload)

	return s.securityHeaders(mux)
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	data, err := fs.ReadFile(s.webFS, "index.html")
	if err != nil {
		http.Error(w, "ui unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(data)
}

// --- Authentication (optional single shared PIN) ---

func (s *Server) authToken() string {
	mac := hmac.New(sha256.New, s.store.Secret())
	mac.Write([]byte("pin-session:"))
	mac.Write([]byte(s.cfg.PIN))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) downloadToken(fileID string) string {
	mac := hmac.New(sha256.New, s.store.Secret())
	mac.Write([]byte("dl:"))
	mac.Write([]byte(s.cfg.PIN))
	mac.Write([]byte(":"))
	mac.Write([]byte(fileID))
	return hex.EncodeToString(mac.Sum(nil))[:32]
}

func (s *Server) isAuthenticated(r *http.Request) bool {
	if s.cfg.PIN == "" {
		return true
	}
	c, err := r.Cookie(authCookieName)
	if err != nil || c.Value == "" {
		return false
	}
	expected := s.authToken()
	return subtle.ConstantTimeCompare([]byte(c.Value), []byte(expected)) == 1
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isAuthenticated(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "PIN required"})
			return
		}
		next(w, r)
	}
}

func (s *Server) maxRetention() time.Duration {
	maxTTL := 30 * 24 * time.Hour
	if s.cfg.Retention > maxTTL {
		return s.cfg.Retention
	}
	return maxTTL
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pin_required":              s.cfg.PIN != "",
		"authenticated":             s.isAuthenticated(r),
		"default_retention_seconds": int64(s.cfg.Retention.Seconds()),
		"max_retention_seconds":     int64(s.maxRetention().Seconds()),
		"max_file_size":             s.cfg.MaxFileSize,
		"chunk_size":                s.cfg.ChunkSize,
	})
}

func (s *Server) handleAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.cfg.PIN == "" {
		writeJSON(w, http.StatusOK, map[string]bool{"authenticated": true})
		return
	}

	var req struct {
		PIN string `json:"pin"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}

	if subtle.ConstantTimeCompare([]byte(req.PIN), []byte(s.cfg.PIN)) != 1 {
		time.Sleep(400 * time.Millisecond) // Simple brute-force throttle
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "incorrect PIN"})
		return
	}

	isHTTPS := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     authCookieName,
		Value:    s.authToken(),
		Path:     "/",
		MaxAge:   365 * 24 * 60 * 60,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPS,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": true})
}

// --- Files & SSE ---

type fileResponse struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Size        int64     `json:"size"`
	UploadedAt  time.Time `json:"uploaded_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	DownloadURL string    `json:"download_url"`
}

func (s *Server) toFileResponse(f FileMeta) fileResponse {
	dlURL := "/d/" + f.ID
	if s.cfg.PIN != "" {
		dlURL += "?t=" + s.downloadToken(f.ID)
	}
	return fileResponse{
		ID:          f.ID,
		Name:        f.Name,
		Size:        f.Size,
		UploadedAt:  f.UploadedAt,
		ExpiresAt:   f.ExpiresAt,
		DownloadURL: dlURL,
	}
}

func (s *Server) handleFiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	items := s.store.List()
	resp := make([]fileResponse, 0, len(items))
	for _, f := range items {
		resp = append(resp, s.toFileResponse(f))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"now":   time.Now().UTC(),
		"files": resp,
	})
}

func (s *Server) handleFileByID(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/files/")
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := s.store.Delete(id); err != nil {
		if errors.Is(err, ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "file not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "delete failed"})
		return
	}
	s.hub.Broadcast()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch := s.hub.Subscribe()
	defer s.hub.Unsubscribe(ch)

	fmt.Fprint(w, "event: ready\ndata: ok\n\n")
	flusher.Flush()

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case _, open := <-ch:
			if !open {
				return
			}
			fmt.Fprint(w, "event: update\ndata: refresh\n\n")
			flusher.Flush()
		case <-keepalive.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}

// --- Chunked Resumable Uploads ---

func (s *Server) resolveTTL(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return s.cfg.Retention
	}
	if d, err := parseRetention(raw); err == nil && d > 0 {
		maxTTL := s.maxRetention()
		if d > maxTTL {
			return maxTTL
		}
		return d
	}
	return s.cfg.Retention
}

func (s *Server) handleCreateUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
		TTL  string `json:"ttl"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid upload request"})
		return
	}

	ttl := s.resolveTTL(req.TTL)
	sess, err := s.store.CreateUpload(req.Name, req.Size, ttl, s.cfg.MaxFileSize)
	if err != nil {
		if errors.Is(err, ErrFileTooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not start upload"})
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"id":         sess.ID,
		"offset":     sess.Offset,
		"chunk_size": s.cfg.ChunkSize,
	})
}

func (s *Server) handleUploadByID(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/uploads/")
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	id := parts[0]

	// POST /api/uploads/{id}/complete
	if len(parts) == 2 && parts[1] == "complete" {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		meta, err := s.store.CompleteUpload(id)
		if err != nil {
			switch {
			case errors.Is(err, ErrNotFound):
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "upload session not found"})
			case errors.Is(err, ErrSizeMismatch):
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			default:
				log.Printf("complete upload %s failed: %v", id, err)
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not finalize upload"})
			}
			return
		}
		s.hub.Broadcast()
		writeJSON(w, http.StatusCreated, s.toFileResponse(meta))
		return
	}

	if len(parts) != 1 {
		http.NotFound(w, r)
		return
	}

	switch r.Method {
	case http.MethodGet:
		offset, err := s.store.GetUploadOffset(id)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "upload session not found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "offset": offset})

	case http.MethodPatch:
		rawOff := r.Header.Get("X-Upload-Offset")
		offset, err := strconv.ParseInt(rawOff, 10, 64)
		if err != nil || offset < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing or invalid X-Upload-Offset"})
			return
		}
		newOffset, err := s.store.AppendChunk(id, offset, r.Body, s.cfg.MaxFileSize)
		if err != nil {
			switch {
			case errors.Is(err, ErrNotFound):
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "upload session not found"})
			case errors.Is(err, ErrOffsetMismatch):
				writeJSON(w, http.StatusConflict, map[string]any{"error": "offset mismatch", "offset": newOffset})
			case errors.Is(err, ErrFileTooLarge):
				s.store.CancelUpload(id)
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": err.Error()})
			case errors.Is(err, ErrSizeMismatch):
				s.store.CancelUpload(id)
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			default:
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "chunk write interrupted", "offset": newOffset})
			}
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "offset": newOffset})

	case http.MethodDelete:
		s.store.CancelUpload(id)
		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleDirectUpload allows simple single-request streaming uploads via curl:
// curl --data-binary @big.iso "http://host:8080/api/upload?name=big.iso&ttl=24h"
func (s *Server) handleDirectUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		name = r.Header.Get("X-Filename")
	}
	ttl := s.resolveTTL(r.URL.Query().Get("ttl"))

	meta, err := s.store.SaveDirect(name, r.Body, ttl, s.cfg.MaxFileSize)
	if err != nil {
		if errors.Is(err, ErrFileTooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("direct upload failed: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "upload failed"})
		return
	}
	s.hub.Broadcast()
	writeJSON(w, http.StatusCreated, s.toFileResponse(meta))
}

// --- Streaming Download with Range Support ---

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	id := strings.TrimPrefix(r.URL.Path, "/d/")
	id = strings.TrimSuffix(id, "/")
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}

	// If PIN is enabled, allow either an authenticated browser session OR a valid per-file token.
	if s.cfg.PIN != "" && !s.isAuthenticated(r) {
		tok := r.URL.Query().Get("t")
		expected := s.downloadToken(id)
		if tok == "" || subtle.ConstantTimeCompare([]byte(tok), []byte(expected)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}

	meta, diskPath, err := s.store.Get(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	f, err := os.Open(diskPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": meta.Name})
	if disposition == "" {
		disposition = `attachment; filename="download"`
	}

	// Setting Content-Type prevents http.ServeContent from sniffing uploaded HTML/SVG files.
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", disposition)
	w.Header().Set("Cache-Control", "private, no-store")

	http.ServeContent(w, r, meta.Name, meta.UploadedAt, f)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
