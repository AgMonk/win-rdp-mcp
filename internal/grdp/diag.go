package grdp

import (
	"fmt"
	"os"
)

// diagOn enables legacy order/bitmap diagnostics (WIN_RDP_DIAG=1). Lines go
// straight to stderr so they show up regardless of the slog level.
var diagOn = os.Getenv("WIN_RDP_DIAG") != ""

func diagf(format string, args ...any) {
	if !diagOn {
		return
	}
	fmt.Fprintf(os.Stderr, "[rdpdiag] "+format+"\n", args...)
}