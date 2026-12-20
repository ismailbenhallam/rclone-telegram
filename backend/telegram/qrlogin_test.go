package telegram

import (
	"context"
	"encoding/json"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
)

func TestRenderQRTerminal(t *testing.T) {
	code, err := qrBitmap("tg://login?token=dGVzdA")
	if err != nil {
		t.Fatal(err)
	}
	out := renderQRTerminal(code, false)
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	// Half-block rendering: (size + 2*quiet) rows of modules, two per line.
	wantLines := (code.Size + 4 + 1) / 2
	if len(lines) != wantLines {
		t.Errorf("got %d lines, want %d", len(lines), wantLines)
	}
	wantWidth := code.Size + 4
	for i, line := range lines {
		if n := len([]rune(line)); n != wantWidth {
			t.Errorf("line %d: got width %d, want %d", i, n, wantWidth)
		}
	}
	if !strings.Contains(out, "█") {
		t.Error("rendered QR contains no full blocks")
	}
	const on, off = "\x1b[38;5;16;48;5;231m", "\x1b[0m"
	colored := renderQRTerminal(code, true)
	if strings.Count(colored, on) != wantLines {
		t.Error("not every line sets the colors")
	}
	if strings.NewReplacer(on, "", off, "").Replace(colored) != out {
		t.Error("colors change the code")
	}
}

// TestQRImagePerLogin checks that each login page serves its own QR code:
// the token in it logs whoever holds it into one specific session.
func TestQRImagePerLogin(t *testing.T) {
	get := func(w *webLogin) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		w.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/qr.png", nil))
		return rec
	}
	a, b := newTestLogin(t, nil), newTestLogin(t, nil)
	code, err := qrBitmap("tg://login?token=dGVzdA")
	if err != nil {
		t.Fatal(err)
	}
	a.setPageQR(code)
	if rec := get(b); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("other login: code %d, want 503", rec.Code)
	}
	img, err := png.Decode(get(a).Body)
	if err != nil {
		t.Fatal(err)
	}
	if want := (code.Size + 8) * code.Scale; img.Bounds().Dx() != want {
		t.Errorf("image width %d, want %d", img.Bounds().Dx(), want)
	}
}

// TestWebLoginPage checks the login page shell: a method chooser with
// separate QR and phone views (never both visible at once), client-side
// view switching driven by /state polling instead of a meta refresh,
// the "I scanned it" button, and password delivery to the QR flow.
func TestWebLoginPage(t *testing.T) {
	w := newTestLogin(t, nil)
	h := w.handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("page: code %d", rec.Code)
	}
	for _, want := range []string{`id="view-choose"`, `id="view-qr"`, `id="view-phone"`, `id="view-code"`, `id="view-password"`, `id="view-done"`, "I scanned it", "fetch('state')", `name="phone"`, `type="password"`} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if strings.Contains(body, `http-equiv="refresh"`) {
		t.Error("page must not auto-refresh: views switch via /state polling")
	}
	if !strings.Contains(body, `id="view-qr" hidden`) || !strings.Contains(body, `id="view-phone" hidden`) {
		t.Error("qr and phone views must start hidden behind the method chooser")
	}

	// The "I scanned it" button wakes up the QR loop, and never blocks.
	for range 3 {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/check", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("check: code %d", rec.Code)
		}
	}
	select {
	case <-w.check:
	default:
		t.Fatal("check did not reach the QR loop")
	}
}

func getState(t *testing.T, h http.Handler) loginState {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/state", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("state: code %d", rec.Code)
	}
	var st loginState
	if err := json.NewDecoder(rec.Body).Decode(&st); err != nil {
		t.Fatalf("state JSON: %v", err)
	}
	return st
}

// TestWebLoginStateRouting checks the server-driven view order the page
// polls: password beats code beats the chooser, done beats everything.
func TestWebLoginStateRouting(t *testing.T) {
	w := newTestLogin(t, nil)
	h := w.handler()
	if st := getState(t, h); st.View != "choose" {
		t.Fatalf("initial view %q, want choose", st.View)
	}
	w.mu.Lock()
	w.codeHash = "hash"
	w.mu.Unlock()
	if st := getState(t, h); st.View != "code" {
		t.Fatalf("after code sent: %+v", st)
	}
	w.mu.Lock()
	w.needPassword = true
	w.mu.Unlock()
	if st := getState(t, h); st.View != "password" {
		t.Fatalf("password must beat code: %+v", st)
	}
	w.finish(nil)
	if st := getState(t, h); st.View != "done" {
		t.Fatalf("after finish: %+v", st)
	}
}

// TestConfigureLoginMethodRouting checks that the config state machine
// routes to the phone flow, the QR flow, or the method chooser based on
// the login_method option — without any network access (no session is
// stored, so configure never connects in these states).
func TestConfigureLoginMethodRouting(t *testing.T) {
	for _, tc := range []struct {
		method string
		state  string
		want   string
	}{
		{"phone", "", "phone"},
		{"qr", "", "qr_wait"},
		{"", "", "method"},
	} {
		m := configmap.Simple{
			"api_id":       "1",
			"api_hash":     "x",
			"login_method": tc.method,
		}
		out, err := configure(context.Background(), "test", m, fs.ConfigIn{State: tc.state})
		if err != nil {
			t.Fatalf("method %q state %q: %v", tc.method, tc.state, err)
		}
		if out == nil || out.State != tc.want {
			t.Errorf("method %q state %q: got %+v, want state %q", tc.method, tc.state, out, tc.want)
		}
	}
}

// TestConfigureMethodChoice checks that the answer to the method question
// wins over login_method and is not stored.
func TestConfigureMethodChoice(t *testing.T) {
	for result, want := range map[string]string{"qr": "qr_wait", "phone": "phone"} {
		for _, stored := range []string{"", "qr", "phone"} {
			m := configmap.Simple{"api_id": "1", "api_hash": "x", "login_method": stored}
			out, err := configure(context.Background(), "test", m, fs.ConfigIn{State: "method_done", Result: result})
			if err != nil {
				t.Fatal(err)
			}
			if out.State != want || m["login_method"] != stored {
				t.Errorf("chose %q with %q stored: state %q, now stored %q", result, stored, out.State, m["login_method"])
			}
		}
	}
}
