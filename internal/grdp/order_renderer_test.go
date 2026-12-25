package grdp

import (
	"encoding/binary"
	"testing"

	"github.com/stubbedev/win-rdp-mcp/internal/grdp/protocol/pdu"
)

// bgraPix builds the little-endian BGRA uint32 value for an RGB color
// (r,g,b args in RGB order).
func bgraPix(r, g, b uint8) uint32 {
	return uint32(b) | uint32(g)<<8 | uint32(r)<<16 | 0xFF000000
}

func updatePixels(t *testing.T, u pdu.BitmapData) []uint32 {
	t.Helper()
	n := int(u.Width) * int(u.Height)
	if len(u.BitmapDataStream) != n*4 {
		t.Fatalf("update data len %d, want %d", len(u.BitmapDataStream), n*4)
	}
	px := make([]uint32, n)
	for i := range px {
		px[i] = binary.LittleEndian.Uint32(u.BitmapDataStream[i*4:])
	}
	return px
}

func TestPatBltSolidFill(t *testing.T) {
	r := newOrderRenderer(64, 48)
	orders := []pdu.OrderPdu{{
		Kind: pdu.OrderKindPrimary,
		Type: pdu.ORDER_TYPE_PATBLT,
		Primary: &pdu.PatBltOrder{
			Left: 4, Top: 3, Width: 10, Height: 5,
			Rop:       0xF0, // PATCOPY
			BackColor: 0x00000000,
			ForeColor: 0x000000FF, // RDP COLORREF 0x00BBGGRR: red
			Brush:     pdu.OrderBrush{Style: 0},
		},
	}}
	upd := r.process(orders)
	if len(upd) != 1 {
		t.Fatalf("want 1 update, got %d", len(upd))
	}
	u := upd[0]
	if u.DestLeft != 4 || u.DestTop != 3 || u.DestRight != 13 || u.DestBottom != 7 || u.Width != 10 || u.Height != 5 {
		t.Fatalf("update rect = %+v", u)
	}
	if u.Flags != pdu.BITMAP_NO_PROCESSING || u.BitsPerPixel != 32 {
		t.Fatalf("update flags/bpp = %+v", u)
	}
	px := updatePixels(t, u)
	want := bgraPix(0xFF, 0, 0)
	for i, p := range px {
		if p != want {
			t.Fatalf("pixel %d = %08x, want %08x", i, p, want)
		}
	}
	// outside the rect must be untouched (and not dirty)
	if r.px[0] != 0 {
		t.Errorf("pixel outside rect modified: %08x", r.px[0])
	}
	if r.px[3*64+14] != 0 {
		t.Errorf("pixel right of rect modified: %08x", r.px[3*64+14])
	}
}

func TestPatBltBoundsClipAndRop(t *testing.T) {
	r := newOrderRenderer(32, 32)
	// fill with black first (DstBlt BLACKNESS over full screen)
	r.process([]pdu.OrderPdu{{
		Kind:    pdu.OrderKindPrimary,
		Type:    pdu.ORDER_TYPE_DSTBLT,
		Primary: &pdu.DstBltOrder{Left: 0, Top: 0, Width: 32, Height: 32, Rop: 0x00},
	}})
	// PatBlt white within bounds 1,1..3,3 (inclusive)
	upd := r.process([]pdu.OrderPdu{{
		Kind:      pdu.OrderKindPrimary,
		Type:      pdu.ORDER_TYPE_PATBLT,
		HasBounds: true,
		Bounds:    pdu.OrderBounds{Left: 1, Top: 1, Right: 3, Bottom: 3},
		Primary: &pdu.PatBltOrder{
			Left: 0, Top: 0, Width: 32, Height: 32,
			Rop:       0xF0,
			ForeColor: 0x00FFFFFF,
			Brush:     pdu.OrderBrush{Style: 0},
		},
	}})
	if len(upd) != 1 {
		t.Fatalf("want 1 update, got %d", len(upd))
	}
	u := upd[0]
	if u.DestLeft != 1 || u.DestTop != 1 || u.DestRight != 3 || u.DestBottom != 3 {
		t.Fatalf("clipped rect = (%d,%d)-(%d,%d)", u.DestLeft, u.DestTop, u.DestRight, u.DestBottom)
	}
	if r.px[0] != 0xFF000000 || r.px[1*32+1] != 0xFFFFFFFF || r.px[4*32+4] != 0xFF000000 {
		t.Errorf("clip pixels wrong: %08x %08x %08x", r.px[0], r.px[1*32+1], r.px[4*32+4])
	}
	// reset bounds and test DSTINVERT
	r.process([]pdu.OrderPdu{{
		Kind:      pdu.OrderKindPrimary,
		Type:      pdu.ORDER_TYPE_PATBLT,
		HasBounds: true,
		Bounds:    pdu.OrderBounds{}, // zeros reset the clip
		Primary: &pdu.PatBltOrder{
			Left: 0, Top: 0, Width: 4, Height: 4,
			Rop:   0xF0,
			Brush: pdu.OrderBrush{Style: 0},
		},
	}})
	r.process([]pdu.OrderPdu{{
		Kind:    pdu.OrderKindPrimary,
		Type:    pdu.ORDER_TYPE_DSTBLT,
		Primary: &pdu.DstBltOrder{Left: 0, Top: 0, Width: 4, Height: 4, Rop: 0x55},
	}})
	if r.px[0] != 0xFFFFFFFF {
		t.Errorf("DSTINVERT of black = %08x, want ffffffff", r.px[0])
	}
}

func TestOpaqueRectAndLineTo(t *testing.T) {
	r := newOrderRenderer(32, 32)
	r.process([]pdu.OrderPdu{
		{Kind: pdu.OrderKindPrimary, Type: pdu.ORDER_TYPE_OPAQUE_RECT,
			Primary: &pdu.OpaqueRectOrder{Left: 2, Top: 2, Width: 6, Height: 4, Color: 0x00332211}},
		{Kind: pdu.OrderKindPrimary, Type: pdu.ORDER_TYPE_LINE_TO,
			Primary: &pdu.LineToOrder{XStart: 1, YStart: 8, XEnd: 10, YEnd: 8, Rop2: 13, PenWidth: 1, PenColor: 0x0000FF00}},
	})
	if r.px[2*32+2] != bgraPix(0x11, 0x22, 0x33) {
		t.Errorf("opaque rect pixel = %08x", r.px[2*32+2])
	}
	green := bgraPix(0, 0xFF, 0)
	for x := 1; x <= 10; x++ {
		if r.px[8*32+x] != green {
			t.Errorf("line pixel at x=%d = %08x", x, r.px[8*32+x])
		}
	}
	if r.px[8*32+11] != 0 || r.px[8*32+0] != 0 {
		t.Errorf("line extends beyond endpoints: %08x %08x", r.px[8*32+0], r.px[8*32+11])
	}
}

func TestCacheBitmapAndMemBlt(t *testing.T) {
	r := newOrderRenderer(64, 48)
	// 2x2 bitmap, top-down BGRA: red, green / blue, white
	src := []uint32{
		bgraPix(0xFF, 0, 0), bgraPix(0, 0xFF, 0),
		bgraPix(0, 0, 0xFF), bgraPix(0xFF, 0xFF, 0xFF),
	}
	bgra := make([]byte, len(src)*4)
	for i, p := range src {
		binary.LittleEndian.PutUint32(bgra[i*4:], p)
	}

	upd := r.process([]pdu.OrderPdu{
		{Kind: pdu.OrderKindSecondary, Secondary: &pdu.CacheBitmapOrder{
			Version: 2, CacheID: 0, CacheIndex: 7, Width: 2, Height: 2, Bpp: 32, BGRA: bgra,
		}},
		{Kind: pdu.OrderKindPrimary, Type: pdu.ORDER_TYPE_MEMBLT, Primary: &pdu.MemBltOrder{
			CacheID: 0, CacheIndex: 7, Left: 10, Top: 5, Width: 2, Height: 2, Rop: 0xCC, XSrc: 0, YSrc: 0,
		}},
	})
	if len(upd) != 1 {
		t.Fatalf("want 1 update, got %d", len(upd))
	}
	u := upd[0]
	if u.DestLeft != 10 || u.DestTop != 5 || u.DestRight != 11 || u.DestBottom != 6 {
		t.Fatalf("memblt rect = %+v", u)
	}
	px := updatePixels(t, u)
	for i, p := range src {
		if px[i] != p {
			t.Errorf("memblt pixel %d = %08x, want %08x", i, px[i], p)
		}
	}
	// missing cache entry must be ignored silently (no update)
	if u2 := r.process([]pdu.OrderPdu{{Kind: pdu.OrderKindPrimary, Type: pdu.ORDER_TYPE_MEMBLT,
		Primary: &pdu.MemBltOrder{CacheID: 0, CacheIndex: 99, Left: 0, Top: 0, Width: 2, Height: 2, Rop: 0xCC}}}); u2 != nil {
		t.Errorf("expected no update for missing cache entry, got %d", len(u2))
	}
}

func TestMirrorBitmapAndScrBltScroll(t *testing.T) {
	r := newOrderRenderer(32, 16)
	// mirror an uncompressed 4x1 BGR24 bitmap (bottom-up flipped already by
	// handleBitmapData; Bitmap.Data here is top-down) at (2,2)
	data := []byte{
		0x00, 0x00, 0xFF, // red   (BGR)
		0x00, 0xFF, 0x00, // green
		0xFF, 0x00, 0x00, // blue
		0xFF, 0xFF, 0xFF, // white
	}
	bm := Bitmap{DestLeft: 2, DestTop: 2, DestRight: 5, DestBottom: 2, Width: 4, Height: 1, BitsPerPixel: 3, SrcBitsPerPixel: 24, Data: data}
	r.mirrorBitmap(&bm)
	if r.px[2*32+2] != bgraPix(0xFF, 0, 0) || r.px[2*32+5] != bgraPix(0xFF, 0xFF, 0xFF) {
		t.Fatalf("mirrored pixels = %08x %08x", r.px[2*32+2], r.px[2*32+5])
	}

	// ScrBlt: copy 4 pixels from (2,2) to (10,2) using SRCCOPY
	upd := r.process([]pdu.OrderPdu{{Kind: pdu.OrderKindPrimary, Type: pdu.ORDER_TYPE_SCRBLT,
		Primary: &pdu.ScrBltOrder{Left: 10, Top: 2, Width: 4, Height: 1, Rop: 0xCC, XSrc: 2, YSrc: 2}}})
	if len(upd) != 1 {
		t.Fatalf("want 1 update, got %d", len(upd))
	}
	if upd[0].DestLeft != 10 || upd[0].DestRight != 13 {
		t.Fatalf("scrblt rect = %+v", upd[0])
	}
	for i := 0; i < 4; i++ {
		if r.px[2*32+10+i] != r.px[2*32+2+i] {
			t.Errorf("scrblt pixel %d = %08x, want %08x", i, r.px[2*32+10+i], r.px[2*32+2+i])
		}
	}

	// Overlapping scroll left by 1: fb[2..5] <- fb[3..6] (3,2.. already)... set up: put known values at 20..23
	for i := 0; i < 4; i++ {
		r.px[4*32+20+i] = bgraPix(uint8(10+i), 0, 0)
	}
	r.process([]pdu.OrderPdu{{Kind: pdu.OrderKindPrimary, Type: pdu.ORDER_TYPE_SCRBLT,
		Primary: &pdu.ScrBltOrder{Left: 20, Top: 4, Width: 3, Height: 1, Rop: 0xCC, XSrc: 21, YSrc: 4}}})
	for i := 0; i < 3; i++ {
		if r.px[4*32+20+i] != bgraPix(uint8(11+i), 0, 0) {
			t.Errorf("overlap copy pixel %d = %08x", i, r.px[4*32+20+i])
		}
	}
}

func TestCachedMonoBrushPatBlt(t *testing.T) {
	r := newOrderRenderer(16, 16)
	// cache brush 3: mono pattern rows: row0 = 0x80 (leftmost pixel set)
	var brush [8]byte
	brush[0] = 0x80
	upd := r.process([]pdu.OrderPdu{
		{Kind: pdu.OrderKindSecondary, Secondary: &pdu.CacheBrushOrder{Index: 3, Bpp: 1, Data: brush[:]}},
		{Kind: pdu.OrderKindPrimary, Type: pdu.ORDER_TYPE_PATBLT, Primary: &pdu.PatBltOrder{
			Left: 0, Top: 0, Width: 8, Height: 8,
			Rop:       0xF0,
			BackColor: 0x000000FF, // COLORREF red -> used for 1 bits per FreeRDP
			ForeColor: 0x0000FF00, // COLORREF green -> used for 0 bits
			Brush:     pdu.OrderBrush{Style: pdu.CACHED_BRUSH | pdu.BMF_1BPP, Hatch: 3, Index: 3, Bpp: 1},
		}},
	})
	if len(upd) != 1 {
		t.Fatalf("want 1 update, got %d", len(upd))
	}
	red := bgraPix(0xFF, 0, 0)
	green := bgraPix(0, 0xFF, 0)
	if r.px[0] != red || r.px[1] != green {
		t.Errorf("brush pixels = %08x %08x, want red green", r.px[0], r.px[1])
	}
	if r.px[1*16+0] != green {
		t.Errorf("brush row1 = %08x, want green", r.px[1*16+0])
	}
}
// TestWaitingListCacheBitmapAndMemBlt verifies DO_NOT_CACHE bitmaps stored in
// the waiting-list slot (0x7FFF) are drawn by a following MemBlt referencing
// the same index (Win7 uses this for virtually every glyph run).
func TestWaitingListCacheBitmapAndMemBlt(t *testing.T) {
	r := newOrderRenderer(32, 16)
	src := []uint32{bgraPix(0xFF, 0, 0), bgraPix(0, 0xFF, 0), bgraPix(0, 0, 0xFF), bgraPix(0xFF, 0xFF, 0xFF)}
	bgra := make([]byte, len(src)*4)
	for i, p := range src {
		binary.LittleEndian.PutUint32(bgra[i*4:], p)
	}
	upd := r.process([]pdu.OrderPdu{
		{Kind: pdu.OrderKindSecondary, Secondary: &pdu.CacheBitmapOrder{
			Version: 2, CacheID: 0, CacheIndex: pdu.BitmapCacheWaitingListIndex, DoNotCache: true,
			Width: 2, Height: 2, Bpp: 32, BGRA: bgra,
		}},
		{Kind: pdu.OrderKindPrimary, Type: pdu.ORDER_TYPE_MEMBLT, Primary: &pdu.MemBltOrder{
			CacheID: 0, CacheIndex: pdu.BitmapCacheWaitingListIndex, Left: 4, Top: 2, Width: 2, Height: 2, Rop: 0xCC,
		}},
	})
	if len(upd) != 1 {
		t.Fatalf("want 1 update, got %d", len(upd))
	}
	px := updatePixels(t, upd[0])
	for i, p := range src {
		if px[i] != p {
			t.Errorf("memblt waiting-list pixel %d = %08x, want %08x", i, px[i], p)
		}
	}
}

// TestBoundsApplyOnlyToOwnOrder verifies TS_BOUNDS clipping ends with the
// order that carried it (FreeRDP resets with SetBounds(NULL) after the order)
// so later orders are not clipped by a stale bounds rectangle.
func TestBoundsApplyOnlyToOwnOrder(t *testing.T) {
	r := newOrderRenderer(8, 8)
	r.process([]pdu.OrderPdu{
		{Kind: pdu.OrderKindPrimary, Type: pdu.ORDER_TYPE_OPAQUE_RECT, HasBounds: true,
			Bounds: pdu.OrderBounds{Left: 1, Top: 1, Right: 2, Bottom: 2},
			Primary: &pdu.OpaqueRectOrder{Left: 0, Top: 0, Width: 8, Height: 8, Color: 0x000000FF}},
	})
	if r.clip != nil {
		t.Fatalf("clip not reset after bounded order: %v", r.clip)
	}
	if r.px[1*8+1] != bgraPix(0xFF, 0, 0) {
		t.Fatalf("inside bounds pixel = %08x", r.px[1*8+1])
	}
	if r.px[0] != 0 || r.px[3*8+3] != 0 {
		t.Fatalf("pixels outside bounds were painted: %08x %08x", r.px[0], r.px[3*8+3])
	}
	// A second, unbounded order must paint the whole screen (no stale clip).
	r.process([]pdu.OrderPdu{
		{Kind: pdu.OrderKindPrimary, Type: pdu.ORDER_TYPE_OPAQUE_RECT,
			Primary: &pdu.OpaqueRectOrder{Left: 0, Top: 0, Width: 8, Height: 8, Color: 0x000000FE}},
	})
	if r.px[0] != bgraPix(0xFE, 0, 0) || r.px[7*8+7] != bgraPix(0xFE, 0, 0) {
		t.Fatalf("second order clipped: %08x %08x", r.px[0], r.px[7*8+7])
	}
}