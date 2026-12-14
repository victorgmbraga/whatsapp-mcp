package wa

import (
	"bytes"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
	"rsc.io/qr"
)

// A pairing payload of the length and alphabet WhatsApp sends: a ref, then
// three base64 keys, comma separated. Not a real one.
var pairingCode = "2@" + strings.Repeat("Ab3/x+Q9", 12) + "," +
	strings.Repeat("Zk0=", 11) + "," + strings.Repeat("pQ7r", 11) + "," + strings.Repeat("Mn+2", 6)

// The drawing must hold exactly the code's modules inside a full quiet zone,
// or a phone camera reads something else or nothing.
func TestQRDrawsEveryModule(t *testing.T) {
	var out bytes.Buffer
	if err := writeQR(&out, pairingCode); err != nil {
		t.Fatal(err)
	}
	code, err := qr.Encode(pairingCode, qr.L)
	if err != nil {
		t.Fatal(err)
	}

	n := code.Size + 2*qrQuietZone
	want := func(x, y int) bool { // true is light
		inside := x >= qrQuietZone && x < qrQuietZone+code.Size &&
			y >= qrQuietZone && y < qrQuietZone+code.Size
		return !inside || !code.Black(x-qrQuietZone, y-qrQuietZone)
	}

	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != (n+1)/2 {
		t.Fatalf("%d lines for %d module rows", len(lines), n)
	}
	for i, line := range lines {
		cells := []rune(line)
		if len(cells) != n {
			t.Fatalf("line %d is %d cells wide, want %d", i, len(cells), n)
		}
		for x, r := range cells {
			var top, bottom bool
			switch r {
			case '█':
				top, bottom = true, true
			case '▀':
				top = true
			case '▄':
				bottom = true
			case ' ':
			default:
				t.Fatalf("line %d has %q", i, r)
			}
			if y := 2 * i; top != want(x, y) {
				t.Fatalf("module (%d,%d) light=%v, want %v", x, y, top, want(x, y))
			}
			if y := 2*i + 1; y < n && bottom != want(x, y) {
				t.Fatalf("module (%d,%d) light=%v, want %v", x, y, bottom, want(x, y))
			}
		}
	}
}

// A code that cannot be drawn must not end pairing: the raw code is still on
// screen, and the user is told what to do with it.
func TestUndrawableQRKeepsTheRawCode(t *testing.T) {
	long := strings.Repeat("x", 4000) // over what any QR version holds
	if err := writeQR(&bytes.Buffer{}, long); err == nil {
		t.Fatal("drew a code too long for QR")
	}

	var out bytes.Buffer
	c := testClient(t)
	c.out = &out
	ch := make(chan whatsmeow.QRChannelItem, 2)
	ch <- whatsmeow.QRChannelItem{Event: "code", Code: long}
	ch <- whatsmeow.QRChannelSuccess
	close(ch)
	if err := c.waitForPairing(t.Context(), ch); err != nil {
		t.Fatalf("pairing failed over a drawing: %v", err)
	}
	if got := out.String(); !strings.Contains(got, "QR-CODE: "+long) || !strings.Contains(got, "Could not draw") {
		t.Fatalf("output did not keep the raw code and explain:\n%.300s", got)
	}
}
