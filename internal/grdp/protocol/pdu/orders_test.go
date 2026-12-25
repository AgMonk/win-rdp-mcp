package pdu

import (
	"bytes"
	"encoding/binary"
	"github.com/stubbedev/win-rdp-mcp/internal/grdp/core"
	"testing"
)

type orderBuf struct {
	b bytes.Buffer
}

func (o *orderBuf) len() int { return o.b.Len() }

func (o *orderBuf) u8(v uint8) { o.b.WriteByte(v) }
func (o *orderBuf) u16(v uint16) {
	var t [2]byte
	binary.LittleEndian.PutUint16(t[:], v)
	o.b.Write(t[:])
}
func (o *orderBuf) i16(v int16) { o.u16(uint16(v)) }
func (o *orderBuf) u32(v uint32) {
	var t [4]byte
	binary.LittleEndian.PutUint32(t[:], v)
	o.b.Write(t[:])
}
func (o *orderBuf) color(v uint32) { o.u8(uint8(v)); o.u8(uint8(v >> 8)); o.u8(uint8(v >> 16)) }
func (o *orderBuf) raw(b ...byte)  { o.b.Write(b) }
func (o *orderBuf) bytes(p []byte) { o.b.Write(p) }

// secondaryOrder appends a secondary order with the 5-byte header
// (orderLength, extraFlags, orderType) and payload; orderLength is encoded as
// payloadLen-7 as required by MS-RDPEGDI.
func (o *orderBuf) secondaryOrder(extraFlags uint16, orderType uint8, payload []byte) {
	o.u8(TS_STANDARD | TS_SECONDARY)
	orderLength := len(payload) - 7
	o.i16(int16(orderLength))
	o.u16(extraFlags)
	o.u8(orderType)
	o.bytes(payload)
}

// decodeOrders builds a fast-path ORDERS update payload (numberOrders u16
// followed by the raw order bytes) and decodes it.
func decodeOrders(t *testing.T, orders []byte, dec *OrderDecoder, numberOrders int) []OrderPdu {
	t.Helper()
	payload := make([]byte, 2+len(orders))
	binary.LittleEndian.PutUint16(payload[:2], uint16(numberOrders))
	copy(payload[2:], orders)
	pdu := &FastPathOrdersPDU{decoder: dec}
	if err := pdu.Unpack(bytes.NewReader(payload)); err != nil {
		t.Fatalf("Unpack: %v", err)
	}
	return pdu.OrderPdus
}

func TestDecodePrimaryOrders(t *testing.T) {
	ob := &orderBuf{}

	// 1. PatBlt with full field set + inline solid brush (style 0).
	ob.u8(TS_STANDARD | TS_TYPE_CHANGE)
	ob.u8(ORDER_TYPE_PATBLT)
	ob.u16(0x03FF) // fields 1..10 (coords, rop, back, fore, brush x/y/style)
	ob.i16(10)
	ob.i16(20)
	ob.i16(100)
	ob.i16(30)
	ob.u8(0xF0)          // PATCOPY
	ob.color(0x00112233) // back
	ob.color(0x00445566) // fore
	ob.u8(1)             // brush.x
	ob.u8(2)             // brush.y
	ob.u8(0)             // brush.style = BS_SOLID

	// 2. PatBlt replay: no type change, no field flags at all (zero byte bits).
	ob.u8(TS_STANDARD | TS_DELTA_COORDINATES | TS_ZERO_FIELD_BYTE_BIT0 | TS_ZERO_FIELD_BYTE_BIT1)

	// 3. OpaqueRect: color split over fields 5,6,7.
	ob.u8(TS_STANDARD | TS_TYPE_CHANGE)
	ob.u8(ORDER_TYPE_OPAQUE_RECT)
	ob.u8(0x7F)
	ob.i16(0)
	ob.i16(0)
	ob.i16(50)
	ob.i16(10)
	ob.u8(0x10) // blue
	ob.u8(0x20) // green
	ob.u8(0x30) // red

	// 4. MemBlt (all 9 fields).
	ob.u8(TS_STANDARD | TS_TYPE_CHANGE)
	ob.u8(ORDER_TYPE_MEMBLT)
	ob.u16(0x01FF)
	ob.u16(0x0001) // cacheId=1, colorIndex=0
	ob.i16(5)
	ob.i16(6)
	ob.i16(7)
	ob.i16(8)
	ob.u8(0xCC) // SRCCOPY
	ob.i16(2)
	ob.i16(3)
	ob.u16(0x0102) // cacheIndex

	// 5. LineTo.
	ob.u8(TS_STANDARD | TS_TYPE_CHANGE)
	ob.u8(ORDER_TYPE_LINE_TO)
	ob.u16(0x03FF)
	ob.u16(1) // backMode
	ob.i16(0)
	ob.i16(10)
	ob.i16(100)
	ob.i16(10)
	ob.color(0x00000000) // backColor
	ob.u8(13)            // R2_COPYPEN
	ob.u8(0)             // penStyle
	ob.u8(1)             // penWidth
	ob.color(0x0000FF00) // green pen

	// 6. ScrBlt.
	ob.u8(TS_STANDARD | TS_TYPE_CHANGE)
	ob.u8(ORDER_TYPE_SCRBLT)
	ob.u8(0x7F)
	ob.i16(30)
	ob.i16(40)
	ob.i16(20)
	ob.i16(15)
	ob.u8(0xCC)
	ob.i16(5)
	ob.i16(6)

	// 7. Altsec frame marker.
	ob.u8(ORDER_TYPE_FRAME_MARKER << 2)
	ob.u32(0x00000001)

	dec := &OrderDecoder{}
	orders := decodeOrders(t, ob.b.Bytes(), dec, 7)
	if len(orders) != 7 {
		t.Fatalf("got %d orders, want 7", len(orders))
	}

	p0, ok := orders[0].Primary.(*PatBltOrder)
	if !ok {
		t.Fatalf("order0 type %T", orders[0].Primary)
	}
	if p0.Left != 10 || p0.Top != 20 || p0.Width != 100 || p0.Height != 30 {
		t.Errorf("patblt rect = %+v", p0)
	}
	if p0.Rop != 0xF0 || p0.BackColor != 0x00112233 || p0.ForeColor != 0x00445566 {
		t.Errorf("patblt colors/rop = %+v", p0)
	}
	if p0.Brush.X != 1 || p0.Brush.Y != 2 || p0.Brush.Style != 0 {
		t.Errorf("patblt brush = %+v", p0.Brush)
	}

	p1, ok := orders[1].Primary.(*PatBltOrder)
	if !ok {
		t.Fatalf("order1 type %T", orders[1].Primary)
	}
	if p1.Left != 10 || p1.Top != 20 || p1.Width != 100 || p1.Height != 30 || p1.Rop != 0xF0 {
		t.Errorf("replayed patblt = %+v", p1)
	}

	or, ok := orders[2].Primary.(*OpaqueRectOrder)
	if !ok {
		t.Fatalf("order2 type %T", orders[2].Primary)
	}
	if or.Left != 0 || or.Top != 0 || or.Width != 50 || or.Height != 10 || or.Color != 0x00302010 {
		t.Errorf("opaquerect = %+v", or)
	}

	mb, ok := orders[3].Primary.(*MemBltOrder)
	if !ok {
		t.Fatalf("order3 type %T", orders[3].Primary)
	}
	if mb.CacheID != 1 || mb.ColorIndex != 0 || mb.Left != 5 || mb.Top != 6 || mb.Width != 7 || mb.Height != 8 ||
		mb.Rop != 0xCC || mb.XSrc != 2 || mb.YSrc != 3 || mb.CacheIndex != 0x0102 {
		t.Errorf("memblt = %+v", mb)
	}

	lt, ok := orders[4].Primary.(*LineToOrder)
	if !ok {
		t.Fatalf("order4 type %T", orders[4].Primary)
	}
	if lt.XStart != 0 || lt.YStart != 10 || lt.XEnd != 100 || lt.YEnd != 10 || lt.Rop2 != 13 || lt.PenWidth != 1 || lt.PenColor != 0x0000FF00 {
		t.Errorf("lineto = %+v", lt)
	}

	sb, ok := orders[5].Primary.(*ScrBltOrder)
	if !ok {
		t.Fatalf("order5 type %T", orders[5].Primary)
	}
	if sb.Left != 30 || sb.Top != 40 || sb.Width != 20 || sb.Height != 15 || sb.Rop != 0xCC || sb.XSrc != 5 || sb.YSrc != 6 {
		t.Errorf("scrblt = %+v", sb)
	}

	if orders[6].Kind != OrderKindAltSec || orders[6].Type != ORDER_TYPE_FRAME_MARKER || orders[6].FrameMarker == nil || orders[6].FrameMarker.Action != 1 {
		t.Errorf("altsec order6 = %+v", orders[6])
	}
}

func TestDecodeDeltaCoordinates(t *testing.T) {
	ob := &orderBuf{}
	// ScrBlt base.
	ob.u8(TS_STANDARD | TS_TYPE_CHANGE)
	ob.u8(ORDER_TYPE_SCRBLT)
	ob.u8(0x7F)
	ob.i16(100)
	ob.i16(100)
	ob.i16(50)
	ob.i16(40)
	ob.u8(0xCC)
	ob.i16(10)
	ob.i16(20)

	// Delegated: only left/top/width change, delta coordinates.
	ob.u8(TS_STANDARD | TS_DELTA_COORDINATES)
	ob.u8(0x07) // fields 1,2,3
	ob.u8(0x05) // left += 5
	ob.u8(0xFB) // top += -5 (int8)
	ob.u8(0x0A) // width += 10

	dec := &OrderDecoder{}
	orders := decodeOrders(t, ob.b.Bytes(), dec, 2)
	if len(orders) != 2 {
		t.Fatalf("got %d orders", len(orders))
	}
	sb := orders[1].Primary.(*ScrBltOrder)
	if sb.Left != 105 || sb.Top != 95 || sb.Width != 60 || sb.Height != 40 {
		t.Errorf("delta scrblt = %+v", sb)
	}
	if sb.Rop != 0xCC || sb.XSrc != 10 || sb.YSrc != 20 {
		t.Errorf("delta scrblt retained fields = %+v", sb)
	}
}

func TestDecodeBounds(t *testing.T) {
	ob := &orderBuf{}
	ob.u8(TS_STANDARD | TS_TYPE_CHANGE | TS_BOUNDS)
	ob.u8(ORDER_TYPE_OPAQUE_RECT)
	ob.u8(0x0F) // left, top, width, height
	// bounds flags: left, top, right, bottom absolute
	ob.u8(0x0F)
	ob.i16(1)
	ob.i16(2)
	ob.i16(30)
	ob.i16(40)
	ob.i16(5)
	ob.i16(5)
	ob.i16(20)
	ob.i16(10)

	orders := decodeOrders(t, ob.b.Bytes(), &OrderDecoder{}, 1)
	if len(orders) != 1 || !orders[0].HasBounds {
		t.Fatalf("orders = %+v", orders)
	}
	if orders[0].Bounds != (OrderBounds{Left: 1, Top: 2, Right: 30, Bottom: 40}) {
		t.Errorf("bounds = %+v", orders[0].Bounds)
	}
}

func TestDecodeCacheBitmapV2Uncompressed(t *testing.T) {
	ob := &orderBuf{}
	payload := &orderBuf{}
	payload.u8(2) // width = 2
	payload.u8(1) // height = 1
	payload.u8(8) // length = 8
	payload.u8(5) // cacheIndex = 5
	payload.raw(0x11, 0x22, 0x33, 0xFF, 0x44, 0x55, 0x66, 0xFF)
	// extraFlags: cacheId=0 | bppId=6 (32bpp)<<3 = 0x30
	ob.secondaryOrder(0x0030, ORDER_TYPE_BITMAP_UNCOMPRESSED_V2, payload.b.Bytes())

	orders := decodeOrders(t, ob.b.Bytes(), &OrderDecoder{}, 1)
	if len(orders) != 1 {
		t.Fatalf("got %d orders", len(orders))
	}
	cb, ok := orders[0].Secondary.(*CacheBitmapOrder)
	if !ok {
		t.Fatalf("secondary type %T", orders[0].Secondary)
	}
	if cb.CacheID != 0 || cb.CacheIndex != 5 || cb.Width != 2 || cb.Height != 1 || cb.Bpp != 32 {
		t.Errorf("cache bitmap = %+v", cb)
	}
	if len(cb.BGRA) != 8 {
		t.Fatalf("BGRA len = %d", len(cb.BGRA))
	}
	if cb.BGRA[0] != 0x11 || cb.BGRA[1] != 0x22 || cb.BGRA[2] != 0x33 || cb.BGRA[3] != 0xFF {
		t.Errorf("pixel0 = %x", cb.BGRA[:4])
	}
	if cb.BGRA[4] != 0x44 || cb.BGRA[5] != 0x55 || cb.BGRA[6] != 0x66 {
		t.Errorf("pixel1 = %x", cb.BGRA[4:8])
	}
}

func TestDecodeCacheBitmapV2MultiByteFields(t *testing.T) {
	ob := &orderBuf{}
	payload := &orderBuf{}
	// width=300 encoded as 2-byte unsigned: 0x80|(300>>8)=0x81, 300&0xFF=0x2C
	payload.u8(0x81)
	payload.u8(0x2C)
	// height=1
	payload.u8(0x01)
	// length=300*1*4=1200, 4-byte unsigned 2-byte form: 0x40|(1200>>8=4), 1200&0xFF=0xB0
	payload.u8(0x44)
	payload.u8(0xB0)
	// cacheIndex=0x1234 two-byte unsigned: 0x92,0x34
	payload.u8(0x92)
	payload.u8(0x34)
	payload.bytes(make([]byte, 1200))
	// flags: cacheId=2, bppId=6 -> 0x30 | 0x02 = 0x32
	ob.secondaryOrder(0x0032, ORDER_TYPE_BITMAP_UNCOMPRESSED_V2, payload.b.Bytes())

	orders := decodeOrders(t, ob.b.Bytes(), &OrderDecoder{}, 1)
	cb := orders[0].Secondary.(*CacheBitmapOrder)
	if cb.CacheID != 2 || cb.CacheIndex != 0x1234 || cb.Width != 300 || cb.Height != 1 {
		t.Errorf("cb = %+v", cb)
	}
	if len(cb.BGRA) != 1200 {
		t.Errorf("bgra len = %d", len(cb.BGRA))
	}
}

func TestDecodeCacheBrush(t *testing.T) {
	ob := &orderBuf{}
	payload := &orderBuf{}
	payload.u8(3) // index
	payload.u8(BMF_1BPP)
	payload.u8(8)
	payload.u8(8)
	payload.u8(0)
	payload.u8(8) // length
	payload.raw(0x80, 0x40, 0x20, 0x10, 0x08, 0x04, 0x02, 0x01)
	ob.secondaryOrder(0, ORDER_TYPE_CACHE_BRUSH, payload.b.Bytes())

	orders := decodeOrders(t, ob.b.Bytes(), &OrderDecoder{}, 1)
	cbr, ok := orders[0].Secondary.(*CacheBrushOrder)
	if !ok {
		t.Fatalf("secondary type %T", orders[0].Secondary)
	}
	if cbr.Index != 3 || cbr.Bpp != 1 || len(cbr.Data) != 8 {
		t.Fatalf("cache brush = %+v", cbr)
	}
	// Rows are read in reverse: first wire byte is row 7.
	if cbr.Data[0] != 0x01 || cbr.Data[7] != 0x80 {
		t.Errorf("brush rows = %x", cbr.Data)
	}
}

func TestDecodePatBltWithCachedBrush(t *testing.T) {
	ob := &orderBuf{}
	ob.u8(TS_STANDARD | TS_TYPE_CHANGE)
	ob.u8(ORDER_TYPE_PATBLT)
	// fields: coords(1-4), rop(5), back(6), fore(7), brush hatch(11 -> bit10 = 0x400)
	ob.u16(0x067F) // fields 1-7 + brush style(10) + brush hatch/index(11)
	ob.i16(0)
	ob.i16(0)
	ob.i16(8)
	ob.i16(8)
	ob.u8(0x5A) // PATINVERT
	ob.color(0x000000FF)
	ob.color(0x00FF0000)
	ob.u8(0x83) // style = CACHED_BRUSH | BMF_8BPP
	ob.u8(7)    // hatch = cached brush index

	orders := decodeOrders(t, ob.b.Bytes(), &OrderDecoder{}, 1)
	p := orders[0].Primary.(*PatBltOrder)
	if p.Brush.Style&0x80 == 0 || p.Brush.Index != 7 || p.Brush.Bpp != 8 {
		t.Errorf("cached brush = %+v", p.Brush)
	}
}

// TestDecodeRealWin7FirstBatch replays the first fast-path ORDERS batch that
// Windows 7 sends right after session setup (captured with WIN_RDP_DIAG=1):
// FrameMarker, a DO_NOT_CACHE CacheBitmapV2C stored in the waiting-list slot
// (0x7FFF), a MemBlt with TS_BOUNDS delta edges reading that bitmap, and a
// closing FrameMarker.
func TestDecodeRealWin7FirstBatch(t *testing.T) {
	payload := []byte{
		0x04, 0x00,
		0x36, 0x00, 0x00, 0x00, 0x00,
		0x03, 0x04, 0x00, 0x30, 0x0c, 0x05, 0x10, 0x01, 0x40, 0x05, 0xff, 0xff, 0x10, 0x01, 0x01, 0x01, 0x01,
		0x1d, 0x0d, 0x38, 0x01, 0xc0, 0x10, 0x01, 0x10, 0x01, 0xcc, 0xff, 0x7f,
		0x36, 0x01, 0x00, 0x00, 0x00,
	}
	dec := &OrderDecoder{}
	p := &FastPathOrdersPDU{decoder: dec}
	if err := p.Unpack(bytes.NewReader(payload)); err != nil {
		t.Fatalf("Unpack: %v", err)
	}
	if len(p.OrderPdus) != 4 {
		t.Fatalf("orders = %d, want 4", len(p.OrderPdus))
	}
	if o := p.OrderPdus[0]; o.Kind != OrderKindAltSec || o.Type != ORDER_TYPE_FRAME_MARKER || o.FrameMarker == nil || o.FrameMarker.Action != 0 {
		t.Fatalf("order0 = %+v", p.OrderPdus[0])
	}
	cb, ok := p.OrderPdus[1].Secondary.(*CacheBitmapOrder)
	if !ok {
		t.Fatalf("order1 secondary = %T", p.OrderPdus[1].Secondary)
	}
	if cb.Version != 2 || !cb.Compressed || cb.CacheID != 0 || cb.Bpp != 32 || cb.Width != 16 || cb.Height != 1 || cb.CacheIndex != BitmapCacheWaitingListIndex || !cb.DoNotCache {
		t.Fatalf("cache bitmap = %+v", cb)
	}
	mb, ok := p.OrderPdus[2].Primary.(*MemBltOrder)
	if !ok {
		t.Fatalf("order2 primary = %T", p.OrderPdus[2].Primary)
	}
	if mb.Left != 0 || mb.Top != 0 || mb.Width != 16 || mb.Height != 1 || mb.Rop != 0xCC || mb.CacheIndex != BitmapCacheWaitingListIndex || mb.CacheID != 0 {
		t.Fatalf("memblt = %+v", mb)
	}
	if !p.OrderPdus[2].HasBounds {
		t.Fatalf("order2 should carry bounds")
	}
	if b := p.OrderPdus[2].Bounds; b.Left != 0 || b.Top != 0 || b.Right != 16 || b.Bottom != 1 {
		t.Fatalf("bounds = %+v, want right=16 bottom=1", b)
	}
	if o := p.OrderPdus[3]; o.FrameMarker == nil || o.FrameMarker.Action != 1 {
		t.Fatalf("order3 = %+v", p.OrderPdus[3])
	}
}

// TestBoundsDeltaEdges checks the TS_BOUNDS delta encoding: an edge whose
// absolute bit is clear but whose delta bit is set consumes one signed byte.
func TestBoundsDeltaEdges(t *testing.T) {
	ob := &orderBuf{}
	// DstBlt establishing the clip bounds: left=10 top=20 right=110 bottom=70.
	ob.u8(TS_STANDARD | TS_TYPE_CHANGE | TS_BOUNDS)
	ob.u8(ORDER_TYPE_DSTBLT)
	ob.u8(0x1F) // fields 1-5
	ob.u8(0x0F) // bounds flags: all four absolute
	ob.i16(10)
	ob.i16(20)
	ob.i16(110)
	ob.i16(70)
	ob.i16(0)
	ob.i16(0)
	ob.i16(50)
	ob.i16(30)
	ob.u8(0xF0)
	// MemBlt whose bounds shrink the right/bottom edges by deltas only
	// (flags 0x40|0x80 = delta-right, delta-bottom).
	ob.u8(TS_STANDARD | TS_TYPE_CHANGE | TS_BOUNDS)
	ob.u8(ORDER_TYPE_MEMBLT)
	ob.u16(0x00C0) // fields 7 (xSrc) and 8 (ySrc)
	ob.u8(0xC0)
	ob.u8(0xF6) // right delta = -10
	ob.u8(0xF0) // bottom delta = -16
	ob.i16(3)
	ob.i16(4)

	orders := decodeOrders(t, ob.b.Bytes(), &OrderDecoder{}, 2)
	if len(orders) != 2 {
		t.Fatalf("orders = %d", len(orders))
	}
	if b := orders[1].Bounds; b.Left != 10 || b.Top != 20 || b.Right != 100 || b.Bottom != 54 {
		t.Fatalf("bounds = %+v, want {10 20 100 54}", b)
	}
	mb := orders[1].Primary.(*MemBltOrder)
	if mb.XSrc != 3 || mb.YSrc != 4 {
		t.Fatalf("memblt xs/ys = %d,%d want 3,4", mb.XSrc, mb.YSrc)
	}
}

// TestDeltaSignedDecoding checks the 2-byte signed encoding used by delta
// point lists: bit 7 = continuation, bit 6 = sign, low 6 bits = magnitude.
func TestDeltaSignedDecoding(t *testing.T) {
	cases := []struct {
		in   []byte
		want int32
	}{
		{[]byte{0x05}, 5},
		{[]byte{0x45}, -5},
		{[]byte{0x3F}, 63},
		{[]byte{0x7F}, -63},
		{[]byte{0x85, 0x20}, 0x520},
		{[]byte{0xC5, 0x20}, -0x520},
		{[]byte{0xFF, 0xFF}, -0x3FFF},
		{[]byte{0x80, 0x00}, 0},
	}
	for _, c := range cases {
		r := &orderReader{b: c.in}
		if got := r.delta(); got != c.want {
			t.Errorf("delta(% x) = %d, want %d", c.in, got, c.want)
		}
		if r.err != nil {
			t.Errorf("delta(% x) err = %v", c.in, r.err)
		}
	}
}

// TestCacheBitmapV2CacheIDUsesThreeBits pins cacheId to flags bits 0-2 (the
// client advertises 5 cache cells, FreeRDP uses flags & 0x0007).
func TestCacheBitmapV2CacheIDUsesThreeBits(t *testing.T) {
	pb := &orderBuf{}
	pb.u8(1) // width
	pb.u8(1) // height (2byte_unsigned: 1)
	pb.u8(4) // bitmapLength (4byte_unsigned: 4)
	pb.u8(9) // cacheIndex (2byte_unsigned: 9)
	pb.bytes([]byte{0xAA, 0xBB, 0xCC, 0xDD})
	ob := &orderBuf{}
	ob.secondaryOrder(0x0004|0x0030, ORDER_TYPE_BITMAP_UNCOMPRESSED_V2, pb.b.Bytes())
	orders := decodeOrders(t, ob.b.Bytes(), &OrderDecoder{}, 1)
	cb, ok := orders[0].Secondary.(*CacheBitmapOrder)
	if !ok {
		t.Fatalf("secondary = %T", orders[0].Secondary)
	}
	if cb.CacheID != 4 || cb.CacheIndex != 9 {
		t.Fatalf("cacheId=%d index=%d, want 4,9", cb.CacheID, cb.CacheIndex)
	}
}

// TestWin7CompactMemBltBoundsRun replays the exact 6-byte order encoding Win7
// emits for a left-to-right run of glyph MemBlts:
//
//	55 02 50 40 40 40
//
// i.e. controlFlags=STANDARD|BOUNDS|DELTA_COORDS|ZERO_FIELD_BYTE_BIT0,
// fieldFlags=0x02 (only field 2 = leftRect present), bounds flags 0x50
// (delta-left +64, delta-right +64), then the MemBlt left delta +64. Every
// other field (top, width, height, rop, xsrc, ysrc, cacheIndex, cacheId)
// persists from the previous MemBlt. Before the bounds-delta fix this whole
// run desynchronised the order stream.
func TestWin7CompactMemBltBoundsRun(t *testing.T) {
	ob := &orderBuf{}
	// Order 0: MemBlt with all fields, carrying absolute bounds 0,0..1000,999.
	ob.u8(TS_STANDARD | TS_TYPE_CHANGE | TS_BOUNDS)
	ob.u8(ORDER_TYPE_MEMBLT)
	ob.u16(0x01FF) // fields 1..9
	ob.u8(0x0F)    // bounds: all absolute
	ob.i16(0)
	ob.i16(0)
	ob.i16(1000)
	ob.i16(999)
	ob.u16(0x0002) // cacheId=2, colorIndex=0
	ob.i16(0)      // left
	ob.i16(0)      // top
	ob.i16(80)     // width
	ob.i16(23)     // height
	ob.u8(0xCC)    // rop
	ob.i16(0)      // xsrc
	ob.i16(0)      // ysrc
	ob.u16(0x7FFF) // cacheIndex (waiting list)

	// Orders 1..4: the compact 6-byte form repeated.
	for i := 0; i < 4; i++ {
		ob.raw(0x55, 0x02, 0x50, 0x40, 0x40, 0x40)
	}
	orders := decodeOrders(t, ob.b.Bytes(), &OrderDecoder{}, 5)
	if len(orders) != 5 {
		t.Fatalf("orders = %d, want 5", len(orders))
	}
	for i, o := range orders {
		mb, ok := o.Primary.(*MemBltOrder)
		if !ok {
			t.Fatalf("order %d primary = %T", i, o.Primary)
		}
		wantLeft := int32(64 * i)
		if mb.Left != wantLeft || mb.Top != 0 || mb.Width != 80 || mb.Height != 23 ||
			mb.Rop != 0xCC || mb.XSrc != 0 || mb.YSrc != 0 || mb.CacheIndex != 0x7FFF ||
			mb.CacheID != 2 || mb.ColorIndex != 0 {
			t.Fatalf("order %d memblt = %+v (want left=%d, persisted rest)", i, mb, wantLeft)
		}
		if !o.HasBounds {
			t.Fatalf("order %d missing bounds", i)
		}
		// Order 0 sets bounds {0,0,1000,999}; orders 1..4 grow left+right by 64.
		wantBounds := OrderBounds{Left: wantLeft, Top: 0, Right: 1000 + wantLeft, Bottom: 999}
		if o.Bounds != wantBounds {
			t.Fatalf("order %d bounds = %+v, want %+v", i, o.Bounds, wantBounds)
		}
	}
}

// TestDecodeBitmapOrientation pins the row order of decodeBitmapToBGRA:
// compressed (RLE) streams arrive bottom-up on the wire and core.DecompressInto
// already reverses them to top-down, so they must NOT be flipped again;
// uncompressed wire data stays bottom-up and must be reversed.
func TestDecodeBitmapOrientation(t *testing.T) {
	// 16bpp RLE "copy 4 pixels" (opcode 0x84 = copy|4): wire order is bottom
	// row first; core.DecompressInto reverses it to top-down.
	rle := []byte{0x84, 1, 2, 3, 4, 5, 6, 7, 8}
	if raw := core.DecompressInto(rle, nil, 2, 2, 2); !bytes.Equal(raw, []byte{0x06, 0x05, 0x08, 0x07, 0x02, 0x01, 0x04, 0x03}) {
		t.Fatalf("core.DecompressInto orientation changed: % x", raw)
	}
	got := decodeBitmapToBGRA(rle, 2, 2, 16, true)
	wantPixels := [][]byte{
		{0x28, 0xC0, 0x00, 0xFF}, {0x38, 0x00, 0x08, 0xFF}, // top row (v=0x0807)
		{0x08, 0x40, 0x00, 0xFF}, {0x18, 0x80, 0x00, 0xFF}, // bottom row
	}
	if len(got) != 16 {
		t.Fatalf("compressed len=%d", len(got))
	}
	for i, w := range wantPixels {
		if !bytes.Equal(got[i*4:i*4+4], w) {
			t.Errorf("compressed pixel %d = % x, want % x", i, got[i*4:i*4+4], w)
		}
	}

	// Uncompressed 32bpp BGRA: wire order bottom row first.
	raw := make([]byte, 16)
	copy(raw[0:8], []byte{1, 2, 3, 4, 5, 6, 7, 8})         // bottom row
	copy(raw[8:16], []byte{9, 10, 11, 12, 13, 14, 15, 16}) // top row
	got = decodeBitmapToBGRA(raw, 2, 2, 32, false)
	if !bytes.Equal(got[0:8], []byte{9, 10, 11, 0xFF, 13, 14, 15, 0xFF}) ||
		!bytes.Equal(got[8:16], []byte{1, 2, 3, 0xFF, 5, 6, 7, 0xFF}) {
		t.Errorf("uncompressed decode = % x", got)
	}
}
