package telegram

import (
	"fmt"
	"os"
	"strings"

	"github.com/gotd/td/tgerr"
	"github.com/rclone/rclone/lib/terminal"
	rscqr "rsc.io/qr"
)

// QR code rendering for the terminal and the login page (weblogin.go).

// qrBitmap encodes the login URL as a QR code.
func qrBitmap(url string) (*rscqr.Code, error) {
	return rscqr.Encode(url, rscqr.M)
}

// qrBlack reports whether module (x, y) is black, treating everything
// outside the code as white (the quiet zone).
func qrBlack(code *rscqr.Code, x, y int) bool {
	if x < 0 || y < 0 || x >= code.Size || y >= code.Size {
		return false
	}
	return code.Black(x, y)
}

// renderQRTerminal renders the code with half-block characters: two
// modules per character cell, so a login QR stays compact (~45x23). With
// color it is black on white whatever the terminal theme: many scanners
// cannot read the inverted code a dark theme would show.
func renderQRTerminal(code *rscqr.Code, color bool) string {
	const quiet = 2
	var b strings.Builder
	for y := -quiet; y < code.Size+quiet; y += 2 {
		if color {
			b.WriteString("\x1b[38;5;16;48;5;231m")
		}
		for x := -quiet; x < code.Size+quiet; x++ {
			switch top, bottom := qrBlack(code, x, y), qrBlack(code, x, y+1); {
			case top && bottom:
				b.WriteRune('█')
			case top:
				b.WriteRune('▀')
			case bottom:
				b.WriteRune('▄')
			default:
				b.WriteRune(' ')
			}
		}
		if color {
			b.WriteString("\x1b[0m")
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// printQRToTerminal shows the QR in the terminal. The login URL is a
// bearer credential, so it is never written to a file. It goes to stderr:
// stdout is for the result of rclone config --non-interactive.
func printQRToTerminal(code *rscqr.Code, pageURL string) {
	color := terminal.IsTerminal(int(os.Stderr.Fd()))
	fmt.Fprintf(os.Stderr, "\nScan this QR code with Telegram (Settings > Devices > Link Device):\n%s\nLogin page (open on another screen): %s\nWaiting for scan...\n", renderQRTerminal(code, color), pageURL)
}

// errSessionPasswordNeeded reports whether err is Telegram asking for
// the account's two-step verification password.
func errSessionPasswordNeeded(err error) bool {
	return err != nil && tgerr.Is(err, "SESSION_PASSWORD_NEEDED")
}
