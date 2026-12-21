package web

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"strings"

	"virtual_escpos_printer/internal/escpos"
	"virtual_escpos_printer/internal/printer"
)

//go:embed static/*
var staticFS embed.FS

// Server serves the embedded Web Control Panel and JSON/SSE API.
type Server struct {
	hub *printer.Hub
	mux *http.ServeMux
}

// NewServer creates a new web control panel HTTP server.
func NewServer(hub *printer.Hub) *Server {
	s := &Server{
		hub: hub,
		mux: http.NewServeMux(),
	}
	s.routes()
	return s
}

// Handler returns the root http.Handler.
func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) routes() {
	sub, err := fs.Sub(staticFS, "static")
	if err == nil {
		s.mux.Handle("/", http.FileServer(http.FS(sub)))
	}
	s.mux.HandleFunc("/api/state", s.handleState)
	s.mux.HandleFunc("/api/events", s.handleSSE)
	s.mux.HandleFunc("/api/printers", s.handlePrinters)
	s.mux.HandleFunc("/api/printers/", s.handlePrinterByID)
	s.mux.HandleFunc("/api/receipts/clear", s.handleClearReceipts)
	s.mux.HandleFunc("/api/receipts/delete", s.handleDeleteReceipts)
	s.mux.HandleFunc("/api/receipts/", s.handleReceiptImage)
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, s.hub.Snapshot())
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch, unsub := s.hub.Subscribe()
	defer unsub()

	// Send initial state snapshot immediately.
	if b, err := json.Marshal(printer.SSEEvent{Type: "state", Data: s.hub.Snapshot()}); err == nil {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case evt, ok := <-ch:
			if !ok {
				return
			}
			b, err := json.Marshal(evt)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			flusher.Flush()
		}
	}
}

func (s *Server) handlePrinters(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Name      string             `json:"name"`
		BindIP    string             `json:"bindIp"`
		Port      int                `json:"port"`
		Kind      escpos.PrinterKind `json:"kind"`
		PaperSize string             `json:"paperSize"`
		Mode      escpos.FaultMode   `json:"mode"`
		DelayMs   int                `json:"delayMs"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if req.Port <= 0 || req.Port > 65535 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "port không hợp lệ (1-65535)"})
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		req.Name = fmt.Sprintf("Máy in :%d", req.Port)
	}
	err := s.hub.AddPrinter(printer.PrinterConfig{
		Name:      strings.TrimSpace(req.Name),
		BindIP:    strings.TrimSpace(req.BindIP),
		Port:      req.Port,
		Kind:      req.Kind,
		PaperSize: req.PaperSize,
		Mode:      req.Mode,
		DelayMs:   req.DelayMs,
		Enabled:   true,
	})
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, s.hub.Snapshot())
}

func (s *Server) handlePrinterByID(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/printers/")
	id = strings.TrimSpace(id)
	if id == "" {
		http.Error(w, "missing printer id", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPatch:
		var req struct {
			Name      *string             `json:"name"`
			BindIP    *string             `json:"bindIp"`
			Port      *int                `json:"port"`
			Kind      *escpos.PrinterKind `json:"kind"`
			PaperSize *string             `json:"paperSize"`
			Mode      *escpos.FaultMode   `json:"mode"`
			DelayMs   *int                `json:"delayMs"`
			Enabled   *bool               `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		var bindIPPtr *string
		if req.BindIP != nil {
			trimmed := strings.TrimSpace(*req.BindIP)
			bindIPPtr = &trimmed
		}
		err := s.hub.UpdatePrinter(id, printer.PrinterPatch{
			Name:      req.Name,
			BindIP:    bindIPPtr,
			Port:      req.Port,
			Kind:      req.Kind,
			PaperSize: req.PaperSize,
			Mode:      req.Mode,
			DelayMs:   req.DelayMs,
			Enabled:   req.Enabled,
		})
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, s.hub.Snapshot())
	case http.MethodDelete:
		if err := s.hub.DeletePrinter(id); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, s.hub.Snapshot())
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleClearReceipts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.hub.ClearReceipts()
	writeJSON(w, http.StatusOK, s.hub.Snapshot())
}

func (s *Server) handleDeleteReceipts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	s.hub.DeleteReceipts(req.IDs)
	writeJSON(w, http.StatusOK, s.hub.Snapshot())
}

func (s *Server) handleReceiptImage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/receipts/")
	id := strings.TrimSuffix(rest, "/image.png")
	if id == "" || id == rest {
		http.NotFound(w, r)
		return
	}
	data, ok := s.hub.ReceiptImage(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.png"`, id))
	}
	_, _ = w.Write(data)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
