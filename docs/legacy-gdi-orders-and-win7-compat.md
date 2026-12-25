# Legacy (non-RDPGFX) rendering & Windows 7 compatibility patches

This fork adds everything needed to drive legacy Windows 7 / Server 2008 R2 RDP
sessions (e.g. Oracle Forms 5 applications that use plain GDI drawing orders
and no RDPGFX pipeline), plus a working fast-path input path and opt-in
diagnostics.

All optional diagnostics are off by default and only enabled through
environment variables.

## 1. TLS 1.0 / legacy Schannel servers

* `internal/grdp/core/trust.go`: `MinVersion` lowered to TLS 1.0, adds the
  CBC/GCM/3DES cipher-suite list legacy Schannel servers negotiate.
* `internal/grdp/protocol/x224/x224.go`: `WIN_RDP_FORCE_TLS_ONLY=1` (or `true`)
  requests `PROTOCOL_SSL` only, so the client skips the CredSSP/NLA exchange
  that old Win7 hosts abort with a TLS `internal_error` alert.
* `internal/grdp/core/socket.go`, `sec/sec.go`, `tpkt/tpkt.go`: optional
  `WIN_RDP_TLS_TRACE=1` hex dumps of the TLS handshake and InfoPacket
  (debugging aid only).

> Note: Go 1.24+ disables TLS 1.0/1.1 and SHA-1 signatures by default; run
> with `GODEBUG=tlssha1=1,tlsmlkem=0` when connecting to such servers.

## 2. Fast-path input (clicks / keyboard)

* `internal/grdp/protocol/tpkt/tpkt.go` `SendFastPath`: the client fast-path
  input PDU was framed with an extra action byte before the length field.
  The server read `fpInputHeader = 0x00` (numEvents = 0) and killed the
  connection with `ERRINFO_INPUTPDUBADLENGTH (0x10DE)`. It now emits the
  MS-RDPBCGR 2.2.8.1.2 layout `fpInputHeader | 0x8000|length | events`.
* `internal/grdp/protocol/pdu/pdu.go`: advertise `INPUT_FLAG_FASTPATH_INPUT2`
  (0x0020) in the client Input Capability Set and honour it from the server's
  Demand Active PDU — newer servers (Win7/2008 R2+) only set the `...INPUT2`
  flag, so fast-path input was never negotiated before.
* `internal/grdp/protocol/pdu/data.go`: `ScancodeKeyEvent.Serialize` wire
  format comment fix.

## 3. Legacy GDI drawing orders (MS-RDPEGDI) renderer

Servers without RDPGFX (Win7) draw the whole UI through fast-path `ORDERS`
updates (`DstBlt`, `PatBlt`, `ScrBlt`, `MemBlt`, `Mem3Blt`, `OpaqueRect`,
`LineTo`, ...) instead of bitmap updates.

* `internal/grdp/order_renderer.go` (new): a shadow BGRA framebuffer that
  mirrors regular bitmap updates and renders decoded orders into it, then
  emits the dirty bounding box through the normal bitmap paint callback.
  Handles bitmap caches (including the DO_NOT_CACHE / cacheIndex `0x7FFF`
  waiting-list slot Win7 uses for compressed glyphs), brushes, palette and
  clipping.
* `internal/grdp/protocol/pdu/orders.go`: fixes to the order decoder —
  * `TS_BOUNDS` 1-byte signed deltas (`0x10/0x20/0x40/0x80`);
  * `decodeCacheBitmapV2/V3` cacheId mask `0x0007` (5 bitmap cache cells);
    V2 compressed length from `cbCompMainBodySize`;
  * delta point list 2-byte signed values follow FreeRDP
    `update_read_2byte_signed` semantics;
  * `decodeBitmapToBGRA` orientation: RLE-compressed bitmaps are already
    top-down after decompression (no second vertical flip); uncompressed
    bottom-up bitmaps are flipped.
* `internal/grdp/order_renderer.go`: clip bounds only apply to the order that
  carries them; waiting-list cache bitmaps are stored/retrieved.
* `internal/grdp/grdp.go`: hooks `orders` updates into the renderer and
  mirrors bitmap updates into the shadow framebuffer; resets renderer state
  per connection.
* `internal/grdp/protocol/pdu/pdu.go`, `caps.go`: advertise support for
  `OPAQUE_RECT`, `MEMBLT`, `MEM3BLT`, `LINETO` (glyph cache stays disabled so
  text arrives as cached bitmaps via MemBlt/Mem3Blt).

## 4. Diagnostics (`WIN_RDP_DIAG=1`)

* `internal/grdp/diag.go`, `internal/grdp/protocol/pdu/diag.go`: `[rdpdiag]`
  lines on stderr (independent of the slog level): fast-path update summary,
  ORDERS histogram, failed decode heads, per-batch dirty bbox / clip / cache
  stats, input event bytes.
* `WIN_RDP_DIAG_DUMP=<dir>`: writes undecodable fast-path payloads as
  `fail-NN-code<code>.bin` (max 64/session).
* `WIN_RDP_DIAG_ORDERS_DUMP=<dir>`: writes every ORDERS payload as
  `orders-NNN.bin` (max 64/session) for offline replay against the decoder.

## 5. Tests

New unit tests (`go test ./...`):

* `internal/grdp/protocol/pdu/orders_test.go` — real Win7 order batches,
  bounds deltas, compact MemBlt runs, signed delta decoding, cacheId mask,
  compressed/uncompressed bitmap orientation.
* `internal/grdp/order_renderer_test.go` — waiting-list cache bitmap +
  MemBlt, bounds scope.
* `internal/grdp/protocol/pdu/dump_replay_test.go` — optional offline replay
  of ORDERS payload dumps (`WIN_RDP_DUMP_DIR=<dir>`, optional
  `WIN_RDP_DUMP_BMP_DIR=<dir>` to dump decoded bitmaps as PNG,
  `WIN_RDP_DUMP_BATCH=<n>` to pick one batch).

## 6. Usage notes (from a Win7 Oracle Forms deployment)

* Run the controller with `no_agent=true` (`win-rdp-mcp.toml`) to avoid the
  automatic Win+R agent launch inside the session.
* The client can be driven through the small JSON-RPC wrapper
  `win-rdp-mcp-client.mjs` (seq/call/tools/schema); see `docs/win-rdp-mcp调用说明.md`
  in the release bundle for a field-tested guide (Chinese).