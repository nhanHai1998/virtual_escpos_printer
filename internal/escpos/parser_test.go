package escpos

import (
	"bytes"
	"image/png"
	"testing"
)

func buildRasterBand(widthBytes, height int, fill byte) []byte {
	out := []byte{
		0x1D, 0x76, 0x30, 0x00,
		byte(widthBytes & 0xFF), byte((widthBytes >> 8) & 0xFF),
		byte(height & 0xFF), byte((height >> 8) & 0xFF),
	}
	data := make([]byte, widthBytes*height)
	for i := range data {
		data[i] = fill
	}
	return append(out, data...)
}

func TestParserMultiBandReceiptAndCut(t *testing.T) {
	var receipts []Receipt
	var statusQueries []byte
	p := NewParser(Callbacks{
		OnStatusQuery: func(n byte) (byte, bool) {
			statusQueries = append(statusQueries, n)
			return StatusResponse(FaultOK, n)
		},
		OnReceipt: func(r Receipt) {
			receipts = append(receipts, r)
		},
	})

	// Simulate PrintDirtyStore 16 KB zero flush + ESC @ + DLE EOT 4 + 2 raster bands + drawer + cut.
	zeros := make([]byte, 1024)
	p.Write(zeros)
	p.Write([]byte{0x1B, 0x40, 0x10, 0x04, 0x04})
	p.Write(buildRasterBand(4, 10, 0xAA))
	p.Write(buildRasterBand(4, 6, 0x55))
	p.Write([]byte{0x1B, 0x70, 0x00, 0x19, 0xFA})
	p.Write([]byte{0x1D, 0x56, 66, 1})

	if len(statusQueries) != 1 || statusQueries[0] != 4 {
		t.Fatalf("expected DLE EOT 4 query, got %v", statusQueries)
	}
	if len(receipts) != 1 {
		t.Fatalf("expected 1 receipt, got %d", len(receipts))
	}
	r := receipts[0]
	if r.Width != 32 || r.Height != 16 {
		t.Fatalf("unexpected image size: %dx%d", r.Width, r.Height)
	}
	if r.Bands != 2 {
		t.Fatalf("expected 2 bands, got %d", r.Bands)
	}
	if !r.Cut || !r.DrawerOpened || r.IsBlank {
		t.Fatalf("unexpected flags: cut=%v drawer=%v blank=%v", r.Cut, r.DrawerOpened, r.IsBlank)
	}
	if r.FlushedZeros != 1024 {
		t.Fatalf("expected 1024 flushed zeros, got %d", r.FlushedZeros)
	}
	if _, err := png.Decode(bytes.NewReader(r.PNGBytes)); err != nil {
		t.Fatalf("invalid PNG output: %v", err)
	}
}

func TestParserTwoReceiptsWithoutCutFlush(t *testing.T) {
	var receipts []Receipt
	p := NewParser(Callbacks{
		OnReceipt: func(r Receipt) {
			receipts = append(receipts, r)
		},
	})

	p.Write(buildRasterBand(2, 4, 0xFF))
	p.Write([]byte{0x1D, 0x56, 0x00}) // cut #1
	p.Write(buildRasterBand(2, 4, 0x00)) // blank #2 without cut
	p.Flush()

	if len(receipts) != 2 {
		t.Fatalf("expected 2 receipts, got %d", len(receipts))
	}
	if receipts[0].IsBlank || !receipts[0].Cut {
		t.Fatalf("receipt 0 flags wrong")
	}
	if !receipts[1].IsBlank || receipts[1].Cut {
		t.Fatalf("receipt 1 should be blank and uncut")
	}
}

func TestStatusResponseModes(t *testing.T) {
	if b, ok := StatusResponse(FaultPaperOut, 4); !ok || b != 0x72 {
		t.Fatalf("paper out DLE EOT 4 got %x ok=%v", b, ok)
	}
	if b, ok := StatusResponse(FaultCoverOpen, 2); !ok || b != 0x16 {
		t.Fatalf("cover open DLE EOT 2 got %x ok=%v", b, ok)
	}
	if _, ok := StatusResponse(FaultNoStatusReply, 4); ok {
		t.Fatalf("expected silence for FaultNoStatusReply")
	}
}

func TestParserTSPLBitmapLabel(t *testing.T) {
	var receipts []Receipt
	p := NewParser(Callbacks{
		OnReceipt: func(r Receipt) {
			receipts = append(receipts, r)
		},
	})
	header := []byte("SIZE 50 mm,30 mm\r\nCLS\r\nBITMAP 0,0,2,4,0,")
	// In TSPL, bit 0 is black and bit 1 is white; 0x00 means all black dots.
	data := []byte{0x00, 0x00, 0x00, 0x00, 0xFF, 0xFF, 0xFF, 0xFF}
	footer := []byte("\r\nPRINT 1,1\r\n")
	p.Write(append(append(header, data...), footer...))

	if len(receipts) != 1 {
		t.Fatalf("expected 1 label receipt, got %d", len(receipts))
	}
	r := receipts[0]
	if r.Protocol != "tspl" || r.Width != 16 || r.Height != 4 || r.IsBlank || !r.Cut {
		t.Fatalf("unexpected TSPL receipt: proto=%s %dx%d blank=%v cut=%v", r.Protocol, r.Width, r.Height, r.IsBlank, r.Cut)
	}
}

func TestParserIDAndTSPLQueriesDoNotEmitBlankReceipt(t *testing.T) {
	var idQueries []byte
	tsplQueried := false
	receiptCount := 0

	p := NewParser(Callbacks{
		OnIDQuery: func(n byte) []byte {
			idQueries = append(idQueries, n)
			return nil
		},
		OnTSPLQuery: func() []byte {
			tsplQueried = true
			return nil
		},
		OnReceipt: func(r Receipt) {
			receiptCount++
		},
	})

	p.Write([]byte{0x1D, 0x49, 67, 0x1D, 0x49, 69, 0x1D, 0x49, 66, 0x1D, 0x49, 2})
	p.Write([]byte("~!T\r\n"))
	p.Flush()

	if len(idQueries) != 4 || idQueries[0] != 67 || idQueries[3] != 2 {
		t.Fatalf("unexpected GS I queries: %v", idQueries)
	}
	if !tsplQueried {
		t.Fatalf("expected TSPL ~!T query callback")
	}
	if receiptCount != 0 {
		t.Fatalf("queries must not emit blank receipts, got %d", receiptCount)
	}
}
