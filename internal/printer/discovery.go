package printer

import (
	"fmt"
	"net"
	"strings"
	"sync"
)

// DiscoveryResponder answers read-only LAN printer identification probes sent by printer_label
// (UDP 3000 / 8888 HPRT discovery, and best-effort UDP 161 SNMP v1 when OS permits binding <1024).
type DiscoveryResponder struct {
	hub   *Hub
	conns []*net.UDPConn
	wg    sync.WaitGroup
}

// StartDiscovery starts UDP discovery listeners. Missing privileged ports (e.g. 161) are logged, not fatal.
// On macOS, binding 0.0.0.0:161 with IP_RECVDSTADDR lets us reply with the exact printer name for each destination IP
// without requiring sudo/root.
func StartDiscovery(hub *Hub) *DiscoveryResponder {
	d := &DiscoveryResponder{hub: hub}
	for _, port := range []int{3000, 8888, 161} {
		addr := &net.UDPAddr{IP: net.IPv4zero, Port: port}
		conn, err := net.ListenUDP("udp4", addr)
		if err != nil {
			if port == 161 {
				hub.addEventLocked("system", "Discovery", "warn", "Không mở được UDP 161 (SNMP cần quyền admin/root) — vẫn quét được qua TCP 9100 + GS I / ~!T")
			}
			continue
		}
		if port == 161 {
			enableDstAddr(conn)
		}
		d.conns = append(d.conns, conn)
		d.wg.Add(1)
		go d.serve(conn, port)
		hub.addEventLocked("system", "Discovery", "info", fmt.Sprintf("Đang lắng nghe quét LAN trên UDP %d", port))
	}
	return d
}

// Close stops all discovery listeners.
func (d *DiscoveryResponder) Close() {
	for _, c := range d.conns {
		_ = c.Close()
	}
	d.wg.Wait()
}

func (d *DiscoveryResponder) serve(conn *net.UDPConn, port int) {
	defer d.wg.Done()
	buf := make([]byte, 2048)
	for {
		n, remote, dstIP, err := readUDPWithDst(conn, buf)
		if err != nil {
			return
		}
		if n == 0 {
			continue
		}
		name := d.printerLabelForIP(dstIP)
		if port == 161 {
			if resp := buildSNMPGetResponse(buf[:n], name); len(resp) > 0 {
				_, _ = conn.WriteToUDP(resp, remote)
				target := ""
				if dstIP != nil {
					target = " (đích " + dstIP.String() + ")"
				}
				d.hub.addEventLocked("system", "Discovery", "info", fmt.Sprintf("Trả SNMP (UDP 161) tên \"%s\"%s cho %s", name, target, remote.IP))
			}
			continue
		}
		// Only answer genuine HPRT/Hanin discovery probes so we never create a UDP echo loop
		// with Gprinter modules on the same LAN (which echo every packet sent to UDP 3000).
		probe := string(buf[:n])
		if !strings.Contains(probe, "HPRT_DISCOVER") && !strings.Contains(probe, "PRINTER_SEARCH") {
			continue
		}
		reply := fmt.Sprintf("MODEL:%s;PORT:9100;STATUS:OK\r\n", name)
		_, _ = conn.WriteToUDP([]byte(reply), remote)
		d.hub.addEventLocked("system", "Discovery", "info", fmt.Sprintf("Trả UDP %d (discovery) cho %s", port, remote.IP))
	}
}

func (d *DiscoveryResponder) printerLabelForIP(dstIP net.IP) string {
	snap := d.hub.Snapshot()
	if dstIP != nil {
		target := dstIP.String()
		for _, p := range snap.Printers {
			if p.Enabled && p.BindIP == target && p.Port == 9100 {
				return sanitizeASCII(p.Name, "VirtualPrinter")
			}
		}
		for _, p := range snap.Printers {
			if p.Enabled && p.BindIP == target {
				return sanitizeASCII(p.Name, "VirtualPrinter")
			}
		}
	}
	return d.primaryPrinterLabel()
}

func (d *DiscoveryResponder) primaryPrinterLabel() string {
	snap := d.hub.Snapshot()
	for _, p := range snap.Printers {
		if p.Port == 9100 && p.Enabled {
			return sanitizeASCII(p.Name, "VirtualPrinter-9100")
		}
	}
	if len(snap.Printers) > 0 {
		return sanitizeASCII(snap.Printers[0].Name, "VirtualPrinter")
	}
	return "VirtualPrinter"
}

// buildSNMPGetResponse constructs a minimal SNMPv1 GetResponse echoing the request ID and community
// with the printer's virtual name as an OctetString for the requested OID.
func buildSNMPGetResponse(req []byte, value string) []byte {
	// Parse outer SEQUENCE
	i := 0
	if len(req) < 10 || req[i] != 0x30 {
		return nil
	}
	_, i = readBERLen(req, i+1)
	// Version (INTEGER)
	if i >= len(req) || req[i] != 0x02 {
		return nil
	}
	vLen, next := readBERLen(req, i+1)
	verBytes := req[i : next+vLen]
	i = next + vLen
	// Community (OCTET STRING)
	if i >= len(req) || req[i] != 0x04 {
		return nil
	}
	cLen, next := readBERLen(req, i+1)
	commBytes := req[i : next+cLen]
	i = next + cLen
	// GetRequest PDU (0xA0)
	if i >= len(req) || req[i] != 0xA0 {
		return nil
	}
	_, i = readBERLen(req, i+1)
	// Request ID (INTEGER)
	if i >= len(req) || req[i] != 0x02 {
		return nil
	}
	idLen, next := readBERLen(req, i+1)
	reqIDBytes := req[i : next+idLen]
	i = next + idLen
	// Skip error-status and error-index
	for k := 0; k < 2; k++ {
		if i >= len(req) || req[i] != 0x02 {
			return nil
		}
		l, nx := readBERLen(req, i+1)
		i = nx + l
	}
	// VarBindList (SEQUENCE)
	if i >= len(req) || req[i] != 0x30 {
		return nil
	}
	_, i = readBERLen(req, i+1)
	// First VarBind (SEQUENCE)
	if i >= len(req) || req[i] != 0x30 {
		return nil
	}
	_, i = readBERLen(req, i+1)
	// OID (0x06)
	if i >= len(req) || req[i] != 0x06 {
		return nil
	}
	oidLen, next := readBERLen(req, i+1)
	oidBytes := req[i : next+oidLen]

	// Build response value (handle common sysDescr/model OIDs cleanly)
	cleanVal := strings.TrimSpace(value)
	valBytes := append([]byte{0x04}, encodeBERLen(len(cleanVal))...)
	valBytes = append(valBytes, []byte(cleanVal)...)

	varBind := wrapBER(0x30, append(append([]byte{}, oidBytes...), valBytes...))
	varBindList := wrapBER(0x30, varBind)
	pduBody := make([]byte, 0, len(reqIDBytes)+6+len(varBindList))
	pduBody = append(pduBody, reqIDBytes...)
	pduBody = append(pduBody, 0x02, 0x01, 0x00) // error-status = 0
	pduBody = append(pduBody, 0x02, 0x01, 0x00) // error-index = 0
	pduBody = append(pduBody, varBindList...)
	pdu := wrapBER(0xA2, pduBody) // GetResponse

	msgBody := make([]byte, 0, len(verBytes)+len(commBytes)+len(pdu))
	msgBody = append(msgBody, verBytes...)
	msgBody = append(msgBody, commBytes...)
	msgBody = append(msgBody, pdu...)
	return wrapBER(0x30, msgBody)
}

func readBERLen(data []byte, idx int) (int, int) {
	if idx >= len(data) {
		return 0, idx
	}
	b := int(data[idx])
	if b&0x80 == 0 {
		return b, idx + 1
	}
	n := b & 0x7F
	val := 0
	idx++
	for k := 0; k < n && idx < len(data); k++ {
		val = (val << 8) | int(data[idx])
		idx++
	}
	return val, idx
}

func encodeBERLen(n int) []byte {
	if n < 128 {
		return []byte{byte(n)}
	}
	if n < 256 {
		return []byte{0x81, byte(n)}
	}
	return []byte{0x82, byte(n >> 8), byte(n & 0xFF)}
}

func wrapBER(tag byte, body []byte) []byte {
	out := make([]byte, 0, 1+3+len(body))
	out = append(out, tag)
	out = append(out, encodeBERLen(len(body))...)
	out = append(out, body...)
	return out
}
