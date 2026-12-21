package escpos

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"strconv"
	"strings"
)

// FaultMode defines simulated hardware/status behavior for a virtual printer.
type FaultMode string

const (
	FaultOK            FaultMode = "ok"
	FaultPaperOut      FaultMode = "paper_out"
	FaultPaperNearEnd  FaultMode = "paper_near_end"
	FaultCoverOpen     FaultMode = "cover_open"
	FaultOffline       FaultMode = "offline"
	FaultDropMidSend   FaultMode = "drop_mid_send"
	FaultNoStatusReply FaultMode = "no_status_reply"
)

// PrinterKind distinguishes receipt (ESC/POS) vs label (TSPL) printers.
type PrinterKind string

const (
	KindReceipt PrinterKind = "receipt"
	KindLabel   PrinterKind = "label"
)

// Receipt represents a decoded receipt/ticket assembled from ESC/POS or TSPL commands.
type Receipt struct {
	PNGBytes     []byte
	Width        int
	Height       int
	Bands        int
	RawBytes     int
	Hash         string
	Protocol     string // "escpos" or "tspl"
	IsBlank      bool
	Cut          bool
	DrawerOpened bool
	FlushedZeros int
}

type rasterBand struct {
	widthBytes int
	height     int
	invert     bool // TSPL BITMAP: 0=black, 1=white; ESC/POS GS v 0: 1=black, 0=white
	data       []byte
}

// Callbacks notified synchronously while parsing an ESC/POS or TSPL byte stream.
type Callbacks struct {
	// OnStatusQuery is called for DLE EOT n. Return (byte, true) to reply, or (0, false) to stay silent.
	OnStatusQuery func(n byte) (byte, bool)
	// OnIDQuery is called for ESC/POS GS I n (n=66/67/69/2). Return reply bytes to write back.
	OnIDQuery func(n byte) []byte
	// OnTSPLQuery is called for TSPL "~!T" model inquiry. Return reply bytes to write back.
	OnTSPLQuery func() []byte
	// OnReceipt is called when a receipt/label completes (GS V cut, TSPL PRINT, or Flush).
	OnReceipt func(r Receipt)
}

// Parser decodes a streaming ESC/POS or TSPL byte flow into images and control events.
type Parser struct {
	cb           Callbacks
	buf          []byte
	bands        []rasterBand
	rawBytes     int
	flushedZeros int
	drawerOpened bool
	hasContent   bool
	protocol     string
}

// NewParser creates a streaming ESC/POS parser.
func NewParser(cb Callbacks) *Parser {
	return &Parser{cb: cb}
}

// Write feeds incoming raw TCP bytes into the parser.
func (p *Parser) Write(data []byte) {
	if len(data) == 0 {
		return
	}
	p.buf = append(p.buf, data...)
	p.parse()
}

// Flush emits any buffered receipt that did not end with a GS V cut command.
func (p *Parser) Flush() {
	if p.hasContent || len(p.bands) > 0 || p.drawerOpened {
		p.emitReceipt(false)
	}
}

func (p *Parser) parse() {
	i := 0
	for i < len(p.buf) {
		b := p.buf[i]

		// Skip NUL padding bytes (used by PrintDirtyStore flush: 16 KB of 0x00).
		if b == 0x00 {
			p.flushedZeros++
			i++
			continue
		}

		// DLE EOT n (real-time status transmission)
		if b == 0x10 {
			if i+2 >= len(p.buf) {
				break
			}
			if p.buf[i+1] == 0x04 {
				n := p.buf[i+2]
				if p.cb.OnStatusQuery != nil {
					p.cb.OnStatusQuery(n)
				}
				i += 3
				continue
			}
			// Unknown DLE sequence: consume 1 byte.
			i++
			continue
		}

		// ESC sequences
		if b == 0x1B {
			if i+1 >= len(p.buf) {
				break
			}
			cmd := p.buf[i+1]
			switch cmd {
			case 0x40: // ESC @ initialize printer
				i += 2
				continue
			case 0x70: // ESC p m t1 t2 (open cash drawer)
				if i+4 >= len(p.buf) {
					goto needMore
				}
				p.drawerOpened = true
				p.hasContent = true
				p.rawBytes += 5
				i += 5
				continue
			case 0x64, 0x4A, 0x4B, 0x33, 0x61, 0x45, 0x4D, 0x20, 0x21, 0x2D, 0x74, 0x52:
				// ESC <cmd> n (1 parameter byte)
				if i+2 >= len(p.buf) {
					goto needMore
				}
				p.rawBytes += 3
				i += 3
				continue
			default:
				i += 2
				continue
			}
		}

		// GS sequences
		if b == 0x1D {
			if i+1 >= len(p.buf) {
				break
			}
			cmd := p.buf[i+1]
			switch cmd {
			case 0x76: // GS v 0 m xL xH yL yH d... (raster bit image)
				if i+7 >= len(p.buf) {
					goto needMore
				}
				if p.buf[i+2] != 0x30 {
					// Not GS v 0; advance past GS v.
					i += 2
					continue
				}
				xL := int(p.buf[i+4])
				xH := int(p.buf[i+5])
				yL := int(p.buf[i+6])
				yH := int(p.buf[i+7])
				widthBytes := xL + xH*256
				height := yL + yH*256
				dataLen := widthBytes * height
				// Guard against malformed huge frames (> 64 MB).
				if widthBytes == 0 || height == 0 || dataLen > 64*1024*1024 {
					i += 8
					continue
				}
				if i+8+dataLen > len(p.buf) {
					goto needMore
				}
				bandData := make([]byte, dataLen)
				copy(bandData, p.buf[i+8:i+8+dataLen])
				p.bands = append(p.bands, rasterBand{
					widthBytes: widthBytes,
					height:     height,
					data:       bandData,
				})
				p.protocol = "escpos"
				p.hasContent = true
				p.rawBytes += 8 + dataLen
				i += 8 + dataLen
				continue

			case 0x56: // GS V (cut paper)
				if i+2 >= len(p.buf) {
					goto needMore
				}
				m := p.buf[i+2]
				seqLen := 3
				if m == 65 || m == 66 || m == 97 || m == 98 || m == 103 || m == 104 {
					if i+3 >= len(p.buf) {
						goto needMore
					}
					seqLen = 4
				}
				p.rawBytes += seqLen
				i += seqLen
				if p.hasContent || len(p.bands) > 0 || p.drawerOpened {
					p.emitReceipt(true)
				}
				continue

			case 0x49: // GS I n (transmit printer ID / model / maker)
				if i+2 >= len(p.buf) {
					goto needMore
				}
				n := p.buf[i+2]
				if p.cb.OnIDQuery != nil {
					p.cb.OnIDQuery(n)
				}
				i += 3
				continue

			case 0x21, 0x42, 0x48, 0x66, 0x68, 0x77:
				if i+2 >= len(p.buf) {
					goto needMore
				}
				p.rawBytes += 3
				i += 3
				continue

			default:
				i += 2
				continue
			}
		}

		// TSPL model query: "~!T" (optionally followed by CRLF)
		if b == '~' && i+2 < len(p.buf) && p.buf[i+1] == '!' && p.buf[i+2] == 'T' {
			if p.cb.OnTSPLQuery != nil {
				p.cb.OnTSPLQuery()
			}
			i += 3
			for i < len(p.buf) && (p.buf[i] == '\r' || p.buf[i] == '\n') {
				i++
			}
			continue
		}

		// TSPL label bitmap: "BITMAP x,y,widthBytes,height,mode,<raw>"
		if b == 'B' && bytes.HasPrefix(p.buf[i:], []byte("BITMAP ")) {
			commaCount := 0
			headerEnd := -1
			for j := i + 7; j < len(p.buf) && j-i < 80; j++ {
				if p.buf[j] == ',' {
					commaCount++
					if commaCount == 5 {
						headerEnd = j + 1
						break
					}
				}
			}
			if headerEnd == -1 {
				goto needMore
			}
			fields := strings.Split(string(p.buf[i+7:headerEnd-1]), ",")
			if len(fields) == 5 {
				wb, errW := strconv.Atoi(strings.TrimSpace(fields[2]))
				ht, errH := strconv.Atoi(strings.TrimSpace(fields[3]))
				dataLen := wb * ht
				if errW == nil && errH == nil && wb > 0 && ht > 0 && dataLen <= 64*1024*1024 {
					if headerEnd+dataLen > len(p.buf) {
						goto needMore
					}
					bandData := make([]byte, dataLen)
					copy(bandData, p.buf[headerEnd:headerEnd+dataLen])
					p.bands = append(p.bands, rasterBand{
						widthBytes: wb,
						height:     ht,
						invert:     true,
						data:       bandData,
					})
					p.protocol = "tspl"
					p.hasContent = true
					p.rawBytes += (headerEnd - i) + dataLen
					i = headerEnd + dataLen
					continue
				}
			}
		}

		// TSPL PRINT command marks end of a label.
		if b == 'P' && bytes.HasPrefix(p.buf[i:], []byte("PRINT ")) && p.protocol == "tspl" {
			nl := bytes.IndexByte(p.buf[i:], '\n')
			if nl == -1 {
				goto needMore
			}
			p.rawBytes += nl + 1
			i += nl + 1
			if p.hasContent || len(p.bands) > 0 {
				p.emitReceipt(true)
			}
			continue
		}

		// Ignore other control/text bytes for MVP raster mode while counting them.
		if b != 0x0A && b != 0x0D {
			p.rawBytes++
		}
		i++
	}

needMore:
	if i > 0 {
		remaining := make([]byte, len(p.buf)-i)
		copy(remaining, p.buf[i:])
		p.buf = remaining
	}
}

func (p *Parser) emitReceipt(cut bool) {
	proto := p.protocol
	if proto == "" {
		proto = "escpos"
	}
	r := Receipt{
		Bands:        len(p.bands),
		RawBytes:     p.rawBytes,
		Protocol:     proto,
		Cut:          cut,
		DrawerOpened: p.drawerOpened,
		FlushedZeros: p.flushedZeros,
	}

	if len(p.bands) > 0 {
		maxWidthBytes := 0
		totalHeight := 0
		for _, band := range p.bands {
			if band.widthBytes > maxWidthBytes {
				maxWidthBytes = band.widthBytes
			}
			totalHeight += band.height
		}
		width := maxWidthBytes * 8
		img := image.NewGray(image.Rect(0, 0, width, totalHeight))
		// Fill white background.
		white := color.Gray{Y: 255}
		black := color.Gray{Y: 0}
		for idx := range img.Pix {
			img.Pix[idx] = white.Y
		}

		isBlank := true
		yOffset := 0
		for _, band := range p.bands {
			for y := 0; y < band.height; y++ {
				rowStart := y * band.widthBytes
				for bx := 0; bx < band.widthBytes; bx++ {
					val := band.data[rowStart+bx]
					if band.invert {
						val = ^val
					}
					if val == 0 {
						continue
					}
					isBlank = false
					xBase := bx * 8
					for bit := 0; bit < 8; bit++ {
						if (val & (0x80 >> bit)) != 0 {
							img.SetGray(xBase+bit, yOffset+y, black)
						}
					}
				}
			}
			yOffset += band.height
		}

		var pngBuf bytes.Buffer
		_ = png.Encode(&pngBuf, img)
		pngBytes := pngBuf.Bytes()
		sum := sha256.Sum256(pngBytes)

		r.PNGBytes = pngBytes
		r.Width = width
		r.Height = totalHeight
		r.IsBlank = isBlank
		r.Hash = hex.EncodeToString(sum[:8])
	} else {
		r.IsBlank = true
		r.Hash = "no-image"
	}

	// Reset state for next receipt.
	p.bands = nil
	p.rawBytes = 0
	p.flushedZeros = 0
	p.drawerOpened = false
	p.hasContent = false
	p.protocol = ""

	if p.cb.OnReceipt != nil {
		p.cb.OnReceipt(r)
	}
}

// StatusResponse returns the ESC/POS DLE EOT reply byte for the given fault mode.
func StatusResponse(mode FaultMode, n byte) (byte, bool) {
	if mode == FaultNoStatusReply {
		return 0, false
	}
	switch n {
	case 1: // Printer status
		if mode == FaultOffline {
			return 0x1A, true
		}
		return 0x12, true
	case 2: // Offline cause status
		switch mode {
		case FaultCoverOpen:
			return 0x16, true // bit 2 (0x04) cover open
		case FaultPaperOut:
			return 0x32, true // bit 5 (0x20) stopped due to paper out
		default:
			return 0x12, true
		}
	case 3: // Error cause status
		return 0x12, true
	case 4: // Continuous paper sensor status
		switch mode {
		case FaultPaperOut:
			return 0x72, true // bits 5,6 (0x60) paper end
		case FaultPaperNearEnd:
			return 0x1E, true // bits 2,3 (0x0C) paper near-end
		default:
			return 0x12, true
		}
	default:
		return 0x12, true
	}
}
