package pdu

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// TestReplayDump replays ORDERS payloads captured with WIN_RDP_DIAG_ORDERS_DUMP.
// Run with: WIN_RDP_DUMP_DIR=<dir> [WIN_RDP_DUMP_BATCH=35] go test ./internal/grdp/protocol/pdu/ -run TestReplayDump -v
// When WIN_RDP_DUMP_BMP_DIR is set, every cache bitmap of every batch is written
// there as a 32-bit BGRA BMP (for visual inspection of orientation).
func TestReplayDump(t *testing.T) {
	dir := os.Getenv("WIN_RDP_DUMP_DIR")
	if dir == "" {
		t.Skip("WIN_RDP_DUMP_DIR not set")
	}
	bmpDir := os.Getenv("WIN_RDP_DUMP_BMP_DIR")
	files, err := filepath.Glob(filepath.Join(dir, "orders-*.bin"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no orders-*.bin in %s (err=%v)", dir, err)
	}
	sort.Strings(files)
	var dec OrderDecoder
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		pdu := &FastPathOrdersPDU{decoder: &dec}
		err = pdu.Unpack(bytes.NewReader(b))
		orders := pdu.OrderPdus
		base := filepath.Base(f)
		if err != nil {
			t.Logf("%s: DECODE ERR: %v", base, err)
			continue
		}
		if bmpDir != "" {
			n := 0
			for _, o := range orders {
				cb, ok := o.Secondary.(*CacheBitmapOrder)
				if !ok || len(cb.BGRA) == 0 {
					continue
				}
				n++
				name := fmt.Sprintf("%s-cb%02d-%dx%d-idx%04x.bmp", base, n, cb.Width, cb.Height, cb.CacheIndex)
				writeBMP32(filepath.Join(bmpDir, name), cb.Width, cb.Height, cb.BGRA)
			}
		}
		if os.Getenv("WIN_RDP_DUMP_BATCH") == "" {
			t.Logf("%s size=%d n=%d hist=%s", base, len(b), len(orders), DiagOrderHist(orders))
		} else if os.Getenv("WIN_RDP_DUMP_BATCH") == base || os.Getenv("WIN_RDP_DUMP_BATCH") == fmt.Sprintf("%d", len(orders)) {
			t.Logf("=== %s size=%d n=%d hist=%s", base, len(b), len(orders), DiagOrderHist(orders))
			for i, o := range orders {
				switch {
				case o.Secondary != nil:
					if cb, ok := o.Secondary.(*CacheBitmapOrder); ok {
						t.Logf("  [%02d] CacheBitmap v%d compressed=%v w=%d h=%d bpp=%d cacheId=%d idx=%#x doNotCache=%v bgraLen=%d", i, cb.Version, cb.Compressed, cb.Width, cb.Height, cb.Bpp, cb.CacheID, cb.CacheIndex, cb.DoNotCache, len(cb.BGRA))
					} else {
						t.Logf("  [%02d] altsec/secondary type=%#x", i, o.Type)
					}
				case o.Primary != nil:
					switch p := o.Primary.(type) {
					case *MemBltOrder:
						t.Logf("  [%02d] MemBlt cacheId=%d idx=%#x rect=(%d,%d %dx%d) rop=%#x src=(%d,%d)", i, p.CacheID, p.CacheIndex, p.Left, p.Top, p.Width, p.Height, p.Rop, p.XSrc, p.YSrc)
					case *OpaqueRectOrder:
						t.Logf("  [%02d] OpaqueRect (%d,%d %dx%d) color=%#06x", i, p.Left, p.Top, p.Width, p.Height, p.Color)
					default:
						t.Logf("  [%02d] primary type=%#x", i, o.Type)
					}
				case o.FrameMarker != nil:
					t.Logf("  [%02d] FrameMarker action=%d", i, o.FrameMarker.Action)
				default:
					t.Logf("  [%02d] other type=%#x", i, o.Type)
				}
			}
		}
	}
}

// writeBMP32 writes a 32-bit BGRA (bytes B,G,R,A per pixel) top-down bitmap as
// a BI_RGB BMP with the alpha byte ignored (viewers show BGR).
func writeBMP32(path string, w, h int, data []byte) {
	rowSize := w * 4
	imgSize := rowSize * h
	buf := make([]byte, 54+imgSize)
	copy(buf[0:2], "BM")
	binary.LittleEndian.PutUint32(buf[2:], uint32(len(buf)))
	binary.LittleEndian.PutUint32(buf[10:], 54)
	binary.LittleEndian.PutUint32(buf[14:], 40)
	binary.LittleEndian.PutUint32(buf[18:], uint32(w))
	binary.LittleEndian.PutUint32(buf[22:], uint32(h)) // negative height => top-down
	b := int32(-h)
	binary.LittleEndian.PutUint32(buf[22:], uint32(b))
	binary.LittleEndian.PutUint16(buf[26:], 1)
	binary.LittleEndian.PutUint16(buf[28:], 32)
	binary.LittleEndian.PutUint32(buf[34:], uint32(imgSize))
	// BGRA in memory matches BMP 32bpp layout; make alpha opaque so GDI viewers show it.
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			s := y*rowSize + x*4
			d := 54 + s
			copy(buf[d:d+3], data[s:s+3])
			buf[d+3] = 0xFF
		}
	}
	_ = os.WriteFile(path, buf, 0o644)
}