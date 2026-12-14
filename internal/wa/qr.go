package wa

import (
	"io"
	"strings"

	"rsc.io/qr"
)

// qrQuietZone is the blank margin, in modules, that the QR standard asks for
// around the code. Cameras lose the code without it.
const qrQuietZone = 4

// writeQR draws text as a QR code for a terminal, two rows of modules per
// line, so the code is about as tall as it is wide.
//
// The light modules are drawn as filled blocks and the dark ones are left to
// the terminal's background. That reads correctly on the usual light-on-dark
// terminal, which is where the pairing command runs.
func writeQR(w io.Writer, text string) error {
	code, err := qr.Encode(text, qr.L)
	if err != nil {
		return err
	}

	n := code.Size + 2*qrQuietZone
	// Black reports false outside the code, which gives the quiet zone. Below
	// the last row there is nothing, so that is left to the background.
	light := func(x, y int) bool {
		return y < n && !code.Black(x-qrQuietZone, y-qrQuietZone)
	}

	var b strings.Builder
	for y := 0; y < n; y += 2 {
		for x := 0; x < n; x++ {
			switch top, bottom := light(x, y), light(x, y+1); {
			case top && bottom:
				b.WriteRune('█')
			case top:
				b.WriteRune('▀')
			case bottom:
				b.WriteRune('▄')
			default:
				b.WriteByte(' ')
			}
		}
		b.WriteByte('\n')
	}
	_, err = io.WriteString(w, b.String())
	return err
}
