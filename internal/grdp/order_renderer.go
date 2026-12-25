package grdp

// Legacy GDI drawing-order renderer (MS-RDPEGDI).
//
// Servers without the RDPGFX pipeline (notably Windows 7) paint most of the
// desktop using fast-path drawing orders (PatBlt/DstBlt/ScrBlt/MemBlt/
// Mem3Blt/LineTo/OpaqueRect + secondary bitmap/brush cache orders) instead
// of sending bitmap updates.  The PDU layer decodes those orders
// (protocol/pdu/orders.go); this file renders them into a shadow framebuffer
// that mirrors everything delivered to the caller's paint callback.  After
// each order batch the dirty bounding box is handed back to the paint
// pipeline as a regular top-down BGRA32 bitmap update
// (BITMAP_NO_PROCESSING), so the snapshot surface sees complete window
// backgrounds, borders and text.
//
// Semantics follow FreeRDP's GDI implementation (libfreerdp/gdi/*).

import (
	"encoding/binary"
	"fmt"
	"log/slog"
	"sync"
	"unsafe"

	"github.com/stubbedev/win-rdp-mcp/internal/grdp/protocol/pdu"
)

// orderBitmap is a decoded bitmap cache entry, top-down BGRA32 pixels stored
// as uint32 values (little-endian in memory: B,G,R,unused).
type orderBitmap struct {
	w, h int
	px   []uint32
}

// cachedBrush is a decoded CACHE_BRUSH_ORDER entry.
type cachedBrush struct {
	bpp  uint8
	mono [8]byte    // bpp==1: rows top->bottom, bit 7 = leftmost pixel
	px   [64]uint32 // bpp>1: 8x8 BGRA pixels, top-down
}

// hatchPatterns is the standard GDI 8x8 hatch brush bitmap table
// (HS_HORIZONTAL .. HS_DIAGCROSS).
var hatchPatterns = [8][8]byte{
	{0xFF, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}, // HS_HORIZONTAL
	{0x08, 0x08, 0x08, 0x08, 0x08, 0x08, 0x08, 0x08}, // HS_VERTICAL
	{0x01, 0x02, 0x04, 0x08, 0x10, 0x20, 0x40, 0x80}, // HS_FDIAGONAL
	{0x80, 0x40, 0x20, 0x10, 0x08, 0x04, 0x02, 0x01}, // HS_BDIAGONAL
	{0xFF, 0x08, 0x08, 0x08, 0xFF, 0x08, 0x08, 0x08}, // HS_CROSS
	{0x81, 0x42, 0x24, 0x18, 0x18, 0x24, 0x42, 0x81}, // HS_DIAGCROSS
	{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00},
	{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00},
}

type brushKind uint8

const (
	brushSolid brushKind = iota
	brushNull
	brushPattern
)

// resolvedBrush is an OrderBrush with colors applied, ready for pixel loops.
type resolvedBrush struct {
	kind brushKind
	// solid color (BGRA uint32) for brushSolid
	solid uint32
	// 8x8 resolved pattern, row-major top-down, for brushPattern
	px [64]uint32
	// brush origin (pattern pixel (0,0) is drawn at screen x=originX)
	originX, originY int32
}

func (b *resolvedBrush) at(x, y int32) uint32 {
	if b.kind == brushSolid {
		return b.solid
	}
	ix := int((x - b.originX) & 7)
	iy := int((y - b.originY) & 7)
	return b.px[iy*8+ix]
}

type cacheKey struct {
	id  uint8
	idx uint16
}

type orderRenderer struct {
	mu sync.Mutex

	w, h int
	fb   []byte   // w*h*4 bytes, BGRA
	px   []uint32 // uint32 view of fb

	bitmaps map[cacheKey]*orderBitmap
	brushes [64]*cachedBrush
	palette [256]uint32
	hasPal  bool

	clip *[4]int32 // active bounds clip x0,y0,x1,y1 (exclusive); nil = none

	dirtyX0, dirtyY0, dirtyX1, dirtyY1 int32
	hasDirty                           bool

	warned map[string]bool

	// diagnostics (WIN_RDP_DIAG=1)
	diagNotes []string
}

func newOrderRenderer(w, h int) *orderRenderer {
	if w <= 0 {
		w = 1024
	}
	if h <= 0 {
		h = 768
	}
	fb := make([]byte, w*h*4)
	var px []uint32
	if len(fb) > 0 {
		px = unsafe.Slice((*uint32)(unsafe.Pointer(&fb[0])), w*h)
	}
	return &orderRenderer{
		w:       w,
		h:       h,
		fb:      fb,
		px:      px,
		bitmaps: make(map[cacheKey]*orderBitmap),
		warned:  make(map[string]bool),
	}
}

func (r *orderRenderer) warnOnce(key, msg string, args ...any) {
	if r == nil || r.warned == nil {
		return
	}
	if r.warned[key] {
		return
	}
	r.warned[key] = true
	slog.Warn(msg, args...)
}

// dnote records a short diagnostic note for the current order batch.
func (r *orderRenderer) dnote(format string, args ...any) {
	if !diagOn || r == nil || len(r.diagNotes) >= 24 {
		return
	}
	r.diagNotes = append(r.diagNotes, fmt.Sprintf(format, args...))
}

// ---------------------------------------------------------------------------
// Dirty tracking & clipping
// ---------------------------------------------------------------------------

func (r *orderRenderer) markDirty(x0, y0, x1, y1 int32) {
	if x1 <= x0 || y1 <= y0 {
		return
	}
	if !r.hasDirty {
		r.hasDirty = true
		r.dirtyX0, r.dirtyY0, r.dirtyX1, r.dirtyY1 = x0, y0, x1, y1
		return
	}
	if x0 < r.dirtyX0 {
		r.dirtyX0 = x0
	}
	if y0 < r.dirtyY0 {
		r.dirtyY0 = y0
	}
	if x1 > r.dirtyX1 {
		r.dirtyX1 = x1
	}
	if y1 > r.dirtyY1 {
		r.dirtyY1 = y1
	}
}

// clipRect intersects the rectangle [x,x+w) x [y,y+h) with the screen and
// the active bounds clip. Returns exclusive x1/y1.
func (r *orderRenderer) clipRect(x, y, w, h int32) (int32, int32, int32, int32, bool) {
	if w <= 0 || h <= 0 {
		return 0, 0, 0, 0, false
	}
	x0, y0 := x, y
	x1, y1 := x+w, y+h
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x1 > int32(r.w) {
		x1 = int32(r.w)
	}
	if y1 > int32(r.h) {
		y1 = int32(r.h)
	}
	if r.clip != nil {
		c := *r.clip
		if x0 < c[0] {
			x0 = c[0]
		}
		if y0 < c[1] {
			y0 = c[1]
		}
		if x1 > c[2] {
			x1 = c[2]
		}
		if y1 > c[3] {
			y1 = c[3]
		}
	}
	if x1 <= x0 || y1 <= y0 {
		r.dnote("clipdrop rect=(%d,%d,%d,%d) clip=%v", x, y, w, h, r.clip)
		return 0, 0, 0, 0, false
	}
	return x0, y0, x1, y1, true
}

// ---------------------------------------------------------------------------
// ROP3
// ---------------------------------------------------------------------------

// colorRefToPixel converts an RDP COLORREF (0x00BBGGRR, i.e. the low byte is
// red — MS-RDPEGDI COLOR_FIELD is transmitted R,G,B) into the renderer's
// pixel representation (little-endian BGRA uint32: B | G<<8 | R<<16 | A<<24).
func colorRefToPixel(c uint32) uint32 {
	return (c&0x0000FF)<<16 | (c & 0x00FF00) | (c&0xFF0000)>>16 | 0xFF000000
}

// rop3 evaluates an 8-bit ROP3 code over pattern/source/dest color values.
// The code is the standard 3-input truth table where bit (4*P + 2*S + D)
// holds the output bit for that P,S,D combination. Pixels use the BGRA uint32
// layout and the result always carries an opaque alpha byte.
func rop3(pat, src, dst uint32, code uint8) uint32 {
	const opaque = 0xFF000000
	switch code {
	case 0x00: // BLACKNESS
		return opaque
	case 0xFF: // WHITENESS
		return opaque | 0x00FFFFFF
	case 0xCC: // SRCCOPY
		return opaque | (src & 0x00FFFFFF)
	case 0xF0: // PATCOPY
		return opaque | (pat & 0x00FFFFFF)
	case 0xAA: // NOP (result = dst)
		return opaque | (dst & 0x00FFFFFF)
	case 0x55: // DSTINVERT
		return opaque | ((^dst) & 0x00FFFFFF)
	case 0x33: // NOTSRCCOPY
		return opaque | ((^src) & 0x00FFFFFF)
	case 0x66: // SRCINVERT
		return opaque | ((src ^ dst) & 0x00FFFFFF)
	case 0x5A: // PATINVERT
		return opaque | ((pat ^ dst) & 0x00FFFFFF)
	case 0x88: // SRCAND
		return opaque | ((src & dst) & 0x00FFFFFF)
	case 0xEE: // SRCOR
		return opaque | ((src | dst) & 0x00FFFFFF)
	case 0x44: // SRCERASE (src & ~dst)
		return opaque | ((src & ^dst) & 0x00FFFFFF)
	case 0x11: // NOTSRCERASE ~(src|dst)
		return opaque | ((^(src | dst)) & 0x00FFFFFF)
	}
	// Generic per-channel truth table evaluation.
	var out uint32
	for shift := uint(0); shift < 24; shift += 8 {
		p := (pat >> shift) & 0xFF
		s := (src >> shift) & 0xFF
		d := (dst >> shift) & 0xFF
		var res uint32
		for bit := 0; bit < 8; bit++ {
			pb := (p >> uint(bit)) & 1
			sb := (s >> uint(bit)) & 1
			db := (d >> uint(bit)) & 1
			idx := pb<<2 | sb<<1 | db
			if (code>>idx)&1 != 0 {
				res |= 1 << uint(bit)
			}
		}
		out |= res << shift
	}
	return opaque | out
}

// ---------------------------------------------------------------------------
// Brush resolution
// ---------------------------------------------------------------------------

func monoBrushPixels(dst *[64]uint32, mono []byte, back, fore uint32) {
	bg := back | 0xFF000000
	fg := fore | 0xFF000000
	for y := 0; y < 8; y++ {
		row := mono[y]
		for x := 0; x < 8; x++ {
			if row&0x80 != 0 {
				dst[y*8+x] = bg
			} else {
				dst[y*8+x] = fg
			}
			row <<= 1
		}
	}
}

// resolveBrush converts an RDP brush into an 8x8 BGRA pattern or solid color.
// back/fore are the order's RDP COLORREF values (see colorRefToPixel).
func (r *orderRenderer) resolveBrush(b *pdu.OrderBrush, back, fore uint32) resolvedBrush {
	back, fore = colorRefToPixel(back), colorRefToPixel(fore)
	res := resolvedBrush{originX: int32(b.X), originY: int32(b.Y)}
	if b == nil {
		res.kind = brushSolid
		res.solid = fore | 0xFF000000
		return res
	}
	if b.Style&pdu.CACHED_BRUSH != 0 {
		cb := r.brushes[b.Index&0x3F]
		if cb == nil {
			r.dnote("brushMISS idx=%d style=0x%02x hatch=%d", b.Index, b.Style, b.Hatch)
			res.kind = brushSolid
			res.solid = fore | 0xFF000000
			return res
		}
		if cb.bpp == 1 {
			res.kind = brushPattern
			monoBrushPixels(&res.px, cb.mono[:], back, fore)
			return res
		}
		res.kind = brushPattern
		res.px = cb.px
		return res
	}
	switch b.Style {
	case 0x00: // BS_SOLID
		res.kind = brushSolid
		res.solid = fore | 0xFF000000
	case 0x01: // BS_NULL
		res.kind = brushNull
	case 0x02: // BS_HATCHED
		res.kind = brushPattern
		pat := hatchPatterns[b.Hatch&7]
		monoBrushPixels(&res.px, pat[:], back, fore)
	default: // BS_PATTERN / BS_PATTERN8X8 / ...
		if b.HasData {
			res.kind = brushPattern
			monoBrushPixels(&res.px, b.Data[:], back, fore)
		} else {
			res.kind = brushSolid
			res.solid = fore | 0xFF000000
		}
	}
	return res
}

// ---------------------------------------------------------------------------
// Bitmap mirroring (regular bitmap updates)
// ---------------------------------------------------------------------------

// mirrorBitmap copies a decoded bitmap update into the shadow framebuffer.
// b.Data is already top-down in the format described by b.BitsPerPixel.
func (r *orderRenderer) mirrorBitmap(b *Bitmap) {
	if r == nil || b == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mirrorBitmapLocked(b)
}

func (r *orderRenderer) mirrorBitmapLocked(b *Bitmap) {
	if b.Width <= 0 || b.Height <= 0 {
		return
	}
	bgra := b.FillBGRA(nil)
	if len(bgra) < b.Width*b.Height*4 {
		return
	}
	src := unsafe.Slice((*uint32)(unsafe.Pointer(&bgra[0])), b.Width*b.Height)
	dw := b.DestRight - b.DestLeft + 1
	dh := b.DestBottom - b.DestTop + 1
	cw, ch := b.Width, b.Height
	if dw > 0 && dw < cw {
		cw = dw
	}
	if dh > 0 && dh < ch {
		ch = dh
	}
	// clip to screen
	srcX, srcY := 0, 0
	dx, dy := b.DestLeft, b.DestTop
	if dx < 0 {
		srcX -= dx
		dx = 0
	}
	if dy < 0 {
		srcY -= dy
		dy = 0
	}
	if dx+cw > r.w {
		cw = r.w - dx
	}
	if dy+ch > r.h {
		ch = r.h - dy
	}
	if cw <= 0 || ch <= 0 || srcX+cw > b.Width || srcY+ch > b.Height {
		return
	}
	for y := 0; y < ch; y++ {
		dstOff := (dy+y)*r.w + dx
		srcOff := (srcY+y)*b.Width + srcX
		copy(r.px[dstOff:dstOff+cw], src[srcOff:srcOff+cw])
	}
}

// ---------------------------------------------------------------------------
// Order processing
// ---------------------------------------------------------------------------

// process renders a batch of orders and returns the dirty region as a
// top-down BGRA32 bitmap update, or nil if nothing changed.
func (r *orderRenderer) process(orders []pdu.OrderPdu) []pdu.BitmapData {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hasDirty = false
	if diagOn {
		r.diagNotes = r.diagNotes[:0]
	}
	for i := range orders {
		r.applyOrder(&orders[i])
	}
	if !r.hasDirty {
		if diagOn {
			diagf("rnd batch n=%d hist=%s => no dirty (clip=%v cacheBmp=%d brushes=%d) notes=%v",
				len(orders), pdu.DiagOrderHist(orders), r.clip, len(r.bitmaps), r.brushCount(), r.diagNotes)
		}
		return nil
	}
	x0, y0, x1, y1 := r.dirtyX0, r.dirtyY0, r.dirtyX1, r.dirtyY1
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x1 > int32(r.w) {
		x1 = int32(r.w)
	}
	if y1 > int32(r.h) {
		y1 = int32(r.h)
	}
	if x1 <= x0 || y1 <= y0 {
		return nil
	}
	dw, dh := int(x1-x0), int(y1-y0)
	if diagOn {
		diagf("rnd batch n=%d hist=%s dirty=(%d,%d)-(%d,%d) %dx%d px=%d clip=%v cacheBmp=%d brushes=%d notes=%v",
			len(orders), pdu.DiagOrderHist(orders), x0, y0, x1-1, y1-1, dw, dh, dw*dh, r.clip, len(r.bitmaps), r.brushCount(), r.diagNotes)
	}
	data := make([]byte, dw*dh*4)
	for y := 0; y < dh; y++ {
		srcOff := ((int(y0)+y)*r.w + int(x0)) * 4
		copy(data[y*dw*4:(y+1)*dw*4], r.fb[srcOff:srcOff+dw*4])
	}
	return []pdu.BitmapData{{
		DestLeft:         uint16(x0),
		DestTop:          uint16(y0),
		DestRight:        uint16(x1 - 1),
		DestBottom:       uint16(y1 - 1),
		Width:            uint16(dw),
		Height:           uint16(dh),
		BitsPerPixel:     32,
		Flags:            pdu.BITMAP_NO_PROCESSING,
		BitmapDataStream: data,
	}}
}

func (r *orderRenderer) applyOrder(o *pdu.OrderPdu) {
	// TS_BOUNDS clipping applies to this order only: FreeRDP's
	// update_recv_primary_order() calls SetBounds(bounds) before drawing and
	// SetBounds(NULL) right after the order, so clear our clip afterwards.
	if o.HasBounds {
		b := o.Bounds
		if b.Right < b.Left || b.Bottom < b.Top || (b.Left == 0 && b.Top == 0 && b.Right == 0 && b.Bottom == 0) {
			r.clip = nil
		} else {
			c := [4]int32{b.Left, b.Top, b.Right + 1, b.Bottom + 1}
			r.clip = &c
		}
		defer func() { r.clip = nil }()
	}
	switch o.Kind {
	case pdu.OrderKindPrimary:
		switch d := o.Primary.(type) {
		case *pdu.DstBltOrder:
			r.doDstBlt(d)
		case *pdu.PatBltOrder:
			r.doPatBlt(d)
		case *pdu.ScrBltOrder:
			r.doSrcBlt(d)
		case *pdu.OpaqueRectOrder:
			r.doOpaqueRect(d)
		case *pdu.MemBltOrder:
			r.doMemBlt(d)
		case *pdu.Mem3BltOrder:
			r.doMem3Blt(d)
		case *pdu.LineToOrder:
			r.doLineTo(d)
		case *pdu.PolylineOrder:
			r.doPolyline(d)
		case *pdu.PolygonSCOrder:
			r.doPolygon(d.XStart, d.YStart, d.Points, d.Rop2, nil, &resolvedBrush{kind: brushSolid, solid: colorRefToPixel(d.BrushColor)})
		case *pdu.PolygonCBOrder:
			br := r.resolveBrush(&d.Brush, d.BackColor, d.ForeColor)
			r.doPolygon(d.XStart, d.YStart, d.Points, d.Rop2, nil, &br)
		case *pdu.EllipseSCOrder:
			r.doEllipse(d.Left, d.Top, d.Right, d.Bottom, nil, &resolvedBrush{kind: brushSolid, solid: colorRefToPixel(d.Color)})
		case *pdu.EllipseCBOrder:
			br := r.resolveBrush(&d.Brush, d.BackColor, d.ForeColor)
			r.doEllipse(d.Left, d.Top, d.Right, d.Bottom, nil, &br)
		case *pdu.GlyphIndexOrder:
			r.warnOnce("glyph", "orders: GlyphIndex order received without glyph cache; ignoring")
		case *pdu.SaveBitmapOrder:
			// Not negotiated; ignore.
		default:
			r.dnote("primaryUNSUPPORTED type=0x%02x", o.Type)
			if o.Type != pdu.ORDER_TYPE_FAST_INDEX {
				r.warnOnce("primary", "orders: unhandled primary order", "type", o.Type)
			}
		}
	case pdu.OrderKindSecondary:
		switch s := o.Secondary.(type) {
		case *pdu.CacheBitmapOrder:
			r.storeCacheBitmap(s)
		case *pdu.CacheBrushOrder:
			r.storeCacheBrush(s)
		case *pdu.CacheColorTableOrder:
			r.palette = s.Colors
			r.hasPal = true
		default:
			r.dnote("secondary unhandled type=0x%02x nil=%v", o.Type, o.Secondary == nil)
		}
	case pdu.OrderKindAltSec:
		// Frame markers / offscreen surfaces have no effect on the primary
		// framebuffer. SwitchSurface to SCREEN_BITMAP_SURFACE (0xFFFF) is the
		// primary surface we already render into.
		switch o.Type {
		case pdu.ORDER_TYPE_FRAME_MARKER:
		default:
			r.dnote("altsec type=0x%02x", o.Type)
		}
	}
}

// ---------------------------------------------------------------------------
// Cache orders
// ---------------------------------------------------------------------------

func (r *orderRenderer) storeCacheBitmap(cb *pdu.CacheBitmapOrder) {
	if cb == nil {
		return
	}
	// Bitmaps flagged DO_NOT_CACHE carry CacheIndex ==
	// BitmapCacheWaitingListIndex (0x7FFF). FreeRDP keeps a dedicated extra
	// slot for that index and a following MemBlt with cacheIndex 0x7FFF reads
	// it back, so they must be stored like normal entries.
	if cb.CacheIndex == 0xFFFF {
		return
	}
	if len(cb.BGRA) != cb.Width*cb.Height*4 || cb.Width <= 0 || cb.Height <= 0 {
		r.dnote("cacheBmpDROP v=%d id=%d idx=%d %dx%d bpp=%d bgralen=%d", cb.Version, cb.CacheID, cb.CacheIndex, cb.Width, cb.Height, cb.Bpp, len(cb.BGRA))
		r.warnOnce("cachebmp", "orders: cache bitmap not decodable, skipping", "ver", cb.Version, "w", cb.Width, "h", cb.Height, "bpp", cb.Bpp)
		return
	}
	px := make([]uint32, cb.Width*cb.Height)
	for i := range px {
		px[i] = binary.LittleEndian.Uint32(cb.BGRA[i*4:])
	}
	key := cacheKey{id: cb.CacheID, idx: cb.CacheIndex}
	r.bitmaps[key] = &orderBitmap{w: cb.Width, h: cb.Height, px: px}
}

func (r *orderRenderer) storeCacheBrush(cb *pdu.CacheBrushOrder) {
	if cb == nil || cb.Index >= 64 {
		r.dnote("cacheBrushBAD index out of range")
		return
	}
	entry := &cachedBrush{bpp: cb.Bpp}
	switch cb.Bpp {
	case 1:
		if len(cb.Data) < 8 {
			r.dnote("cacheBrushDROP idx=%d bpp=1 len=%d", cb.Index, len(cb.Data))
			return
		}
		copy(entry.mono[:], cb.Data[:8])
	default:
		rowBytes := int(cb.Bpp / 8)
		if rowBytes <= 0 || len(cb.Data) < 8*8*rowBytes {
			r.dnote("cacheBrushDROP idx=%d bpp=%d len=%d", cb.Index, cb.Bpp, len(cb.Data))
			r.warnOnce("cachebrush", "orders: cached brush data too short", "bpp", cb.Bpp, "len", len(cb.Data))
			return
		}
		for y := 0; y < 8; y++ {
			for x := 0; x < 8; x++ {
				off := (y*8 + x) * rowBytes
				entry.px[y*8+x] = decodeBrushPixel(cb.Data[off:off+rowBytes], cb.Bpp)
			}
		}
	}
	r.brushes[cb.Index] = entry
}

func decodeBrushPixel(b []byte, bpp uint8) uint32 {
	switch bpp {
	case 8:
		v := uint32(b[0])
		return v | v<<8 | v<<16 | 0xFF000000
	case 16:
		v := uint16(b[0])<<8 | uint16(b[1])
		r := uint32((v >> 8) & 0xF8)
		g := uint32((v >> 3) & 0xFC)
		bl := uint32((v << 3) & 0xF8)
		return bl | g<<8 | r<<16 | 0xFF000000
	case 24:
		return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | 0xFF000000
	case 32:
		return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | 0xFF000000
	}
	return 0xFF000000
}

// ---------------------------------------------------------------------------
// Drawing primitives
// ---------------------------------------------------------------------------

func (r *orderRenderer) doDstBlt(o *pdu.DstBltOrder) {
	x0, y0, x1, y1, ok := r.clipRect(o.Left, o.Top, o.Width, o.Height)
	if !ok {
		return
	}
	code := o.Rop
	for y := y0; y < y1; y++ {
		row := r.px[int(y)*r.w:]
		for x := x0; x < x1; x++ {
			row[x] = rop3(0, 0, row[x], code)
		}
	}
	r.markDirty(x0, y0, x1, y1)
}

func (r *orderRenderer) doPatBlt(o *pdu.PatBltOrder) {
	x0, y0, x1, y1, ok := r.clipRect(o.Left, o.Top, o.Width, o.Height)
	if !ok {
		return
	}
	br := r.resolveBrush(&o.Brush, o.BackColor, o.ForeColor)
	if br.kind == brushNull {
		return
	}
	code := o.Rop
	for y := y0; y < y1; y++ {
		row := r.px[int(y)*r.w:]
		for x := x0; x < x1; x++ {
			row[x] = rop3(br.at(x, y), 0, row[x], code)
		}
	}
	r.markDirty(x0, y0, x1, y1)
}

func (r *orderRenderer) doOpaqueRect(o *pdu.OpaqueRectOrder) {
	x0, y0, x1, y1, ok := r.clipRect(o.Left, o.Top, o.Width, o.Height)
	if !ok {
		return
	}
	v := colorRefToPixel(o.Color)
	for y := y0; y < y1; y++ {
		row := r.px[int(y)*r.w:]
		for x := x0; x < x1; x++ {
			row[x] = v
		}
	}
	r.markDirty(x0, y0, x1, y1)
}

func (r *orderRenderer) doSrcBlt(o *pdu.ScrBltOrder) {
	x0, y0, x1, y1, ok := r.clipRect(o.Left, o.Top, o.Width, o.Height)
	if !ok {
		return
	}
	dw, dh := x1-x0, y1-y0
	// Copy the source rectangle first so overlapping scrolls work.
	src := make([]uint32, int(dw*dh))
	dxOff := x0 - o.Left
	dyOff := y0 - o.Top
	for y := int32(0); y < dh; y++ {
		sy := o.YSrc + dyOff + y
		dstRow := src[y*dw:]
		if sy < 0 || sy >= int32(r.h) {
			continue
		}
		for x := int32(0); x < dw; x++ {
			sx := o.XSrc + dxOff + x
			if sx < 0 || sx >= int32(r.w) {
				continue
			}
			dstRow[x] = r.px[int(sy)*r.w+int(sx)]
		}
	}
	code := o.Rop
	if code == 0xCC { // SRCCOPY fast path
		for y := int32(0); y < dh; y++ {
			row := r.px[int(y0+y)*r.w:]
			srow := src[y*dw : (y+1)*dw]
			copy(row[x0:x1], srow)
		}
	} else {
		for y := int32(0); y < dh; y++ {
			row := r.px[int(y0+y)*r.w:]
			srow := src[y*dw : (y+1)*dw]
			for x := int32(0); x < dw; x++ {
				row[x0+x] = rop3(0, srow[x], row[x0+x], code)
			}
		}
	}
	r.markDirty(x0, y0, x1, y1)
}

func (r *orderRenderer) brushCount() int {
	n := 0
	for _, b := range r.brushes {
		if b != nil {
			n++
		}
	}
	return n
}

func (r *orderRenderer) lookupCachedBitmap(cacheID uint8, cacheIndex uint16) *orderBitmap {
	return r.bitmaps[cacheKey{id: cacheID, idx: cacheIndex}]
}

func (r *orderRenderer) doMemBlt(o *pdu.MemBltOrder) {
	bm := r.lookupCachedBitmap(o.CacheID, o.CacheIndex)
	if bm == nil {
		r.dnote("memBltMISS id=%d idx=%d rect=(%d,%d,%d,%d)", o.CacheID, o.CacheIndex, o.Left, o.Top, o.Width, o.Height)
		r.warnOnce("memblt", "orders: MemBlt references missing bitmap cache entry", "cacheId", o.CacheID, "index", o.CacheIndex)
		return
	}
	x0, y0, x1, y1, ok := r.clipRect(o.Left, o.Top, o.Width, o.Height)
	if !ok {
		return
	}
	dxOff := x0 - o.Left
	dyOff := y0 - o.Top
	code := o.Rop
	for y := y0; y < y1; y++ {
		row := r.px[int(y)*r.w:]
		sy := o.YSrc + dyOff + (y - y0)
		for x := x0; x < x1; x++ {
			sx := o.XSrc + dxOff + (x - x0)
			var sp uint32
			if sx >= 0 && sx < int32(bm.w) && sy >= 0 && sy < int32(bm.h) {
				sp = bm.px[int(sy)*bm.w+int(sx)]
			}
			row[x] = rop3(0, sp, row[x], code)
		}
	}
	r.markDirty(x0, y0, x1, y1)
}

func (r *orderRenderer) doMem3Blt(o *pdu.Mem3BltOrder) {
	bm := r.lookupCachedBitmap(o.CacheID, o.CacheIndex)
	if bm == nil {
		r.dnote("mem3BltMISS id=%d idx=%d rect=(%d,%d,%d,%d) style=0x%02x", o.CacheID, o.CacheIndex, o.Left, o.Top, o.Width, o.Height, o.Brush.Style)
		r.warnOnce("mem3blt", "orders: Mem3Blt references missing bitmap cache entry", "cacheId", o.CacheID, "index", o.CacheIndex)
		return
	}
	x0, y0, x1, y1, ok := r.clipRect(o.Left, o.Top, o.Width, o.Height)
	if !ok {
		return
	}
	br := r.resolveBrush(&o.Brush, o.BackColor, o.ForeColor)
	dxOff := x0 - o.Left
	dyOff := y0 - o.Top
	code := o.Rop
	for y := y0; y < y1; y++ {
		row := r.px[int(y)*r.w:]
		sy := o.YSrc + dyOff + (y - y0)
		for x := x0; x < x1; x++ {
			sx := o.XSrc + dxOff + (x - x0)
			var sp uint32
			if sx >= 0 && sx < int32(bm.w) && sy >= 0 && sy < int32(bm.h) {
				sp = bm.px[int(sy)*bm.w+int(sx)]
			}
			var pp uint32
			if br.kind == brushPattern {
				pp = br.at(x, y)
			} else if br.kind == brushSolid {
				pp = br.solid
			}
			row[x] = rop3(pp, sp, row[x], code)
		}
	}
	r.markDirty(x0, y0, x1, y1)
}

// applyRop2 applies a 16-bit ROP2 mode to a pen color and destination pixel.
func applyRop2(rop2 uint8, pen, dst uint32) uint32 {
	pen &= 0x00FFFFFF
	dst &= 0x00FFFFFF
	var out uint32
	switch rop2 & 0x0F {
	case 1: // R2_BLACK
		out = 0
	case 2: // R2_NOTMERGEPEN
		out = ^(dst | pen)
	case 3: // R2_MASKNOTPEN
		out = dst & ^pen
	case 4: // R2_NOTCOPYPEN
		out = ^pen
	case 5: // R2_MASKPENNOT
		out = pen & ^dst
	case 6: // R2_NOT
		out = ^dst
	case 7: // R2_XORPEN
		out = dst ^ pen
	case 8: // R2_NOTMASKPEN
		out = ^(dst & pen)
	case 9: // R2_MASKPEN
		out = dst & pen
	case 10: // R2_NOTXORPEN
		out = ^(dst ^ pen)
	case 11: // R2_NOP
		out = dst
	case 12: // R2_MERGENOTPEN
		out = dst | ^pen
	case 13: // R2_COPYPEN
		out = pen
	case 14: // R2_MERGEPENNOT
		out = pen | ^dst
	case 15: // R2_MERGEPEN
		out = dst | pen
	default: // R2_WHITE
		out = 0x00FFFFFF
	}
	return out | 0xFF000000
}

// putLinePixel blends one pen pixel with ROP2 inside the clip rectangle.
func (r *orderRenderer) putLinePixel(x, y int32, pen uint32, rop2 uint8) {
	if x < 0 || y < 0 || x >= int32(r.w) || y >= int32(r.h) {
		return
	}
	if r.clip != nil {
		c := *r.clip
		if x < c[0] || y < c[1] || x >= c[2] || y >= c[3] {
			return
		}
	}
	i := int(y)*r.w + int(x)
	r.px[i] = applyRop2(rop2, pen, r.px[i]) | 0xFF000000
}

// drawLine draws a line from (x0,y0) to (x1,y1) with the given width/pen/rop
// using Bresenham's algorithm. Thick lines are drawn as horizontal/vertical
// bars for axis-aligned segments and as square stamps for diagonal segments.
func (r *orderRenderer) drawLine(x0, y0, x1, y1 int32, pen uint32, rop2 uint8, width int32) {
	if width < 1 {
		width = 1
	}
	// axis-aligned fast paths (window borders are always axis-aligned)
	if y0 == y1 {
		if x0 > x1 {
			x0, x1 = x1, x0
		}
		ya := y0 - (width-1)/2
		for yy := ya; yy < ya+width; yy++ {
			for x := x0; x <= x1; x++ {
				r.putLinePixel(x, yy, pen, rop2)
			}
		}
		r.markDirty(clampI32(x0-(width-1)/2, 0, int32(r.w)), clampI32(ya, 0, int32(r.h)), clampI32(x1+width, 0, int32(r.w)), clampI32(ya+width, 0, int32(r.h)))
		return
	}
	if x0 == x1 {
		if y0 > y1 {
			y0, y1 = y1, y0
		}
		xa := x0 - (width-1)/2
		for xx := xa; xx < xa+width; xx++ {
			for y := y0; y <= y1; y++ {
				r.putLinePixel(xx, y, pen, rop2)
			}
		}
		r.markDirty(clampI32(xa, 0, int32(r.w)), clampI32(y0-(width-1)/2, 0, int32(r.h)), clampI32(xa+width, 0, int32(r.w)), clampI32(y1+width, 0, int32(r.h)))
		return
	}
	dx := absI32(x1 - x0)
	dy := -absI32(y1 - y0)
	sx := int32(1)
	if x0 > x1 {
		sx = -1
	}
	sy := int32(1)
	if y0 > y1 {
		sy = -1
	}
	err := dx + dy
	minX, minY := minI32(x0, x1), minI32(y0, y1)
	maxX, maxY := maxI32(x0, x1), maxI32(y0, y1)
	off := -(width - 1) / 2
	for {
		for oy := int32(0); oy < width; oy++ {
			for ox := int32(0); ox < width; ox++ {
				r.putLinePixel(x0+off+ox, y0+off+oy, pen, rop2)
			}
		}
		if x0 == x1 && y0 == y1 {
			break
		}
		e2 := 2 * err
		if e2 >= dy {
			err += dy
			x0 += sx
		}
		if e2 <= dx {
			err += dx
			y0 += sy
		}
	}
	r.markDirty(clampI32(minX-(width-1)/2, 0, int32(r.w)), clampI32(minY-(width-1)/2, 0, int32(r.h)),
		clampI32(maxX+(width+1)/2+1, 0, int32(r.w)), clampI32(maxY+(width+1)/2+1, 0, int32(r.h)))
}

func (r *orderRenderer) doLineTo(o *pdu.LineToOrder) {
	width := int32(o.PenWidth)
	if width < 1 {
		width = 1
	}
	r.drawLine(o.XStart, o.YStart, o.XEnd, o.YEnd, colorRefToPixel(o.PenColor), o.Rop2, width)
}

func (r *orderRenderer) doPolyline(o *pdu.PolylineOrder) {
	width := int32(o.PenWidth)
	if width < 1 {
		width = 1
	}
	x, y := o.XStart, o.YStart
	for _, p := range o.Points {
		nx, ny := x+p.X, y+p.Y
		r.drawLine(x, y, nx, ny, colorRefToPixel(o.PenColor), o.Rop2, width)
		x, y = nx, ny
	}
}

// doPolygon fills a polygon (even-odd rule) with the resolved brush. The
// outline is not drawn (FreeRDP does not implement polygon orders either).
func (r *orderRenderer) doPolygon(xStart, yStart int32, pts []pdu.DeltaPoint, rop2 uint8, _ any, br *resolvedBrush) {
	if len(pts) < 2 || br == nil || br.kind == brushNull {
		return
	}
	xs := make([]int32, 0, len(pts)+1)
	ys := make([]int32, 0, len(pts)+1)
	x, y := xStart, yStart
	xs = append(xs, x)
	ys = append(ys, y)
	for _, p := range pts {
		x += p.X
		y += p.Y
		xs = append(xs, x)
		ys = append(ys, y)
	}
	r.fillPolygon(xs, ys, br)
}

func (r *orderRenderer) fillPolygon(xs, ys []int32, br *resolvedBrush) {
	n := len(xs)
	if n < 3 {
		return
	}
	minY, maxY := ys[0], ys[0]
	for _, y := range ys {
		if y < minY {
			minY = y
		}
		if y > maxY {
			maxY = y
		}
	}
	if minY < 0 {
		minY = 0
	}
	if maxY >= int32(r.h) {
		maxY = int32(r.h) - 1
	}
	type span struct{ x0, x1 int32 }
	spans := make([]span, 0, 16)
	for y := minY; y <= maxY; y++ {
		spans = spans[:0]
		// scan edges against horizontal line y+0.5
		fy := float64(y) + 0.5
		for i := 0; i < n; i++ {
			j := (i + 1) % n
			y0, y1 := float64(ys[i]), float64(ys[j])
			x0, x1 := float64(xs[i]), float64(xs[j])
			if (y0 <= fy && y1 > fy) || (y1 <= fy && y0 > fy) {
				t := (fy - y0) / (y1 - y0)
				xi := x0 + t*(x1-x0)
				var xa int32 = int32(xi)
				if xi < 0 {
					xa = int32(xi) - 1
				}
				spans = append(spans, span{xa, xa + 1})
			}
		}
		// sort spans by x0 (insertion sort; few spans)
		for i := 1; i < len(spans); i++ {
			for j := i; j > 0 && spans[j].x0 < spans[j-1].x0; j-- {
				spans[j], spans[j-1] = spans[j-1], spans[j]
			}
		}
		for i := 0; i+1 < len(spans); i += 2 {
			x0, x1 := spans[i].x0, spans[i+1].x0
			if x0 < 0 {
				x0 = 0
			}
			if x1 > int32(r.w) {
				x1 = int32(r.w)
			}
			if r.clip != nil {
				c := *r.clip
				if x0 < c[0] {
					x0 = c[0]
				}
				if x1 > c[2] {
					x1 = c[2]
				}
				if y < c[1] || y >= c[3] {
					continue
				}
			}
			if x1 <= x0 {
				continue
			}
			row := r.px[int(y)*r.w:]
			for x := x0; x < x1; x++ {
				row[x] = br.at(x, y) | 0xFF000000
			}
			r.markDirty(x0, y, x1, y+1)
		}
	}
}

func (r *orderRenderer) doEllipse(left, top, right, bottom int32, _ any, br *resolvedBrush) {
	if br == nil || br.kind == brushNull {
		return
	}
	w := right - left + 1
	h := bottom - top + 1
	if w <= 0 || h <= 0 {
		return
	}
	rx := float64(w) / 2
	ry := float64(h) / 2
	cx := float64(left) + rx
	cy := float64(top) + ry
	for y := top; y <= bottom; y++ {
		dy := (float64(y) + 0.5 - cy) / ry
		if dy*dy > 1 {
			continue
		}
		dx := rx * sqrtF(1-dy*dy)
		x0 := int32(cx - dx)
		x1 := int32(cx + dx)
		if x0 < 0 {
			x0 = 0
		}
		if x1 > int32(r.w) {
			x1 = int32(r.w)
		}
		if r.clip != nil {
			c := *r.clip
			if x0 < c[0] {
				x0 = c[0]
			}
			if x1 > c[2] {
				x1 = c[2]
			}
			if y < c[1] || y >= c[3] {
				continue
			}
		}
		if x1 <= x0 || y < 0 || y >= int32(r.h) {
			continue
		}
		row := r.px[int(y)*r.w:]
		for x := x0; x < x1; x++ {
			row[x] = br.at(x, y) | 0xFF000000
		}
		r.markDirty(x0, y, x1, y+1)
	}
}

func clampI32(v, lo, hi int32) int32 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func absI32(v int32) int32 {
	if v < 0 {
		return -v
	}
	return v
}

func minI32(a, b int32) int32 {
	if a < b {
		return a
	}
	return b
}

func maxI32(a, b int32) int32 {
	if a > b {
		return a
	}
	return b
}

// sqrtF is a small Newton-Raphson square root to avoid importing math for a
// couple of calls.
func sqrtF(v float64) float64 {
	if v <= 0 {
		return 0
	}
	x := v
	for i := 0; i < 24; i++ {
		x = 0.5 * (x + v/x)
	}
	return x
}