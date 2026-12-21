package printer

import (
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"virtual_escpos_printer/internal/escpos"
)

type tcpServer struct {
	bindIP   string
	port     int
	hub      *Hub
	mp       *managedPrinter
	listener net.Listener
	wg       sync.WaitGroup
	stopped  chan struct{}
}

func newTCPServer(bindIP string, port int, hub *Hub, mp *managedPrinter) *tcpServer {
	return &tcpServer{
		bindIP:  bindIP,
		port:    port,
		hub:     hub,
		mp:      mp,
		stopped: make(chan struct{}),
	}
}

func (s *tcpServer) start() error {
	host := s.bindIP
	if host == "" {
		host = "0.0.0.0"
	}
	ln, err := net.Listen("tcp4", fmt.Sprintf("%s:%d", host, s.port))
	if err != nil {
		return err
	}
	s.listener = ln
	s.wg.Add(1)
	go s.acceptLoop()
	return nil
}

func (s *tcpServer) stop() {
	close(s.stopped)
	if s.listener != nil {
		_ = s.listener.Close()
	}
	s.wg.Wait()
}

func (s *tcpServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			select {
			case <-s.stopped:
				return
			default:
				return
			}
		}
		s.wg.Add(1)
		go s.handleConn(conn)
	}
}

func (s *tcpServer) handleConn(conn net.Conn) {
	defer s.wg.Done()
	defer conn.Close()

	clientAddr := conn.RemoteAddr().String()
	cfg := s.hub.getPrinterConfig(s.mp)

	activeNow := s.mp.activeClients.Add(1)
	s.hub.mu.Lock()
	s.mp.lastClientAddr = clientAddr
	s.hub.mu.Unlock()
	if activeNow > 1 {
		s.hub.addEventLocked(cfg.ID, cfg.Name, "warn", fmt.Sprintf("Có %d kết nối TCP cùng lúc (mới nhất: %s) — máy in nhiệt thật thường chỉ nhận 1 kết nối", activeNow, clientAddr))
	}
	s.hub.broadcastState()
	defer func() {
		s.mp.activeClients.Add(-1)
		s.hub.broadcastState()
	}()

	// Offline simulation: drop connection right away and record failed attempt.
	if cfg.Mode == escpos.FaultOffline {
		s.hub.recordFailedJob(s.mp, clientAddr, 0, "Từ chối kết nối (giả lập OFFLINE)")
		return
	}

	startedAt := time.Now()
	var bytesRead int64
	var droppedMidSend bool
	var statusFailLogged bool

	parser := escpos.NewParser(escpos.Callbacks{
		OnStatusQuery: func(n byte) (byte, bool) {
			curCfg := s.hub.getPrinterConfig(s.mp)
			resp, ok := escpos.StatusResponse(curCfg.Mode, n)
			if !ok {
				s.hub.addEventLocked(curCfg.ID, curCfg.Name, "warn", fmt.Sprintf("Bỏ qua DLE EOT %d (giả lập không phản hồi)", n))
				return 0, false
			}
			_, _ = conn.Write([]byte{resp})
			if curCfg.Mode != escpos.FaultOK {
				s.hub.addEventLocked(curCfg.ID, curCfg.Name, "warn", fmt.Sprintf("Trả DLE EOT %d -> 0x%02X (%s)", n, resp, curCfg.Mode))
				if !statusFailLogged && (curCfg.Mode == escpos.FaultPaperOut || curCfg.Mode == escpos.FaultCoverOpen) {
					statusFailLogged = true
					reason := "Máy hết giấy (DLE EOT = 0x72)"
					if curCfg.Mode == escpos.FaultCoverOpen {
						reason = "Máy đang mở nắp (DLE EOT = 0x16)"
					}
					s.hub.recordFailedJob(s.mp, clientAddr, 0, reason)
				}
			}
			return resp, true
		},
		OnIDQuery: func(n byte) []byte {
			curCfg := s.hub.getPrinterConfig(s.mp)
			// Only answer ESC/POS GS I on receipt printers so EasyPOS can distinguish receipt vs label!
			if curCfg.Kind == escpos.KindLabel {
				return nil
			}
			var reply string
			switch n {
			case 67: // Model ID
				reply = "_" + sanitizeASCII(curCfg.Name, "Virtual-Receipt") + "\x00"
			case 69: // Manufacturer Name
				reply = "_VirtualPOS\x00"
			case 66: // Maker Name
				reply = "_VirtualPrinter\x00"
			case 2: // Type ID
				reply = string([]byte{0x20})
			default:
				return nil
			}
			_, _ = conn.Write([]byte(reply))
			s.hub.addEventLocked(curCfg.ID, curCfg.Name, "info", fmt.Sprintf("Trả định danh GS I %d cho %s", n, clientAddr))
			return []byte(reply)
		},
		OnTSPLQuery: func() []byte {
			curCfg := s.hub.getPrinterConfig(s.mp)
			// Answer TSPL ~!T only on label printers.
			if curCfg.Kind != escpos.KindLabel {
				return nil
			}
			reply := []byte(sanitizeASCII(curCfg.Name, "Virtual-Label") + "\r\n")
			_, _ = conn.Write(reply)
			s.hub.addEventLocked(curCfg.ID, curCfg.Name, "info", fmt.Sprintf("Trả định danh TSPL ~!T cho %s", clientAddr))
			return reply
		},
		OnReceipt: func(r escpos.Receipt) {
			curCfg := s.hub.getPrinterConfig(s.mp)
			rec := s.hub.enqueueReceipt(s.mp, clientAddr, r)
			s.mp.queuePending.Add(1)
			s.hub.broadcastState()

			s.mp.jobMu.Lock()
			s.mp.queuePending.Add(-1)
			s.mp.isPrinting.Store(true)
			s.hub.updateReceiptStatus(rec.ID, StatusPrinting, -1, "")

			if curCfg.DelayMs > 0 {
				elapsed := time.Since(startedAt)
				target := time.Duration(curCfg.DelayMs) * time.Millisecond
				if remaining := target - elapsed; remaining > 0 {
					time.Sleep(remaining)
				}
			}
			dur := time.Since(startedAt).Milliseconds()
			s.hub.updateReceiptStatus(rec.ID, StatusPrinted, dur, "")
			startedAt = time.Now()

			s.mp.isPrinting.Store(false)
			s.mp.jobMu.Unlock()
			s.hub.broadcastState()
		},
	})

	// Idle flush timer: if sender doesn't send GS V cut or keeps socket open, emit receipt after 700ms idle.
	var mu sync.Mutex
	var idleTimer *time.Timer
	resetIdle := func() {
		mu.Lock()
		defer mu.Unlock()
		if idleTimer != nil {
			idleTimer.Stop()
		}
		idleTimer = time.AfterFunc(700*time.Millisecond, func() {
			mu.Lock()
			defer mu.Unlock()
			parser.Flush()
		})
	}
	stopIdle := func() {
		mu.Lock()
		defer mu.Unlock()
		if idleTimer != nil {
			idleTimer.Stop()
		}
	}
	defer stopIdle()

	buf := make([]byte, 4*1024)
	var pacedBytes int64
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			bytesRead += int64(n)
			s.mp.totalBytes.Add(int64(n))

			curCfg := s.hub.getPrinterConfig(s.mp)
			// Simulate realistic TCP backpressure on real print payloads when delayMs > 0.
			// Skip small control/query packets (DLE EOT, GS I, ~!T) so discovery stays instant.
			if curCfg.DelayMs > 0 && bytesRead > 64 {
				// Spread roughly half of delayMs across incoming 4 KB chunks (capped per chunk).
				perChunk := time.Duration(curCfg.DelayMs/16) * time.Millisecond
				if perChunk > 180*time.Millisecond {
					perChunk = 180 * time.Millisecond
				}
				if perChunk > 0 && pacedBytes+int64(n) <= 512*1024 {
					time.Sleep(perChunk)
					pacedBytes += int64(n)
				}
			}

			// Simulate abrupt TCP reset mid-receipt to test PrintDirtyStore / recovery.
			if curCfg.Mode == escpos.FaultDropMidSend && bytesRead > 8*1024 {
				droppedMidSend = true
				if tcpConn, ok := conn.(*net.TCPConn); ok {
					_ = tcpConn.SetLinger(0)
				}
				s.hub.recordFailedJob(s.mp, clientAddr, int(bytesRead), fmt.Sprintf("Đứt TCP giữa chừng sau %d byte", bytesRead))
				return
			}

			mu.Lock()
			parser.Write(buf[:n])
			mu.Unlock()
			resetIdle()
		}
		if err != nil {
			if err != io.EOF {
				// Connection reset by client is normal on some mobile stacks.
			}
			break
		}
	}

	if !droppedMidSend {
		mu.Lock()
		parser.Flush()
		mu.Unlock()
	}
}

var vnReplacer = strings.NewReplacer(
	"à", "a", "á", "a", "ạ", "a", "ả", "a", "ã", "a",
	"â", "a", "ầ", "a", "ấ", "a", "ậ", "a", "ẩ", "a", "ẫ", "a",
	"ă", "a", "ằ", "a", "ắ", "a", "ặ", "a", "ẳ", "a", "ẵ", "a",
	"À", "A", "Á", "A", "Ạ", "A", "Ả", "A", "Ã", "A",
	"Â", "A", "Ầ", "A", "Ấ", "A", "Ậ", "A", "Ẩ", "A", "Ẫ", "A",
	"Ă", "A", "Ằ", "A", "Ắ", "A", "Ặ", "A", "Ẳ", "A", "Ẵ", "A",
	"è", "e", "é", "e", "ẹ", "e", "ẻ", "e", "ẽ", "e",
	"ê", "e", "ề", "e", "ế", "e", "ệ", "e", "ể", "e", "ễ", "e",
	"È", "E", "É", "E", "Ẹ", "E", "Ẻ", "E", "Ẽ", "E",
	"Ê", "E", "Ề", "E", "Ế", "E", "Ệ", "E", "Ể", "E", "Ễ", "E",
	"ì", "i", "í", "i", "ị", "i", "ỉ", "i", "ĩ", "i",
	"Ì", "I", "Í", "I", "Ị", "I", "Ỉ", "I", "Ĩ", "I",
	"ò", "o", "ó", "o", "ọ", "o", "ỏ", "o", "õ", "o",
	"ô", "o", "ồ", "o", "ố", "o", "ộ", "o", "ổ", "o", "ỗ", "o",
	"ơ", "o", "ờ", "o", "ớ", "o", "ợ", "o", "ở", "o", "ỡ", "o",
	"Ò", "O", "Ó", "O", "Ọ", "O", "Ỏ", "O", "Õ", "O",
	"Ô", "O", "Ồ", "O", "Ố", "O", "Ộ", "O", "Ổ", "O", "Ỗ", "O",
	"Ơ", "O", "Ờ", "O", "Ớ", "O", "Ợ", "O", "Ở", "O", "Ỡ", "O",
	"ù", "u", "ú", "u", "ụ", "u", "ủ", "u", "ũ", "u",
	"ư", "u", "ừ", "u", "ứ", "u", "ự", "u", "ử", "u", "ữ", "u",
	"Ù", "U", "Ú", "U", "Ụ", "U", "Ủ", "U", "Ũ", "U",
	"Ư", "U", "Ừ", "U", "Ứ", "U", "Ự", "U", "Ử", "U", "Ữ", "U",
	"ỳ", "y", "ý", "y", "ỵ", "y", "ỷ", "y", "ỹ", "y",
	"Ỳ", "Y", "Ý", "Y", "Ỵ", "Y", "Ỷ", "Y", "Ỹ", "Y",
	"đ", "d", "Đ", "D",
)

func sanitizeASCII(s, fallback string) string {
	s = vnReplacer.Replace(s)
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 32 && c <= 126 {
			out = append(out, c)
		} else if len(out) > 0 && out[len(out)-1] != '-' {
			out = append(out, '-')
		}
	}
	res := strings.Trim(string(out), " -")
	if res == "" {
		return fallback
	}
	return res
}
