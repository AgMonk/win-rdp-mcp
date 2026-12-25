package pdu

// Legacy RDP drawing orders (MS-RDPEGDI): decoding.
//
// Windows 7 (and any server without the RDPGFX dynamic channel) paints most
// of the desktop with legacy GDI drawing orders carried in fast-path
// UPDATETYPE_ORDERS packets instead of bitmap updates.  This file decodes
// those orders into plain structs; the rendering side lives in
// internal/grdp/order_renderer.go.
//
// The wire format implemented here follows FreeRDP's libfreerdp/core/orders.c
// (update_recv_*), which is the de-facto reference implementation.

import (
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"

	"github.com/stubbedev/win-rdp-mcp/internal/grdp/core"
)

type ControlFlag uint8

const (
	TS_STANDARD             = 0x01
	TS_SECONDARY            = 0x02
	TS_BOUNDS               = 0x04
	TS_TYPE_CHANGE          = 0x08
	TS_DELTA_COORDINATES    = 0x10
	TS_ZERO_BOUNDS_DELTAS   = 0x20
	TS_ZERO_FIELD_BYTE_BIT0 = 0x40
	TS_ZERO_FIELD_BYTE_BIT1 = 0x80
)

// Primary drawing order types (wire orderType codes, NOT capability indexes).
const (
	ORDER_TYPE_DSTBLT               = 0x00
	ORDER_TYPE_PATBLT               = 0x01
	ORDER_TYPE_SCRBLT               = 0x02
	ORDER_TYPE_DRAW_NINE_GRID       = 0x07
	ORDER_TYPE_MULTI_DRAW_NINE_GRID = 0x08
	ORDER_TYPE_LINE_TO              = 0x09
	ORDER_TYPE_OPAQUE_RECT          = 0x0A
	ORDER_TYPE_SAVE_BITMAP          = 0x0B
	ORDER_TYPE_MEMBLT               = 0x0D
	ORDER_TYPE_MEM3BLT              = 0x0E
	ORDER_TYPE_MULTI_DSTBLT         = 0x0F
	ORDER_TYPE_MULTI_PATBLT         = 0x10
	ORDER_TYPE_MULTI_SCRBLT         = 0x11
	ORDER_TYPE_MULTI_OPAQUE_RECT    = 0x12
	ORDER_TYPE_FAST_INDEX           = 0x13
	ORDER_TYPE_POLYGON_SC           = 0x14
	ORDER_TYPE_POLYGON_CB           = 0x15
	ORDER_TYPE_POLYLINE             = 0x16
	ORDER_TYPE_FAST_GLYPH           = 0x18
	ORDER_TYPE_ELLIPSE_SC           = 0x19
	ORDER_TYPE_ELLIPSE_CB           = 0x1A
	ORDER_TYPE_GLYPH_INDEX          = 0x1B
)

// Secondary drawing order types.
const (
	ORDER_TYPE_BITMAP_UNCOMPRESSED     = 0x00
	ORDER_TYPE_CACHE_COLOR_TABLE       = 0x01
	ORDER_TYPE_CACHE_BITMAP_COMPRESSED = 0x02
	ORDER_TYPE_CACHE_GLYPH             = 0x03
	ORDER_TYPE_BITMAP_UNCOMPRESSED_V2  = 0x04
	ORDER_TYPE_BITMAP_COMPRESSED_V2    = 0x05
	ORDER_TYPE_CACHE_BRUSH             = 0x07
	ORDER_TYPE_BITMAP_COMPRESSED_V3    = 0x08
)

// Alternate secondary drawing order types (controlFlags >> 2).
const (
	ORDER_TYPE_SWITCH_SURFACE          = 0x00
	ORDER_TYPE_CREATE_OFFSCREEN_BITMAP = 0x01
	ORDER_TYPE_STREAM_BITMAP_FIRST     = 0x02
	ORDER_TYPE_STREAM_BITMAP_NEXT      = 0x03
	ORDER_TYPE_CREATE_NINE_GRID_BITMAP = 0x04
	ORDER_TYPE_GDIPLUS_FIRST           = 0x05
	ORDER_TYPE_GDIPLUS_NEXT            = 0x06
	ORDER_TYPE_GDIPLUS_END             = 0x07
	ORDER_TYPE_GDIPLUS_CACHE_FIRST     = 0x08
	ORDER_TYPE_GDIPLUS_CACHE_NEXT      = 0x09
	ORDER_TYPE_GDIPLUS_CACHE_END       = 0x0A
	ORDER_TYPE_WINDOW                  = 0x0B
	ORDER_TYPE_COMPDESK_FIRST          = 0x0C
	ORDER_TYPE_FRAME_MARKER            = 0x0D
)

const (
	CACHED_BRUSH = 0x80
	BMF_1BPP     = 0x1
	BMF_8BPP     = 0x3
	BMF_16BPP    = 0x4
	BMF_24BPP    = 0x5
	BMF_32BPP    = 0x6
)

const (
	CBR2_HEIGHT_SAME_AS_WIDTH      = 0x01
	CBR2_PERSISTENT_KEY_PRESENT    = 0x02
	CBR2_NO_BITMAP_COMPRESSION_HDR = 0x08
	CBR2_DO_NOT_CACHE              = 0x10
)

const (
	CBR3_IGNORABLE_FLAG = 0x08
	CBR3_DO_NOT_CACHE   = 0x10
)

// noBitmapCompressionHdr is the legacy CACHE_BITMAP_ORDER extraFlags bit that
// tells the client the 8-byte compression header is absent.
const noBitmapCompressionHdr = 0x0400

// BitmapCacheWaitingListIndex marks a cache bitmap order that must not be
// stored in the bitmap cache (CBR2_DO_NOT_CACHE / CBR3_DO_NOT_CACHE).
const BitmapCacheWaitingListIndex = 0x7FFF

// OrderKind discriminates the three order families.
type OrderKind uint8

const (
	OrderKindPrimary OrderKind = iota + 1
	OrderKindSecondary
	OrderKindAltSec
)

// OrderBounds is the clipping rectangle carried by TS_BOUNDS.  Right/Bottom
// are inclusive pixel coordinates.
type OrderBounds struct {
	Left, Top, Right, Bottom int32
}

// OrderBrush is the RDP brush structure embedded in PatBlt, Mem3Blt,
// PolygonCB, EllipseCB and GlyphIndex orders.
type OrderBrush struct {
	X, Y  uint8
	Style uint8
	Hatch uint8

	// Derived when Style&CACHED_BRUSH != 0:
	Index uint8 // index into the brush cache (= Hatch)
	Bpp   uint8 // bit depth of the cached brush (1/8/16/24/32)

	// Inline monochrome 8x8 pattern (field 5 present): Data[0] is the top
	// row, bit 7 is the leftmost pixel, 1 -> backColor, 0 -> foreColor.
	Data    [8]byte
	HasData bool
}

// DeltaPoint is one point of a delta-encoded polygon / polyline point list.
type DeltaPoint struct {
	X, Y int32
}

// ---------------------------------------------------------------------------
// Primary orders
// ---------------------------------------------------------------------------

type DstBltOrder struct {
	Left, Top, Width, Height int32
	Rop                      uint8
}

type PatBltOrder struct {
	Left, Top, Width, Height int32
	Rop                      uint8
	BackColor, ForeColor     uint32
	Brush                    OrderBrush
}

type ScrBltOrder struct {
	Left, Top, Width, Height int32
	Rop                      uint8
	XSrc, YSrc               int32
}

type MemBltOrder struct {
	CacheID                  uint8
	ColorIndex               uint8
	Left, Top, Width, Height int32
	Rop                      uint8
	XSrc, YSrc               int32
	CacheIndex               uint16
}

type Mem3BltOrder struct {
	CacheID                  uint8
	ColorIndex               uint8
	Left, Top, Width, Height int32
	Rop                      uint8
	XSrc, YSrc               int32
	BackColor, ForeColor     uint32
	Brush                    OrderBrush
	CacheIndex               uint16
}

type LineToOrder struct {
	BackMode       uint16
	XStart, YStart int32
	XEnd, YEnd     int32
	BackColor      uint32
	Rop2           uint8
	PenStyle       uint8
	PenWidth       uint8
	PenColor       uint32
}

type OpaqueRectOrder struct {
	Left, Top, Width, Height int32
	Color                    uint32
}

type SaveBitmapOrder struct {
	SavedBitmapPosition uint32
	Left, Top           int32
	Right, Bottom       int32
	Operation           uint8
}

type PolylineOrder struct {
	XStart, YStart int32
	Rop2           uint8
	PenWidth       uint16
	PenColor       uint32
	Points         []DeltaPoint
}

type PolygonSCOrder struct {
	XStart, YStart int32
	Rop2, FillMode uint8
	BrushColor     uint32
	Points         []DeltaPoint
}

type PolygonCBOrder struct {
	XStart, YStart int32
	Rop2           uint8
	FillMode       uint8
	BackColor      uint32
	ForeColor      uint32
	Brush          OrderBrush
	Points         []DeltaPoint
}

type EllipseSCOrder struct {
	Left, Top, Right, Bottom int32
	Rop2, FillMode           uint8
	Color                    uint32
}

type EllipseCBOrder struct {
	Left, Top, Right, Bottom int32
	Rop2, FillMode           uint8
	BackColor, ForeColor     uint32
	Brush                    OrderBrush
}

type GlyphIndexOrder struct {
	CacheID, FlAccel, UlCharInc, FOpRedundant uint8
	BackColor, ForeColor                      uint32
	BkLeft, BkTop, BkRight, BkBottom          int16
	OpLeft, OpTop, OpRight, OpBottom          int16
	Brush                                     OrderBrush
	X, Y                                      int16
	Data                                      []byte
}

// ---------------------------------------------------------------------------
// Secondary orders
// ---------------------------------------------------------------------------

// CacheBitmapOrder carries a decoded bitmap cache entry (MS-RDPEGDI
// CACHE_BITMAP_ORDER, CACHE_BITMAP_V2_ORDER or CACHE_BITMAP_REV3_ORDER).
// Data is decoded top-down BGRA32 (4 bytes per pixel, width*height*4 bytes)
// ready to be blitted from a MemBlt/Mem3Blt order; it is nil when the entry
// could not be decoded (unsupported bpp/codec or corrupt data).
type CacheBitmapOrder struct {
	Version    uint8 // 1, 2 or 3
	CacheID    uint8
	CacheIndex uint16
	Width      int
	Height     int
	Bpp        uint8 // wire bits per pixel
	Compressed bool
	DoNotCache bool
	Key1, Key2 uint32
	BGRA       []byte
}

// CacheBrushOrder is a decoded CACHE_BRUSH_ORDER.  Data holds cx*cy pixels
// of the brush, rows top-down, packed as bpp bits per pixel (for bpp==1 this
// is 8 bytes, MSB = leftmost pixel).
type CacheBrushOrder struct {
	Index  uint8
	Bpp    uint8
	CX, CY uint8
	Style  uint8
	Data   []byte
}

// CacheColorTableOrder is a CACHE_COLOR_TABLE_ORDER.
type CacheColorTableOrder struct {
	CacheIndex uint8
	Colors     [256]uint32
}

// ---------------------------------------------------------------------------
// Alternate secondary orders
// ---------------------------------------------------------------------------

type FrameMarkerOrder struct {
	Action uint32
}

type SwitchSurfaceOrder struct {
	BitmapID uint16
}

type OffscreenBitmapOrder struct {
	ID     uint16
	CX, CY uint16
}

// OrderPdu is one decoded order from a fast-path UPDATETYPE_ORDERS batch.
// Exactly one of Primary / Secondary / (AltSec payload) is non-nil depending
// on Kind.
type OrderPdu struct {
	Kind         OrderKind
	Type         uint8 // primary/secondary order type or altsec type (flags>>2)
	ControlFlags uint8
	Bounds       OrderBounds
	HasBounds    bool

	// Kind == OrderKindPrimary: *DstBltOrder, *PatBltOrder, *ScrBltOrder,
	// *OpaqueRectOrder, *MemBltOrder, *Mem3BltOrder, *LineToOrder,
	// *SaveBitmapOrder, *PolylineOrder, *PolygonSCOrder, *PolygonCBOrder,
	// *EllipseSCOrder, *EllipseCBOrder, *GlyphIndexOrder (nil if order type
	// decoded but has no payload, e.g. unsupported fast-index).
	Primary any

	// Kind == OrderKindSecondary: *CacheBitmapOrder, *CacheBrushOrder,
	// *CacheColorTableOrder (nil for ignored secondary orders).
	Secondary any

	// Kind == OrderKindAltSec.
	FrameMarker   *FrameMarkerOrder
	SwitchSurface *SwitchSurfaceOrder
	Offscreen     *OffscreenBitmapOrder
}

func (o *OrderPdu) HasBoundsInfo() bool { return o.HasBounds }

// FastPathOrdersPDU is the payload of a fast-path UPDATETYPE_ORDERS update.
type FastPathOrdersPDU struct {
	NumberOrders uint16
	OrderPdus    []OrderPdu
	decoder      *OrderDecoder
}

func (*FastPathOrdersPDU) FastPathUpdateType() uint8 {
	return FASTPATH_UPDATETYPE_ORDERS
}

func (f *FastPathOrdersPDU) Unpack(r io.Reader) error {
	buf, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	dec := f.decoder
	if dec == nil {
		dec = &OrderDecoder{}
	}
	rd := &orderReader{b: buf}
	if len(buf) < 2 {
		return fmt.Errorf("orders pdu too short: %d", len(buf))
	}
	f.NumberOrders = rd.u16()
	if rd.err != nil {
		return rd.err
	}
	f.OrderPdus = make([]OrderPdu, 0, f.NumberOrders)
	for i := 0; i < int(f.NumberOrders); i++ {
		if rd.remaining() == 0 {
			return fmt.Errorf("orders pdu truncated after %d/%d orders", i, f.NumberOrders)
		}
		o, err := dec.decodeOrder(rd)
		if err != nil {
			return fmt.Errorf("order %d/%d: %w", i, f.NumberOrders, err)
		}
		f.OrderPdus = append(f.OrderPdus, o)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Low level reader with sticky error
// ---------------------------------------------------------------------------

type orderReader struct {
	b   []byte
	p   int
	err error
}

func (r *orderReader) remaining() int { return len(r.b) - r.p }

func (r *orderReader) fail(err error) {
	if r.err == nil {
		r.err = err
	}
}

func (r *orderReader) need(n int) bool {
	if r.err != nil {
		return false
	}
	if n < 0 || r.p+n > len(r.b) {
		r.fail(io.ErrUnexpectedEOF)
		return false
	}
	return true
}

func (r *orderReader) u8() uint8 {
	if !r.need(1) {
		return 0
	}
	v := r.b[r.p]
	r.p++
	return v
}

func (r *orderReader) u16() uint16 {
	if !r.need(2) {
		return 0
	}
	v := binary.LittleEndian.Uint16(r.b[r.p:])
	r.p += 2
	return v
}

func (r *orderReader) i16() int16 { return int16(r.u16()) }

func (r *orderReader) u32() uint32 {
	if !r.need(4) {
		return 0
	}
	v := binary.LittleEndian.Uint32(r.b[r.p:])
	r.p += 4
	return v
}

// color reads a 3-byte COLOR_FIELD (B, G, R) into a 0x00RRGGBB value whose
// little-endian memory representation is B,G,R.
func (r *orderReader) color() uint32 {
	if !r.need(3) {
		return 0
	}
	b0, b1, b2 := r.b[r.p], r.b[r.p+1], r.b[r.p+2]
	r.p += 3
	return uint32(b0) | uint32(b1)<<8 | uint32(b2)<<16
}

func (r *orderReader) bytes(n int) []byte {
	if !r.need(n) {
		return nil
	}
	out := r.b[r.p : r.p+n]
	r.p += n
	return out
}

func (r *orderReader) skip(n int) {
	if n < 0 {
		r.fail(fmt.Errorf("negative skip %d", n))
		return
	}
	if r.need(n) {
		r.p += n
	}
}

// delta reads the "2-byte signed" variable-length value used by delta point
// lists (MS-RDPEGDI / FreeRDP update_read_2byte_signed): bit 7 of the first
// byte = continuation (second byte follows), bit 6 = sign; the magnitude is
// the low 6 bits (shifted left 8 and OR'd with the second byte).
func (r *orderReader) delta() int32 {
	first := r.u8()
	if r.err != nil {
		return 0
	}
	v := int32(first & 0x3F)
	if first&0x80 != 0 {
		v = (v << 8) | int32(r.u8())
	}
	if first&0x40 != 0 {
		v = -v
	}
	return v
}

// twoByteUnsigned reads the variable-length "2-byte unsigned" encoding used
// by CACHE_BITMAP_V2 (bit 7 of the first byte = continuation).
func (r *orderReader) twoByteUnsigned() uint16 {
	first := r.u8()
	if r.err != nil {
		return 0
	}
	if first&0x80 != 0 {
		second := r.u8()
		return uint16(first&0x7F)<<8 | uint16(second)
	}
	return uint16(first & 0x7F)
}

// fourByteUnsigned reads the variable-length "4-byte unsigned" encoding used
// by CACHE_BITMAP_V2 (top 2 bits of the first byte = number of extra bytes).
func (r *orderReader) fourByteUnsigned() uint32 {
	first := r.u8()
	if r.err != nil {
		return 0
	}
	switch first >> 6 {
	case 0:
		return uint32(first & 0x3F)
	case 1:
		return uint32(first&0x3F)<<8 | uint32(r.u8())
	case 2:
		hi := uint32(first&0x3F) << 16
		return hi | uint32(r.u8())<<8 | uint32(r.u8())
	default:
		hi := uint32(first&0x3F) << 24
		return hi | uint32(r.u8())<<16 | uint32(r.u8())<<8 | uint32(r.u8())
	}
}

// ---------------------------------------------------------------------------
// Decoder (holds cross-order state)
// ---------------------------------------------------------------------------

// OrderDecoder keeps the state that persists between drawing orders: the
// current order type (TS_TYPE_CHANGE omitted), the current clip bounds, and
// the previous value of every field of every order type (delta coordinates
// and omitted-field semantics are relative to these).
type OrderDecoder struct {
	orderType uint8
	bounds    OrderBounds

	dstBlt     DstBltOrder
	patBlt     PatBltOrder
	scrBlt     ScrBltOrder
	opaqueRect OpaqueRectOrder
	memBlt     MemBltOrder
	mem3Blt    Mem3BltOrder
	lineTo     LineToOrder
	saveBitmap SaveBitmapOrder
	polyline   PolylineOrder
	polygonSC  PolygonSCOrder
	polygonCB  PolygonCBOrder
	ellipseSC  EllipseSCOrder
	ellipseCB  EllipseCBOrder
	glyphIndex GlyphIndexOrder
}

// fieldBytes returns the number of fieldFlags bytes for a primary order type.
func primaryOrderFieldBytes(orderType uint8) (uint8, bool) {
	switch orderType {
	case ORDER_TYPE_DSTBLT:
		return 1, true
	case ORDER_TYPE_PATBLT:
		return 2, true
	case ORDER_TYPE_SCRBLT:
		return 1, true
	case ORDER_TYPE_DRAW_NINE_GRID:
		return 1, true
	case ORDER_TYPE_MULTI_DRAW_NINE_GRID:
		return 1, true
	case ORDER_TYPE_LINE_TO:
		return 2, true
	case ORDER_TYPE_OPAQUE_RECT:
		return 1, true
	case ORDER_TYPE_SAVE_BITMAP:
		return 1, true
	case ORDER_TYPE_MEMBLT:
		return 2, true
	case ORDER_TYPE_MEM3BLT:
		return 3, true
	case ORDER_TYPE_MULTI_DSTBLT:
		return 1, true
	case ORDER_TYPE_MULTI_PATBLT:
		return 2, true
	case ORDER_TYPE_MULTI_SCRBLT:
		return 2, true
	case ORDER_TYPE_MULTI_OPAQUE_RECT:
		return 2, true
	case ORDER_TYPE_FAST_INDEX:
		return 2, true
	case ORDER_TYPE_POLYGON_SC:
		return 1, true
	case ORDER_TYPE_POLYGON_CB:
		return 2, true
	case ORDER_TYPE_POLYLINE:
		return 1, true
	case ORDER_TYPE_FAST_GLYPH:
		return 2, true
	case ORDER_TYPE_ELLIPSE_SC:
		return 1, true
	case ORDER_TYPE_ELLIPSE_CB:
		return 2, true
	case ORDER_TYPE_GLYPH_INDEX:
		return 3, true
	}
	return 0, false
}

func (d *OrderDecoder) decodeOrder(r *orderReader) (OrderPdu, error) {
	controlFlags := r.u8()
	if r.err != nil {
		return OrderPdu{}, r.err
	}
	o := OrderPdu{ControlFlags: controlFlags}
	if controlFlags&TS_STANDARD == 0 {
		o.Kind = OrderKindAltSec
		o.Type = controlFlags >> 2
		err := d.decodeAltSec(r, &o)
		return o, err
	}
	if controlFlags&TS_SECONDARY != 0 {
		o.Kind = OrderKindSecondary
		err := d.decodeSecondary(r, &o)
		return o, err
	}
	o.Kind = OrderKindPrimary
	err := d.decodePrimary(r, &o)
	return o, err
}

// --- primary ---------------------------------------------------------------

// field presence bit for field number n (1-based).
func hasField(present uint32, n uint8) bool { return present&(1<<(n-1)) != 0 }

func (d *OrderDecoder) readCoord(r *orderReader, dst *int32, present uint32, n uint8, delta bool) {
	if !hasField(present, n) {
		return
	}
	if delta {
		v := *dst + int32(int8(r.u8()))
		if v > 32767 {
			v = 32767
		} else if v < -32768 {
			v = -32768
		}
		*dst = v
		return
	}
	*dst = int32(r.i16())
}

func (d *OrderDecoder) readU8(r *orderReader, dst *uint8, present uint32, n uint8) {
	if hasField(present, n) {
		*dst = r.u8()
	}
}

func (d *OrderDecoder) readU16(r *orderReader, dst *uint16, present uint32, n uint8) {
	if hasField(present, n) {
		*dst = r.u16()
	}
}

func (d *OrderDecoder) readU32(r *orderReader, dst *uint32, present uint32, n uint8) {
	if hasField(present, n) {
		*dst = r.u32()
	}
}

func (d *OrderDecoder) readColor(r *orderReader, dst *uint32, present uint32, n uint8) {
	if hasField(present, n) {
		*dst = r.color()
	}
}

// readBrush decodes the 5 brush fields selected by flags (ORDER_FIELD_01..05).
func readBrush(r *orderReader, b *OrderBrush, flags uint8) {
	if flags&0x01 != 0 {
		b.X = r.u8()
	}
	if flags&0x02 != 0 {
		b.Y = r.u8()
	}
	if flags&0x04 != 0 {
		b.Style = r.u8()
	}
	if flags&0x08 != 0 {
		b.Hatch = r.u8()
	}
	if b.Style&CACHED_BRUSH != 0 {
		b.Index = b.Hatch
		b.Bpp = bmfBpp(b.Style)
		if b.Bpp == 0 {
			b.Bpp = 1
		}
	} else {
		b.Bpp = 1
	}
	if flags&0x10 != 0 {
		// 7 bytes are read in reverse order; the 8th (lowest) byte is the
		// hatch value itself.
		var tmp [8]byte
		for i := 7; i >= 1; i-- {
			tmp[i] = r.u8()
		}
		tmp[0] = b.Hatch
		b.Data = tmp
		b.HasData = true
		b.Bpp = 1
	}
}

// bmfBpp maps a brush style carrying CACHED_BRUSH (low bits = BMF_* format
// code) to a bit depth.
func bmfBpp(style uint8) uint8 {
	switch style &^ CACHED_BRUSH {
	case BMF_1BPP:
		return 1
	case BMF_8BPP:
		return 8
	case BMF_16BPP:
		return 16
	case BMF_24BPP:
		return 24
	case BMF_32BPP:
		return 32
	}
	return 0
}

// readDeltaPoints decodes a zero-bit-compressed delta point list (MS-RDPEGDI
// "delta point list").
func readDeltaPoints(r *orderReader, num int) []DeltaPoint {
	if num <= 0 {
		return nil
	}
	zeroBitsSize := (num + 3) / 4
	zeroBits := r.bytes(zeroBitsSize)
	if r.err != nil {
		return nil
	}
	pts := make([]DeltaPoint, num)
	var flags uint8
	for i := 0; i < num; i++ {
		if i%4 == 0 {
			flags = zeroBits[i/4]
		}
		var p DeltaPoint
		if flags&0x80 == 0 {
			p.X = r.delta()
		}
		if flags&0x40 == 0 {
			p.Y = r.delta()
		}
		flags <<= 2
		pts[i] = p
	}
	return pts
}

func (d *OrderDecoder) decodePrimary(r *orderReader, o *OrderPdu) error {
	flags := o.ControlFlags
	if flags&TS_TYPE_CHANGE != 0 {
		d.orderType = r.u8()
		if r.err != nil {
			return r.err
		}
	}
	o.Type = d.orderType

	fieldBytes, ok := primaryOrderFieldBytes(o.Type)
	if !ok {
		return fmt.Errorf("unsupported primary order type 0x%02x", o.Type)
	}
	// fieldFlags byte count is reduced by zero-byte indicators.
	nb := int(fieldBytes)
	if flags&TS_ZERO_FIELD_BYTE_BIT0 != 0 {
		nb--
	}
	if flags&TS_ZERO_FIELD_BYTE_BIT1 != 0 {
		if nb > 1 {
			nb -= 2
		} else {
			nb = 0
		}
	}
	if nb < 0 {
		nb = 0
	}
	var present uint32
	for i := 0; i < nb; i++ {
		present |= uint32(r.u8()) << (8 * i)
	}
	if r.err != nil {
		return r.err
	}

	if flags&TS_BOUNDS != 0 {
		if flags&TS_ZERO_BOUNDS_DELTAS == 0 {
			d.readBounds(r)
			if r.err != nil {
				return r.err
			}
		}
		o.Bounds = d.bounds
		o.HasBounds = true
	}

	delta := flags&TS_DELTA_COORDINATES != 0

	switch o.Type {
	case ORDER_TYPE_DSTBLT:
		s := &d.dstBlt
		d.readCoord(r, &s.Left, present, 1, delta)
		d.readCoord(r, &s.Top, present, 2, delta)
		d.readCoord(r, &s.Width, present, 3, delta)
		d.readCoord(r, &s.Height, present, 4, delta)
		d.readU8(r, &s.Rop, present, 5)
		cp := *s
		o.Primary = &cp

	case ORDER_TYPE_PATBLT:
		s := &d.patBlt
		d.readCoord(r, &s.Left, present, 1, delta)
		d.readCoord(r, &s.Top, present, 2, delta)
		d.readCoord(r, &s.Width, present, 3, delta)
		d.readCoord(r, &s.Height, present, 4, delta)
		d.readU8(r, &s.Rop, present, 5)
		d.readColor(r, &s.BackColor, present, 6)
		d.readColor(r, &s.ForeColor, present, 7)
		readBrush(r, &s.Brush, uint8((present>>7)&0x1F))
		cp := *s
		o.Primary = &cp

	case ORDER_TYPE_SCRBLT:
		s := &d.scrBlt
		d.readCoord(r, &s.Left, present, 1, delta)
		d.readCoord(r, &s.Top, present, 2, delta)
		d.readCoord(r, &s.Width, present, 3, delta)
		d.readCoord(r, &s.Height, present, 4, delta)
		d.readU8(r, &s.Rop, present, 5)
		d.readCoord(r, &s.XSrc, present, 6, delta)
		d.readCoord(r, &s.YSrc, present, 7, delta)
		cp := *s
		o.Primary = &cp

	case ORDER_TYPE_OPAQUE_RECT:
		s := &d.opaqueRect
		d.readCoord(r, &s.Left, present, 1, delta)
		d.readCoord(r, &s.Top, present, 2, delta)
		d.readCoord(r, &s.Width, present, 3, delta)
		d.readCoord(r, &s.Height, present, 4, delta)
		// The color is split over three 1-byte fields (5, 6, 7).
		if hasField(present, 5) {
			b := r.u8()
			s.Color = (s.Color & 0x00FFFF00) | uint32(b)
		}
		if hasField(present, 6) {
			b := r.u8()
			s.Color = (s.Color & 0x00FF00FF) | uint32(b)<<8
		}
		if hasField(present, 7) {
			b := r.u8()
			s.Color = (s.Color & 0x0000FFFF) | uint32(b)<<16
		}
		cp := *s
		o.Primary = &cp

	case ORDER_TYPE_MEMBLT:
		s := &d.memBlt
		var cacheID uint16
		if hasField(present, 1) {
			cacheID = r.u16()
		} else {
			cacheID = uint16(s.CacheID) | uint16(s.ColorIndex)<<8
		}
		s.ColorIndex = uint8(cacheID >> 8)
		s.CacheID = uint8(cacheID)
		d.readCoord(r, &s.Left, present, 2, delta)
		d.readCoord(r, &s.Top, present, 3, delta)
		d.readCoord(r, &s.Width, present, 4, delta)
		d.readCoord(r, &s.Height, present, 5, delta)
		d.readU8(r, &s.Rop, present, 6)
		d.readCoord(r, &s.XSrc, present, 7, delta)
		d.readCoord(r, &s.YSrc, present, 8, delta)
		d.readU16(r, &s.CacheIndex, present, 9)
		cp := *s
		o.Primary = &cp

	case ORDER_TYPE_MEM3BLT:
		s := &d.mem3Blt
		var cacheID uint16
		if hasField(present, 1) {
			cacheID = r.u16()
		} else {
			cacheID = uint16(s.CacheID) | uint16(s.ColorIndex)<<8
		}
		s.ColorIndex = uint8(cacheID >> 8)
		s.CacheID = uint8(cacheID)
		d.readCoord(r, &s.Left, present, 2, delta)
		d.readCoord(r, &s.Top, present, 3, delta)
		d.readCoord(r, &s.Width, present, 4, delta)
		d.readCoord(r, &s.Height, present, 5, delta)
		d.readU8(r, &s.Rop, present, 6)
		d.readCoord(r, &s.XSrc, present, 7, delta)
		d.readCoord(r, &s.YSrc, present, 8, delta)
		d.readColor(r, &s.BackColor, present, 9)
		d.readColor(r, &s.ForeColor, present, 10)
		readBrush(r, &s.Brush, uint8((present>>10)&0x1F))
		d.readU16(r, &s.CacheIndex, present, 16)
		cp := *s
		o.Primary = &cp

	case ORDER_TYPE_LINE_TO:
		s := &d.lineTo
		d.readU16(r, &s.BackMode, present, 1)
		d.readCoord(r, &s.XStart, present, 2, delta)
		d.readCoord(r, &s.YStart, present, 3, delta)
		d.readCoord(r, &s.XEnd, present, 4, delta)
		d.readCoord(r, &s.YEnd, present, 5, delta)
		d.readColor(r, &s.BackColor, present, 6)
		d.readU8(r, &s.Rop2, present, 7)
		d.readU8(r, &s.PenStyle, present, 8)
		d.readU8(r, &s.PenWidth, present, 9)
		d.readColor(r, &s.PenColor, present, 10)
		cp := *s
		o.Primary = &cp

	case ORDER_TYPE_SAVE_BITMAP:
		s := &d.saveBitmap
		d.readU32(r, &s.SavedBitmapPosition, present, 1)
		d.readCoord(r, &s.Left, present, 2, delta)
		d.readCoord(r, &s.Top, present, 3, delta)
		d.readCoord(r, &s.Right, present, 4, delta)
		d.readCoord(r, &s.Bottom, present, 5, delta)
		d.readU8(r, &s.Operation, present, 6)
		cp := *s
		o.Primary = &cp

	case ORDER_TYPE_POLYLINE:
		s := &d.polyline
		d.readCoord(r, &s.XStart, present, 1, delta)
		d.readCoord(r, &s.YStart, present, 2, delta)
		d.readU8(r, &s.Rop2, present, 3)
		d.readU16(r, &s.PenWidth, present, 4)
		d.readColor(r, &s.PenColor, present, 5)
		var num int
		if hasField(present, 6) {
			num = int(r.u8())
			if num > 255 {
				num = 255
			}
		} else {
			num = len(s.Points)
		}
		if hasField(present, 7) {
			r.u8() // cbData (length of delta points in bytes), unused
			s.Points = readDeltaPoints(r, num)
		} else if num > len(s.Points) {
			r.fail(fmt.Errorf("polyline numDeltaEntries %d > %d", num, len(s.Points)))
		} else {
			s.Points = s.Points[:num]
		}
		cp := *s
		o.Primary = &cp

	case ORDER_TYPE_POLYGON_SC:
		s := &d.polygonSC
		d.readCoord(r, &s.XStart, present, 1, delta)
		d.readCoord(r, &s.YStart, present, 2, delta)
		d.readU8(r, &s.Rop2, present, 3)
		d.readU8(r, &s.FillMode, present, 4)
		d.readColor(r, &s.BrushColor, present, 5)
		var num int
		if hasField(present, 6) {
			num = int(r.u8())
		} else {
			num = len(s.Points)
		}
		if hasField(present, 7) {
			r.u8() // cbData
			s.Points = readDeltaPoints(r, num)
		}
		cp := *s
		o.Primary = &cp

	case ORDER_TYPE_POLYGON_CB:
		s := &d.polygonCB
		d.readCoord(r, &s.XStart, present, 1, delta)
		d.readCoord(r, &s.YStart, present, 2, delta)
		d.readU8(r, &s.Rop2, present, 3)
		d.readU8(r, &s.FillMode, present, 4)
		d.readColor(r, &s.BackColor, present, 5)
		d.readColor(r, &s.ForeColor, present, 6)
		readBrush(r, &s.Brush, uint8((present>>6)&0x1F))
		var num int
		if hasField(present, 12) {
			num = int(r.u8())
		} else {
			num = len(s.Points)
		}
		if hasField(present, 13) {
			r.u8() // cbData
			s.Points = readDeltaPoints(r, num)
		}
		s.Rop2 &= 0x1F
		cp := *s
		o.Primary = &cp

	case ORDER_TYPE_ELLIPSE_SC:
		s := &d.ellipseSC
		d.readCoord(r, &s.Left, present, 1, delta)
		d.readCoord(r, &s.Top, present, 2, delta)
		d.readCoord(r, &s.Right, present, 3, delta)
		d.readCoord(r, &s.Bottom, present, 4, delta)
		d.readU8(r, &s.Rop2, present, 5)
		d.readU8(r, &s.FillMode, present, 6)
		d.readColor(r, &s.Color, present, 7)
		cp := *s
		o.Primary = &cp

	case ORDER_TYPE_ELLIPSE_CB:
		s := &d.ellipseCB
		d.readCoord(r, &s.Left, present, 1, delta)
		d.readCoord(r, &s.Top, present, 2, delta)
		d.readCoord(r, &s.Right, present, 3, delta)
		d.readCoord(r, &s.Bottom, present, 4, delta)
		d.readU8(r, &s.Rop2, present, 5)
		d.readU8(r, &s.FillMode, present, 6)
		d.readColor(r, &s.BackColor, present, 7)
		d.readColor(r, &s.ForeColor, present, 8)
		readBrush(r, &s.Brush, uint8((present>>8)&0x1F))
		cp := *s
		o.Primary = &cp

	case ORDER_TYPE_GLYPH_INDEX:
		s := &d.glyphIndex
		d.readU8(r, &s.CacheID, present, 1)
		d.readU8(r, &s.FlAccel, present, 2)
		d.readU8(r, &s.UlCharInc, present, 3)
		d.readU8(r, &s.FOpRedundant, present, 4)
		d.readColor(r, &s.BackColor, present, 5)
		d.readColor(r, &s.ForeColor, present, 6)
		var v int16
		readI16 := func(dst *int16, n uint8) {
			if hasField(present, n) {
				v = r.i16()
				*dst = v
			}
		}
		readI16(&s.BkLeft, 7)
		readI16(&s.BkTop, 8)
		readI16(&s.BkRight, 9)
		readI16(&s.BkBottom, 10)
		readI16(&s.OpLeft, 11)
		readI16(&s.OpTop, 12)
		readI16(&s.OpRight, 13)
		readI16(&s.OpBottom, 14)
		readBrush(r, &s.Brush, uint8((present>>14)&0x1F))
		readI16(&s.X, 20)
		readI16(&s.Y, 21)
		if hasField(present, 22) {
			n := int(r.u8())
			s.Data = append([]byte(nil), r.bytes(n)...)
		}
		cp := *s
		o.Primary = &cp

	case ORDER_TYPE_FAST_INDEX:
		// Not negotiated (glyph support is NONE). Consume the fixed fields so
		// the stream stays aligned.
		r.skip(1) // cacheId
		if hasField(present, 2) {
			r.skip(2)
		}
		if hasField(present, 3) {
			r.skip(3)
		}
		if hasField(present, 4) {
			r.skip(3)
		}
		for n := uint8(5); n <= 14; n++ {
			if hasField(present, n) {
				r.skip(2)
			}
		}
		if hasField(present, 15) {
			n := int(r.u8())
			r.skip(n)
		}

	default:
		return fmt.Errorf("unsupported primary order type 0x%02x", o.Type)
	}
	return r.err
}

// readBounds decodes the TS_BOUNDS structure, keeping unspecified edges.
// Per MS-RDPEGDI / FreeRDP update_read_bounds(), each edge is either present
// with an absolute 16-bit coordinate (BOUND_LEFT/TOP/RIGHT/BOTTOM) or carries
// a 1-byte delta (BOUND_DELTA_*) when the absolute bit is clear; an edge with
// neither bit keeps its previous value.
func (d *OrderDecoder) readBounds(r *orderReader) {
	flags := r.u8()
	if r.err != nil {
		return
	}
	readEdge := func(dst *int32, absBit, deltaBit uint8) {
		if flags&absBit != 0 {
			*dst = int32(r.i16())
		} else if flags&deltaBit != 0 {
			*dst += int32(int8(r.u8()))
		}
	}
	readEdge(&d.bounds.Left, 0x01, 0x10)
	readEdge(&d.bounds.Top, 0x02, 0x20)
	readEdge(&d.bounds.Right, 0x04, 0x40)
	readEdge(&d.bounds.Bottom, 0x08, 0x80)
}

// --- secondary ---------------------------------------------------------------

func (d *OrderDecoder) decodeSecondary(r *orderReader, o *OrderPdu) error {
	// Secondary order header: orderLength (2), extraFlags (2), orderType (1).
	// The payload length (excluding the 7-byte header) is orderLength+7 bytes
	// counted from right after the orderType byte.
	orderLength := int(int16(r.u16()))
	extraFlags := r.u16()
	orderType := r.u8()
	if r.err != nil {
		return r.err
	}
	o.Type = orderType
	if orderLength < 0 {
		return fmt.Errorf("secondary order 0x%02x: negative length %d", orderType, orderLength)
	}
	payloadLen := orderLength + 7
	payload := r.bytes(payloadLen)
	if r.err != nil {
		return fmt.Errorf("secondary order 0x%02x: %w", orderType, r.err)
	}
	sr := &orderReader{b: payload}

	switch orderType {
	case ORDER_TYPE_BITMAP_UNCOMPRESSED, ORDER_TYPE_CACHE_BITMAP_COMPRESSED:
		o.Secondary = decodeCacheBitmapV1(sr, extraFlags, orderType == ORDER_TYPE_CACHE_BITMAP_COMPRESSED)

	case ORDER_TYPE_BITMAP_UNCOMPRESSED_V2, ORDER_TYPE_BITMAP_COMPRESSED_V2:
		o.Secondary = decodeCacheBitmapV2(sr, extraFlags, orderType == ORDER_TYPE_BITMAP_COMPRESSED_V2)

	case ORDER_TYPE_BITMAP_COMPRESSED_V3:
		o.Secondary = decodeCacheBitmapV3(sr, extraFlags)

	case ORDER_TYPE_CACHE_COLOR_TABLE:
		o.Secondary = decodeCacheColorTable(sr)

	case ORDER_TYPE_CACHE_BRUSH:
		o.Secondary = decodeCacheBrush(sr)

	case ORDER_TYPE_CACHE_GLYPH:
		// Glyph cache is not negotiated (GLYPH_SUPPORT_NONE); ignore payload.

	default:
		slog.Debug("orders: ignoring unsupported secondary order", "type", orderType)
	}
	if sr.err != nil {
		return fmt.Errorf("secondary order 0x%02x: %w", orderType, sr.err)
	}
	return nil
}

func decodeCacheBitmapV1(r *orderReader, extraFlags uint16, compressed bool) *CacheBitmapOrder {
	cb := &CacheBitmapOrder{Version: 1, Compressed: compressed}
	cb.CacheID = r.u8()
	r.u8() // pad1Octet
	w := int(r.u8())
	h := int(r.u8())
	cb.Bpp = r.u8()
	length := int(r.u16())
	cb.CacheIndex = r.u16()
	cb.Width, cb.Height = w, h
	if r.err != nil {
		return cb
	}
	if compressed && extraFlags&noBitmapCompressionHdr == 0 {
		// 8-byte TS_CD_HEADER precedes the RLE stream.
		hdr := r.bytes(8)
		if r.err != nil {
			return cb
		}
		if length >= 8 {
			length -= 8
		}
		if len(hdr) == 8 {
			cb.Key1 = uint32(hdr[2])<<16 | uint32(hdr[3]) // cbCompMainBodySize for debugging
		}
	}
	body := r.bytes(length)
	if r.err != nil {
		return cb
	}
	cb.BGRA = decodeBitmapToBGRA(body, w, h, int(cb.Bpp), compressed)
	return cb
}

func decodeCacheBitmapV2(r *orderReader, flags uint16, compressed bool) *CacheBitmapOrder {
	cb := &CacheBitmapOrder{Version: 2, Compressed: compressed}
	cb.CacheID = uint8(flags & 0x0007)
	f := uint16(flags&0xFF80) >> 7
	bppID := (flags & 0x0078) >> 3
	cb.Bpp = cbr2Bpp(bppID)
	if cb.Bpp == 0 {
		r.fail(fmt.Errorf("cache bitmap v2: invalid bpp id %d", bppID))
		return cb
	}
	if f&CBR2_PERSISTENT_KEY_PRESENT != 0 {
		cb.Key1 = r.u32()
		cb.Key2 = r.u32()
	}
	w := int(r.twoByteUnsigned())
	h := w
	if f&CBR2_HEIGHT_SAME_AS_WIDTH == 0 {
		h = int(r.twoByteUnsigned())
	}
	length := int(r.fourByteUnsigned())
	index := r.twoByteUnsigned()
	cb.Width, cb.Height, cb.CacheIndex = w, h, index
	if f&CBR2_DO_NOT_CACHE != 0 {
		cb.DoNotCache = true
		cb.CacheIndex = BitmapCacheWaitingListIndex
	}
	if r.err != nil {
		return cb
	}
	if compressed && f&CBR2_NO_BITMAP_COMPRESSION_HDR == 0 {
		// cbCompFirstRowSize, cbCompMainBodySize, cbScanWidth, cbUncompressedSize
		_ = r.u16()
		mainBody := int(r.u16())
		_ = r.u16()
		_ = r.u16()
		length = mainBody
	}
	if length <= 0 {
		r.fail(fmt.Errorf("cache bitmap v2: zero length"))
		return cb
	}
	data := r.bytes(length)
	if r.err != nil {
		return cb
	}
	cb.BGRA = decodeBitmapToBGRA(data, w, h, int(cb.Bpp), compressed)
	return cb
}

func decodeCacheBitmapV3(r *orderReader, flags uint16) *CacheBitmapOrder {
	cb := &CacheBitmapOrder{Version: 3, Compressed: true}
	cb.CacheID = uint8(flags & 0x0007)
	f := uint16(flags&0xFF80) >> 7
	bppID := (flags & 0x0078) >> 3
	cb.Bpp = cbr2Bpp(bppID)
	cb.CacheIndex = r.u16()
	cb.Key1 = r.u32()
	cb.Key2 = r.u32()
	dataBpp := r.u8()
	r.u8() // reserved1
	r.u8() // reserved2
	codecID := r.u8()
	w := int(r.u16())
	h := int(r.u16())
	length := int(r.u32())
	if r.err != nil {
		return cb
	}
	if cb.Bpp == 0 {
		cb.Bpp = dataBpp
	}
	if cb.Bpp < 1 || cb.Bpp > 32 {
		cb.Bpp = dataBpp
	}
	cb.Width, cb.Height = w, h
	if f&CBR3_DO_NOT_CACHE != 0 {
		cb.DoNotCache = true
		cb.CacheIndex = BitmapCacheWaitingListIndex
	}
	if length <= 0 {
		r.fail(fmt.Errorf("cache bitmap v3: zero length"))
		return cb
	}
	data := r.bytes(length)
	if r.err != nil {
		return cb
	}
	if codecID != 0 {
		slog.Warn("orders: cache bitmap v3 uses non-raw codec, cannot decode", "codecID", codecID, "w", w, "h", h)
		return cb
	}
	cb.BGRA = decodeBitmapToBGRA(data, w, h, int(dataBpp), true)
	return cb
}

// cbr2Bpp maps the 4-bit bitsPerPixelId of cache bitmap v2/v3 to bits per pixel.
func cbr2Bpp(id uint16) uint8 {
	switch id {
	case 0x3:
		return 8
	case 0x4:
		return 16
	case 0x5:
		return 24
	case 0x6:
		return 32
	}
	return 0
}

func decodeCacheColorTable(r *orderReader) *CacheColorTableOrder {
	ct := &CacheColorTableOrder{}
	ct.CacheIndex = r.u8()
	n := int(r.u16())
	if n != 256 {
		r.fail(fmt.Errorf("cache color table: numberColors=%d", n))
		return ct
	}
	for i := 0; i < 256; i++ {
		// colorTable entries are 4-byte COLORREF values (B,G,R,pad)
		ct.Colors[i] = r.u32() & 0x00FFFFFF
	}
	return ct
}

func decodeCacheBrush(r *orderReader) *CacheBrushOrder {
	cb := &CacheBrushOrder{}
	cb.Index = r.u8()
	format := r.u8()
	cb.Bpp = bmfBpp(format)
	if cb.Bpp == 0 {
		r.fail(fmt.Errorf("cache brush: invalid format 0x%02x", format))
		return cb
	}
	cb.CX = r.u8()
	cb.CY = r.u8()
	cb.Style = r.u8()
	length := int(r.u8())
	if r.err != nil {
		return cb
	}
	if cb.CX != 8 || cb.CY != 8 {
		// Non 8x8 cached brushes do not carry data in the order.
		return cb
	}
	if cb.Bpp == 1 {
		if length != 8 {
			r.fail(fmt.Errorf("cache brush: 1bpp length %d", length))
			return cb
		}
		// Rows are encoded bottom-up: the first byte is row 7.
		raw := r.bytes(8)
		if r.err != nil {
			return cb
		}
		cb.Data = make([]byte, 8)
		for i := 0; i < 8; i++ {
			cb.Data[i] = raw[7-i]
		}
		return cb
	}
	// Multi-bpp brush: either RLE-compressed (length 20/24/28/32) or raw
	// (8 rows * (bpp/8) bytes, rows reversed).
	rowBytes := int(cb.Bpp / 8)
	compressedLen := 16 + 4*rowBytes
	if length == compressedLen {
		raw := r.bytes(compressedLen)
		if r.err != nil {
			return cb
		}
		cb.Data = decompressBrush(raw, rowBytes)
		return cb
	}
	if length < rowBytes*8 {
		r.fail(fmt.Errorf("cache brush: short data %d", length))
		return cb
	}
	raw := r.bytes(rowBytes * 8)
	if r.err != nil {
		return cb
	}
	cb.Data = make([]byte, rowBytes*8)
	for y := 0; y < 8; y++ {
		copy(cb.Data[y*rowBytes:(y+1)*rowBytes], raw[(7-y)*rowBytes:(8-y)*rowBytes])
	}
	return cb
}

// decompressBrush decodes the compressed 8x8 colour brush: 16 bytes of
// 2-bit pixel indices (4 pixels per byte, MSB first) followed by a 4-colour
// palette of bytesPerPixel bytes per entry. Decoded rows are stored
// bottom-up in the wire data, so row 7-y is written for decoded row y (same
// layout as the uncompressed variant, rows top-down in cb.Data).
func decompressBrush(raw []byte, bytesPerPixel int) []byte {
	if len(raw) < 16+4*bytesPerPixel {
		return nil
	}
	indices := raw[:16]
	palette := raw[16:]
	out := make([]byte, 8*8*bytesPerPixel)
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			b := indices[y*4+x/4]
			idx := int((b >> uint((3-(x%4))*2)) & 0x03)
			dstRow := 7 - y
			src := palette[idx*bytesPerPixel : idx*bytesPerPixel+bytesPerPixel]
			d := (dstRow*8 + x) * bytesPerPixel
			copy(out[d:d+bytesPerPixel], src)
		}
	}
	return out
}

// decodeBitmapToBGRA converts wire bitmap bytes into top-down BGRA32 (4 bytes
// per pixel, A forced to 0xFF). Uncompressed wire data is bottom-up; compressed
// (RLE) streams are bottom-up on the wire too but core.DecompressInto already
// returns them top-down, so only the raw path is reversed here.
func decodeBitmapToBGRA(raw []byte, w, h, bpp int, compressed bool) []byte {
	if w <= 0 || h <= 0 || bpp <= 0 {
		return nil
	}
	bytesPerPixel := bpp / 8
	if bpp == 15 {
		bytesPerPixel = 2
	}
	if bytesPerPixel < 2 || bytesPerPixel > 4 {
		slog.Warn("orders: unsupported cached bitmap bpp", "bpp", bpp, "w", w, "h", h)
		return nil
	}
	var pixels []byte
	if compressed {
		pixels = core.DecompressInto(raw, nil, w, h, bytesPerPixel)
	} else {
		need := w * h * bytesPerPixel
		if len(raw) < need {
			slog.Warn("orders: truncated cached bitmap", "len", len(raw), "need", need, "w", w, "h", h)
			return nil
		}
		pixels = raw[:need]
	}
	if len(pixels) < w*h*bytesPerPixel {
		slog.Warn("orders: cached bitmap decompression produced short data", "len", len(pixels), "want", w*h*bytesPerPixel)
		return nil
	}
	out := make([]byte, w*h*4)
	for y := 0; y < h; y++ {
		// Orientation: core.DecompressInto already emits top-down rows for
		// compressed (RLE) streams (the wire stream is bottom-up, the
		// decompressor reverses it), whereas raw uncompressed wire data is
		// bottom-up and still needs reversing here.
		srcRow := y * w * bytesPerPixel
		if !compressed {
			srcRow = (h - 1 - y) * w * bytesPerPixel
		}
		dstRow := y * w * 4
		switch bytesPerPixel {
		case 4:
			for x := 0; x < w; x++ {
				s := srcRow + x*4
				d := dstRow + x*4
				out[d] = pixels[s]
				out[d+1] = pixels[s+1]
				out[d+2] = pixels[s+2]
				out[d+3] = 0xFF
			}
		case 3:
			for x := 0; x < w; x++ {
				s := srcRow + x*3
				d := dstRow + x*4
				out[d] = pixels[s]
				out[d+1] = pixels[s+1]
				out[d+2] = pixels[s+2]
				out[d+3] = 0xFF
			}
		case 2:
			is555 := bpp == 15
			for x := 0; x < w; x++ {
				s := srcRow + x*2
				// 16bpp wire pixels are big-endian.
				v := uint16(pixels[s])<<8 | uint16(pixels[s+1])
				var r8, g8, b8 uint8
				if is555 {
					r8 = uint8((v >> 7) & 0xF8)
					g8 = uint8((v >> 2) & 0xF8)
					b8 = uint8((v << 3) & 0xF8)
				} else {
					r8 = uint8((v >> 8) & 0xF8)
					g8 = uint8((v >> 3) & 0xFC)
					b8 = uint8((v << 3) & 0xF8)
				}
				d := dstRow + x*4
				out[d] = b8
				out[d+1] = g8
				out[d+2] = r8
				out[d+3] = 0xFF
			}
		}
	}
	return out
}

// --- altsec ------------------------------------------------------------------

func (d *OrderDecoder) decodeAltSec(r *orderReader, o *OrderPdu) error {
	switch o.Type {
	case ORDER_TYPE_SWITCH_SURFACE:
		o.SwitchSurface = &SwitchSurfaceOrder{BitmapID: r.u16()}

	case ORDER_TYPE_FRAME_MARKER:
		o.FrameMarker = &FrameMarkerOrder{Action: r.u32()}

	case ORDER_TYPE_CREATE_OFFSCREEN_BITMAP:
		flags := r.u16()
		cx := r.u16()
		cy := r.u16()
		id := flags & 0x7FFF
		if flags&0x8000 != 0 {
			n := int(r.u16())
			r.skip(n * 2)
		}
		o.Offscreen = &OffscreenBitmapOrder{ID: id, CX: cx, CY: cy}

	case ORDER_TYPE_CREATE_NINE_GRID_BITMAP:
		// bitmapBpp(1) bitmapId(2) flFlags(4) left(4) right(4) top(4) bottom(4) transparent(4)
		r.skip(1 + 2 + 4 + 4 + 4 + 4 + 4 + 4)

	case ORDER_TYPE_STREAM_BITMAP_FIRST:
		bitmapFlags := r.u8()
		r.skip(1 + 2 + 2 + 2)      // bitmapBpp, bitmapType, bitmapWidth, bitmapHeight
		if bitmapFlags&0x04 != 0 { // STREAM_BITMAP_V2
			r.skip(4)
		} else {
			r.skip(2)
		}
		n := int(r.u16())
		r.skip(n)

	case ORDER_TYPE_STREAM_BITMAP_NEXT:
		r.skip(1 + 2)
		n := int(r.u16())
		r.skip(n)

	case ORDER_TYPE_GDIPLUS_FIRST, ORDER_TYPE_GDIPLUS_END:
		r.skip(1) // pad1Octet
		cbSize := int(r.u16())
		r.skip(8) // cbTotalSize, cbTotalEmfSize
		r.skip(cbSize)

	case ORDER_TYPE_GDIPLUS_NEXT:
		r.skip(1) // pad1Octet
		cbSize := int(r.u16())
		r.skip(cbSize)

	case ORDER_TYPE_GDIPLUS_CACHE_FIRST:
		r.skip(1 + 2 + 2) // flags, cacheType, cacheIndex
		cbSize := int(r.u16())
		r.skip(4) // cbTotalSize
		r.skip(cbSize)

	case ORDER_TYPE_GDIPLUS_CACHE_NEXT:
		r.skip(1 + 2 + 2) // flags, cacheType, cacheIndex
		cbSize := int(r.u16())
		r.skip(cbSize)

	case ORDER_TYPE_GDIPLUS_CACHE_END:
		r.skip(1 + 2 + 2) // flags, cacheType, cacheIndex
		cbSize := int(r.u16())
		r.skip(4) // cbTotalSize
		r.skip(cbSize)

	case ORDER_TYPE_WINDOW:
		// Not negotiated (no RAIL window orders here). Consume nothing.
	case ORDER_TYPE_COMPDESK_FIRST:
		// no payload

	default:
		slog.Debug("orders: ignoring unsupported altsec order", "type", o.Type)
	}
	return r.err
}
