package printer

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"virtual_escpos_printer/internal/escpos"
)

// PrinterConfig holds runtime configuration and simulated fault settings for one virtual printer.
type PrinterConfig struct {
	ID        string             `json:"id"`
	Name      string             `json:"name"`
	BindIP    string             `json:"bindIp"`    // "" or "0.0.0.0" = all interfaces; or a specific IP alias so multiple printers share port 9100
	Port      int                `json:"port"`
	Kind      escpos.PrinterKind `json:"kind"`      // "receipt" (in phiếu) or "label" (in tem)
	PaperSize string             `json:"paperSize"` // e.g. "80mm", "58mm", "50x30", "40x30"
	Mode      escpos.FaultMode   `json:"mode"`
	DelayMs   int                `json:"delayMs"`
	Enabled   bool               `json:"enabled"`
}

// PrinterSnapshot is sent to the Web UI.
type PrinterSnapshot struct {
	PrinterConfig
	Listening      bool   `json:"listening"`
	ListenError    string `json:"listenError,omitempty"`
	ActiveClients  int    `json:"activeClients"`
	QueuePending   int    `json:"queuePending"`
	IsPrinting     bool   `json:"isPrinting"`
	TotalReceipts  int    `json:"totalReceipts"`
	TotalBytes     int64  `json:"totalBytes"`
	LastClientAddr string `json:"lastClientAddr,omitempty"`
}

// ReceiptStatus tracks the lifecycle of each print job.
type ReceiptStatus string

const (
	StatusQueued   ReceiptStatus = "queued"
	StatusPrinting ReceiptStatus = "printing"
	StatusPrinted  ReceiptStatus = "printed"
	StatusFailed   ReceiptStatus = "failed"
)

// ReceiptRecord stores metadata for a decoded receipt/label. PNGBytes is kept separately from JSON.
type ReceiptRecord struct {
	ID           string             `json:"id"`
	PrinterID    string             `json:"printerId"`
	PrinterName  string             `json:"printerName"`
	PrinterKind  escpos.PrinterKind `json:"printerKind"`
	PaperSize    string             `json:"paperSize"`
	Port         int                `json:"port"`
	ClientAddr   string             `json:"clientAddr"`
	ReceivedAt   time.Time          `json:"receivedAt"`
	DurationMs   int64              `json:"durationMs"`
	Status       ReceiptStatus      `json:"status"`
	StatusReason string             `json:"statusReason,omitempty"`
	Width        int                `json:"width"`
	Height       int                `json:"height"`
	Bands        int                `json:"bands"`
	RawBytes     int                `json:"rawBytes"`
	Hash         string             `json:"hash"`
	Protocol     string             `json:"protocol"`
	KindMismatch bool               `json:"kindMismatch"`
	IsBlank      bool               `json:"isBlank"`
	IsDuplicate  bool               `json:"isDuplicate"`
	Cut          bool               `json:"cut"`
	DrawerOpened bool               `json:"drawerOpened"`
	FlushedZeros int                `json:"flushedZeros"`
	ImageURL     string             `json:"imageUrl,omitempty"`
	png          []byte
}

// EventLog captures important protocol/fault events for debugging.
type EventLog struct {
	ID          int64     `json:"id"`
	Time        time.Time `json:"time"`
	PrinterID   string    `json:"printerId"`
	PrinterName string    `json:"printerName"`
	Level       string    `json:"level"` // info, warn, error
	Message     string    `json:"message"`
}

// SSEEvent is broadcast to connected browser clients.
type SSEEvent struct {
	Type string `json:"type"` // state, receipt, event, cleared
	Data any    `json:"data"`
}

// StateSnapshot is the full snapshot returned by /api/state.
type StateSnapshot struct {
	LocalIPs []string          `json:"localIps"`
	Printers []PrinterSnapshot `json:"printers"`
	Receipts []ReceiptRecord   `json:"receipts"`
	Events   []EventLog        `json:"events"`
}

type managedPrinter struct {
	cfg            PrinterConfig
	srv            *tcpServer
	activeClients  atomic.Int32
	queuePending   atomic.Int32
	isPrinting     atomic.Bool
	jobMu          sync.Mutex // Serializes print jobs per printer (1 job printing at a time)
	totalReceipts  atomic.Int32
	totalBytes     atomic.Int64
	lastClientAddr string
	listenError    string
	listening      bool
}

// Hub coordinates multiple virtual TCP printers, receipt history, event logs, and SSE clients.
type Hub struct {
	mu          sync.RWMutex
	printers    map[string]*managedPrinter
	printerOrd  []string
	receipts    []ReceiptRecord
	receiptMap  map[string][]byte
	events      []EventLog
	subscribers map[chan SSEEvent]struct{}
	nextRecID   atomic.Int64
	nextEvtID   atomic.Int64
	maxReceipts int
	maxEvents   int
	dupWindow   time.Duration
	configPath  string
}

// NewHub creates a new Hub.
func NewHub() *Hub {
	return &Hub{
		printers:    make(map[string]*managedPrinter),
		receiptMap:  make(map[string][]byte),
		subscribers: make(map[chan SSEEvent]struct{}),
		maxReceipts: 100,
		maxEvents:   80,
		dupWindow:   15 * time.Second,
	}
}

// SetConfigPath enables automatic JSON persistence for printer configurations.
func (h *Hub) SetConfigPath(path string) {
	h.mu.Lock()
	h.configPath = path
	h.mu.Unlock()
}

// LoadConfig loads saved printer configurations from disk. Returns true if at least one printer was loaded.
func (h *Hub) LoadConfig(path string) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	var configs []PrinterConfig
	if err := json.Unmarshal(data, &configs); err != nil {
		return false, err
	}
	if len(configs) == 0 {
		return false, nil
	}
	for _, cfg := range configs {
		_ = h.AddPrinter(cfg)
	}
	return true, nil
}

func (h *Hub) saveConfig() {
	h.mu.RLock()
	path := h.configPath
	if path == "" {
		h.mu.RUnlock()
		return
	}
	configs := make([]PrinterConfig, 0, len(h.printerOrd))
	for _, id := range h.printerOrd {
		if mp, ok := h.printers[id]; ok {
			configs = append(configs, mp.cfg)
		}
	}
	h.mu.RUnlock()
	if b, err := json.MarshalIndent(configs, "", "  "); err == nil {
		_ = os.WriteFile(path, b, 0o644)
	}
}

// AddPrinter registers and optionally starts a virtual printer listener.
func (h *Hub) AddPrinter(cfg PrinterConfig) error {
	h.mu.Lock()
	if cfg.ID == "" {
		cfg.ID = fmt.Sprintf("p-%d-%d", cfg.Port, time.Now().UnixNano()%10000)
	}
	if cfg.Kind == "" {
		cfg.Kind = escpos.KindReceipt
	}
	if cfg.PaperSize == "" {
		if cfg.Kind == escpos.KindLabel {
			cfg.PaperSize = "50x30"
		} else {
			cfg.PaperSize = "80mm"
		}
	}
	if cfg.Mode == "" {
		cfg.Mode = escpos.FaultOK
	}
	if _, exists := h.printers[cfg.ID]; exists {
		h.mu.Unlock()
		return fmt.Errorf("printer id %q already exists", cfg.ID)
	}
	mp := &managedPrinter{cfg: cfg}
	h.printers[cfg.ID] = mp
	h.printerOrd = append(h.printerOrd, cfg.ID)
	h.mu.Unlock()

	if cfg.Enabled {
		_ = h.startListener(mp)
	}
	h.addEventLocked(cfg.ID, cfg.Name, "info", fmt.Sprintf("Đã tạo %s (%s · %s · :%d)", cfg.Name, cfg.Kind, cfg.PaperSize, cfg.Port))
	h.saveConfig()
	h.broadcastState()
	return nil
}

// PrinterPatch represents partial updates for a virtual printer.
type PrinterPatch struct {
	Name      *string
	BindIP    *string
	Port      *int
	Kind      *escpos.PrinterKind
	PaperSize *string
	Mode      *escpos.FaultMode
	DelayMs   *int
	Enabled   *bool
}

// UpdatePrinter updates fault mode, delay, name, bind IP, kind, paper size, port, or enabled state.
func (h *Hub) UpdatePrinter(id string, patch PrinterPatch) error {
	h.mu.Lock()
	mp, ok := h.printers[id]
	if !ok {
		h.mu.Unlock()
		return fmt.Errorf("printer %q not found", id)
	}
	prevEnabled := mp.cfg.Enabled
	prevMode := mp.cfg.Mode
	prevPort := mp.cfg.Port
	prevBindIP := mp.cfg.BindIP

	if patch.Mode != nil {
		mp.cfg.Mode = *patch.Mode
	}
	if patch.Kind != nil && (*patch.Kind == escpos.KindReceipt || *patch.Kind == escpos.KindLabel) {
		mp.cfg.Kind = *patch.Kind
	}
	if patch.PaperSize != nil && *patch.PaperSize != "" {
		mp.cfg.PaperSize = *patch.PaperSize
	}
	if patch.BindIP != nil {
		mp.cfg.BindIP = *patch.BindIP
	}
	if patch.Port != nil && *patch.Port > 0 && *patch.Port <= 65535 {
		mp.cfg.Port = *patch.Port
	}
	if patch.DelayMs != nil {
		v := *patch.DelayMs
		if v < 0 {
			v = 0
		}
		if v > 15000 {
			v = 15000
		}
		mp.cfg.DelayMs = v
	}
	if patch.Name != nil && *patch.Name != "" {
		mp.cfg.Name = *patch.Name
	}
	if patch.Enabled != nil {
		mp.cfg.Enabled = *patch.Enabled
	}
	curCfg := mp.cfg
	h.mu.Unlock()

	addrChanged := curCfg.Port != prevPort || curCfg.BindIP != prevBindIP
	if addrChanged {
		h.stopListener(mp)
		if curCfg.Enabled {
			_ = h.startListener(mp)
		}
		dispOld := prevBindIP
		if dispOld == "" {
			dispOld = "0.0.0.0"
		}
		dispNew := curCfg.BindIP
		if dispNew == "" {
			dispNew = "0.0.0.0"
		}
		h.addEventLocked(curCfg.ID, curCfg.Name, "info", fmt.Sprintf("Đổi địa chỉ %s:%d -> %s:%d", dispOld, prevPort, dispNew, curCfg.Port))
	} else if curCfg.Enabled && !prevEnabled {
		_ = h.startListener(mp)
	} else if !curCfg.Enabled && prevEnabled {
		h.stopListener(mp)
	}

	if prevMode != curCfg.Mode {
		h.addEventLocked(curCfg.ID, curCfg.Name, "warn", fmt.Sprintf("Chuyển trạng thái giả lập -> %s", curCfg.Mode))
	}
	h.saveConfig()
	h.broadcastState()
	return nil
}

// DeletePrinter stops and removes a virtual printer.
func (h *Hub) DeletePrinter(id string) error {
	h.mu.Lock()
	mp, ok := h.printers[id]
	if !ok {
		h.mu.Unlock()
		return fmt.Errorf("printer %q not found", id)
	}
	delete(h.printers, id)
	nextOrd := make([]string, 0, len(h.printerOrd))
	for _, pid := range h.printerOrd {
		if pid != id {
			nextOrd = append(nextOrd, pid)
		}
	}
	h.printerOrd = nextOrd
	name := mp.cfg.Name
	h.mu.Unlock()

	h.stopListener(mp)
	h.addEventLocked(id, name, "info", fmt.Sprintf("Đã xoá máy in ảo %s", name))
	h.saveConfig()
	h.broadcastState()
	return nil
}

// ClearReceipts clears receipt history and images.
func (h *Hub) ClearReceipts() {
	h.mu.Lock()
	h.receipts = nil
	h.receiptMap = make(map[string][]byte)
	h.mu.Unlock()
	h.broadcast(SSEEvent{Type: "cleared", Data: map[string]string{"status": "ok"}})
	h.broadcastState()
}

// DeleteReceipts removes one or more receipts by ID and frees their PNG bytes.
func (h *Hub) DeleteReceipts(ids []string) int {
	if len(ids) == 0 {
		return 0
	}
	drop := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		drop[id] = struct{}{}
	}
	h.mu.Lock()
	kept := make([]ReceiptRecord, 0, len(h.receipts))
	removed := 0
	for _, r := range h.receipts {
		if _, shouldDrop := drop[r.ID]; shouldDrop {
			delete(h.receiptMap, r.ID)
			removed++
			continue
		}
		kept = append(kept, r)
	}
	h.receipts = kept
	h.mu.Unlock()
	if removed > 0 {
		h.broadcastState()
	}
	return removed
}

// ReceiptImage returns raw PNG bytes for a stored receipt ID.
func (h *Hub) ReceiptImage(id string) ([]byte, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	data, ok := h.receiptMap[id]
	return data, ok
}

// Snapshot returns the current state for HTTP /api/state.
func (h *Hub) Snapshot() StateSnapshot {
	h.mu.RLock()
	defer h.mu.RUnlock()
	printers := make([]PrinterSnapshot, 0, len(h.printerOrd))
	for _, id := range h.printerOrd {
		mp := h.printers[id]
		printers = append(printers, PrinterSnapshot{
			PrinterConfig:  mp.cfg,
			Listening:      mp.listening,
			ListenError:    mp.listenError,
			ActiveClients:  int(mp.activeClients.Load()),
			QueuePending:   int(mp.queuePending.Load()),
			IsPrinting:     mp.isPrinting.Load(),
			TotalReceipts:  int(mp.totalReceipts.Load()),
			TotalBytes:     mp.totalBytes.Load(),
			LastClientAddr: mp.lastClientAddr,
		})
	}
	recs := make([]ReceiptRecord, len(h.receipts))
	copy(recs, h.receipts)
	evts := make([]EventLog, len(h.events))
	copy(evts, h.events)
	return StateSnapshot{
		LocalIPs: detectLocalIPs(),
		Printers: printers,
		Receipts: recs,
		Events:   evts,
	}
}

// Close stops all TCP listeners.
func (h *Hub) Close() {
	h.mu.RLock()
	list := make([]*managedPrinter, 0, len(h.printers))
	for _, mp := range h.printers {
		list = append(list, mp)
	}
	h.mu.RUnlock()
	for _, mp := range list {
		h.stopListener(mp)
	}
}

// Subscribe creates an SSE channel for real-time updates.
func (h *Hub) Subscribe() (chan SSEEvent, func()) {
	ch := make(chan SSEEvent, 32)
	h.mu.Lock()
	h.subscribers[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		if _, ok := h.subscribers[ch]; ok {
			delete(h.subscribers, ch)
			close(ch)
		}
		h.mu.Unlock()
	}
}

func (h *Hub) broadcast(evt SSEEvent) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for ch := range h.subscribers {
		select {
		case ch <- evt:
		default:
			// Drop if client is too slow.
		}
	}
}

func (h *Hub) broadcastState() {
	h.broadcast(SSEEvent{Type: "state", Data: h.Snapshot()})
}

func (h *Hub) startListener(mp *managedPrinter) error {
	h.mu.Lock()
	if mp.srv != nil {
		h.mu.Unlock()
		return nil
	}
	port := mp.cfg.Port
	bindIP := mp.cfg.BindIP
	h.mu.Unlock()

	srv := newTCPServer(bindIP, port, h, mp)
	err := srv.start()
	h.mu.Lock()
	if err != nil {
		mp.listening = false
		mp.listenError = err.Error()
		h.mu.Unlock()
		addr := fmt.Sprintf(":%d", port)
		if bindIP != "" {
			addr = fmt.Sprintf("%s:%d", bindIP, port)
		}
		h.addEventLocked(mp.cfg.ID, mp.cfg.Name, "error", fmt.Sprintf("Không mở được %s: %v", addr, err))
		return err
	}
	mp.srv = srv
	mp.listening = true
	mp.listenError = ""
	h.mu.Unlock()
	return nil
}

func (h *Hub) stopListener(mp *managedPrinter) {
	h.mu.Lock()
	srv := mp.srv
	mp.srv = nil
	mp.listening = false
	h.mu.Unlock()
	if srv != nil {
		srv.stop()
	}
}

func (h *Hub) getPrinterConfig(mp *managedPrinter) PrinterConfig {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return mp.cfg
}

func (h *Hub) enqueueReceipt(mp *managedPrinter, clientAddr string, r escpos.Receipt) ReceiptRecord {
	id := fmt.Sprintf("rec-%d", h.nextRecID.Add(1))
	now := time.Now()
	cfg := h.getPrinterConfig(mp)

	h.mu.Lock()
	isDup := false
	if !r.IsBlank && r.Hash != "" && r.Hash != "no-image" {
		for _, prev := range h.receipts {
			if prev.PrinterID == cfg.ID && prev.Hash == r.Hash && prev.Status != StatusFailed && now.Sub(prev.ReceivedAt) <= h.dupWindow {
				isDup = true
				break
			}
		}
	}

	kindMismatch := (cfg.Kind == escpos.KindLabel && r.Protocol == "escpos") ||
		(cfg.Kind == escpos.KindReceipt && r.Protocol == "tspl")

	rec := ReceiptRecord{
		ID:           id,
		PrinterID:    cfg.ID,
		PrinterName:  cfg.Name,
		PrinterKind:  cfg.Kind,
		PaperSize:    cfg.PaperSize,
		Port:         cfg.Port,
		ClientAddr:   clientAddr,
		ReceivedAt:   now,
		Status:       StatusQueued,
		Width:        r.Width,
		Height:       r.Height,
		Bands:        r.Bands,
		RawBytes:     r.RawBytes,
		Hash:         r.Hash,
		Protocol:     r.Protocol,
		KindMismatch: kindMismatch,
		IsBlank:      r.IsBlank,
		IsDuplicate:  isDup,
		Cut:          r.Cut,
		DrawerOpened: r.DrawerOpened,
		FlushedZeros: r.FlushedZeros,
		png:          r.PNGBytes,
	}
	if len(r.PNGBytes) > 0 {
		rec.ImageURL = "/api/receipts/" + id + "/image.png"
		h.receiptMap[id] = r.PNGBytes
	}

	h.prependReceiptLocked(rec)
	h.mu.Unlock()

	h.broadcastState()
	return rec
}

func (h *Hub) updateReceiptStatus(id string, status ReceiptStatus, durationMs int64, reason string) {
	h.mu.Lock()
	var updated *ReceiptRecord
	for i := range h.receipts {
		if h.receipts[i].ID == id {
			h.receipts[i].Status = status
			if durationMs >= 0 {
				h.receipts[i].DurationMs = durationMs
			}
			if reason != "" {
				h.receipts[i].StatusReason = reason
			}
			r := h.receipts[i]
			updated = &r
			break
		}
	}
	h.mu.Unlock()
	if updated == nil {
		return
	}
	if status == StatusPrinted {
		if mp := h.getManaged(updated.PrinterID); mp != nil {
			mp.totalReceipts.Add(1)
		}
		level := "info"
		msg := fmt.Sprintf("Đã in [%s] %dx%dpx (%d band, %d byte)", updated.Protocol, updated.Width, updated.Height, updated.Bands, updated.RawBytes)
		if updated.KindMismatch {
			level = "error"
			msg += " · SAI LOẠI MÁY"
		} else if updated.IsDuplicate {
			level = "warn"
			msg += " · CẢNH BÁO TRÙNG ẢNH"
		} else if updated.IsBlank {
			level = "warn"
			msg += " · ẢNH TRẮNG"
		}
		h.addEventLocked(updated.PrinterID, updated.PrinterName, level, msg)
	}
	h.broadcastState()
}

func (h *Hub) recordFailedJob(mp *managedPrinter, clientAddr string, rawBytes int, reason string) {
	id := fmt.Sprintf("rec-%d", h.nextRecID.Add(1))
	cfg := h.getPrinterConfig(mp)
	rec := ReceiptRecord{
		ID:           id,
		PrinterID:    cfg.ID,
		PrinterName:  cfg.Name,
		PrinterKind:  cfg.Kind,
		PaperSize:    cfg.PaperSize,
		Port:         cfg.Port,
		ClientAddr:   clientAddr,
		ReceivedAt:   time.Now(),
		Status:       StatusFailed,
		StatusReason: reason,
		RawBytes:     rawBytes,
		Hash:         "failed",
		Protocol:     string(cfg.Kind),
		IsBlank:      true,
	}
	h.mu.Lock()
	h.prependReceiptLocked(rec)
	h.mu.Unlock()
	h.addEventLocked(cfg.ID, cfg.Name, "error", "Không in được: "+reason)
	h.broadcastState()
}

func (h *Hub) prependReceiptLocked(rec ReceiptRecord) {
	h.receipts = append([]ReceiptRecord{rec}, h.receipts...)
	if len(h.receipts) > h.maxReceipts {
		dropped := h.receipts[h.maxReceipts:]
		h.receipts = h.receipts[:h.maxReceipts]
		for _, d := range dropped {
			delete(h.receiptMap, d.ID)
		}
	}
}

func (h *Hub) getManaged(id string) *managedPrinter {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.printers[id]
}

func (h *Hub) addEventLocked(printerID, printerName, level, msg string) {
	evt := EventLog{
		ID:          h.nextEvtID.Add(1),
		Time:        time.Now(),
		PrinterID:   printerID,
		PrinterName: printerName,
		Level:       level,
		Message:     msg,
	}
	h.mu.Lock()
	h.events = append([]EventLog{evt}, h.events...)
	if len(h.events) > h.maxEvents {
		h.events = h.events[:h.maxEvents]
	}
	h.mu.Unlock()
	h.broadcast(SSEEvent{Type: "event", Data: evt})
}

func detectLocalIPs() []string {
	var ips []string
	ifaces, err := net.Interfaces()
	if err != nil {
		return ips
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() {
				continue
			}
			ip4 := ip.To4()
			if ip4 != nil {
				ips = append(ips, ip4.String())
			}
		}
	}
	return ips
}
