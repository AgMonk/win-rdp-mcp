package pdu

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"sync/atomic"
)

// Diagnostics for the legacy orders decoding path. Enabled by setting
// WIN_RDP_DIAG=1 in the environment; log lines go straight to stderr so they
// are visible regardless of the slog level configured by the host tool.
var diagOn = os.Getenv("WIN_RDP_DIAG") != ""

// DiagOn reports whether diagnostics are enabled.
func DiagOn() bool { return diagOn }

// Diagf writes one diagnostic line to stderr when WIN_RDP_DIAG is set.
func Diagf(format string, args ...any) {
	if !diagOn {
		return
	}
	fmt.Fprintf(os.Stderr, "[rdpdiag] "+format+"\n", args...)
}

// diagLimiter caps repeated chatty messages.
type diagLimiter struct {
	n atomic.Int64
}

func (d *diagLimiter) allow(max int64) bool {
	return d.n.Add(1) <= max
}

var fpOtherLog diagLimiter

var primaryOrderNames = map[uint8]string{
	ORDER_TYPE_DSTBLT: "DstBlt", ORDER_TYPE_PATBLT: "PatBlt", ORDER_TYPE_SCRBLT: "ScrBlt",
	ORDER_TYPE_DRAW_NINE_GRID: "DrawNineGrid", ORDER_TYPE_MULTI_DRAW_NINE_GRID: "MultiDrawNineGrid",
	ORDER_TYPE_LINE_TO: "LineTo", ORDER_TYPE_OPAQUE_RECT: "OpaqueRect", ORDER_TYPE_SAVE_BITMAP: "SaveBitmap",
	ORDER_TYPE_MEMBLT: "MemBlt", ORDER_TYPE_MEM3BLT: "Mem3Blt",
	ORDER_TYPE_MULTI_DSTBLT: "MultiDstBlt", ORDER_TYPE_MULTI_PATBLT: "MultiPatBlt",
	ORDER_TYPE_MULTI_SCRBLT: "MultiScrBlt", ORDER_TYPE_MULTI_OPAQUE_RECT: "MultiOpaqueRect",
	ORDER_TYPE_FAST_INDEX: "FastIndex", ORDER_TYPE_POLYGON_SC: "PolygonSC", ORDER_TYPE_POLYGON_CB: "PolygonCB",
	ORDER_TYPE_POLYLINE: "Polyline", ORDER_TYPE_FAST_GLYPH: "FastGlyph", ORDER_TYPE_ELLIPSE_SC: "EllipseSC",
	ORDER_TYPE_ELLIPSE_CB: "EllipseCB", ORDER_TYPE_GLYPH_INDEX: "GlyphIndex",
}

var secondaryOrderNames = map[uint8]string{
	ORDER_TYPE_BITMAP_UNCOMPRESSED: "CacheBitmapV1", ORDER_TYPE_CACHE_COLOR_TABLE: "CacheColorTable",
	ORDER_TYPE_CACHE_BITMAP_COMPRESSED: "CacheBitmapV1C", ORDER_TYPE_CACHE_GLYPH: "CacheGlyph",
	ORDER_TYPE_BITMAP_UNCOMPRESSED_V2: "CacheBitmapV2", ORDER_TYPE_BITMAP_COMPRESSED_V2: "CacheBitmapV2C",
	ORDER_TYPE_BITMAP_COMPRESSED_V3: "CacheBitmapV3", ORDER_TYPE_CACHE_BRUSH: "CacheBrush",
}

var altsecOrderNames = map[uint8]string{
	ORDER_TYPE_SWITCH_SURFACE: "SwitchSurface", ORDER_TYPE_CREATE_OFFSCREEN_BITMAP: "CreateOffscreen",
	ORDER_TYPE_STREAM_BITMAP_FIRST: "StreamBitmapFirst", ORDER_TYPE_STREAM_BITMAP_NEXT: "StreamBitmapNext",
	ORDER_TYPE_CREATE_NINE_GRID_BITMAP: "CreateNineGrid", ORDER_TYPE_GDIPLUS_FIRST: "GdiPlusFirst",
	ORDER_TYPE_GDIPLUS_END: "GdiPlusEnd", ORDER_TYPE_GDIPLUS_NEXT: "GdiPlusNext",
	ORDER_TYPE_GDIPLUS_CACHE_FIRST: "GdiPlusCacheFirst", ORDER_TYPE_GDIPLUS_CACHE_END: "GdiPlusCacheEnd",
	ORDER_TYPE_WINDOW: "Window", ORDER_TYPE_COMPDESK_FIRST: "CompDesk", ORDER_TYPE_FRAME_MARKER: "FrameMarker",
}

func orderPduName(o *OrderPdu) string {
	switch o.Kind {
	case OrderKindPrimary:
		if n, ok := primaryOrderNames[o.Type]; ok {
			return n
		}
		return fmt.Sprintf("P?%02x", o.Type)
	case OrderKindSecondary:
		base := fmt.Sprintf("S?%02x", o.Type)
		if n, ok := secondaryOrderNames[o.Type]; ok {
			base = n
		}
		if o.Secondary == nil {
			return base + "(nil)"
		}
		return base
	default:
		if n, ok := altsecOrderNames[o.Type]; ok {
			return n
		}
		return fmt.Sprintf("A?%02x", o.Type)
	}
}

// DiagOrderHist formats a compact histogram of an order batch.
func DiagOrderHist(orders []OrderPdu) string {
	counts := make(map[string]int, 8)
	for i := range orders {
		counts[orderPduName(&orders[i])]++
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s*%d", k, counts[k]))
	}
	return strings.Join(parts, ",")
}