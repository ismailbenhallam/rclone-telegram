package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// fakeLogin is the Telegram side of a login: scripted answers to token
// exports and imports, and the phone and password checks.
type fakeLogin struct {
	t        *testing.T
	password string

	mu       sync.Mutex
	exports  []any // answers in order, the last one repeats
	imported any
	migrated int
	active   int // RPCs in flight, to detect overlaps
}

func answer(v any, output bin.Decoder) error {
	if err, ok := v.(error); ok {
		return err
	}
	output.(*tg.AuthLoginTokenBox).LoginToken = v.(tg.AuthLoginTokenClass)
	return nil
}

func (f *fakeLogin) invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	defer f.enter()()
	f.mu.Lock()
	defer f.mu.Unlock()
	switch input.(type) {
	case *tg.AuthExportLoginTokenRequest:
		v := f.exports[0]
		if len(f.exports) > 1 {
			f.exports = f.exports[1:]
		}
		return answer(v, output)
	case *tg.AuthImportLoginTokenRequest:
		return answer(f.imported, output)
	}
	f.t.Errorf("unexpected request %T", input)
	return errors.New("unexpected request")
}

// enter fails the test if two login steps run at the same time.
func (f *fakeLogin) enter() func() {
	f.mu.Lock()
	f.active++
	if f.active > 1 {
		f.t.Error("login steps overlap")
	}
	f.mu.Unlock()
	time.Sleep(time.Millisecond)
	return func() {
		f.mu.Lock()
		f.active--
		f.mu.Unlock()
	}
}

func (f *fakeLogin) SendCode(context.Context, string, auth.SendCodeOptions) (tg.AuthSentCodeClass, error) {
	defer f.enter()()
	return &tg.AuthSentCode{PhoneCodeHash: "hash"}, nil
}

func (f *fakeLogin) SignIn(context.Context, string, string, string) (*tg.AuthAuthorization, error) {
	defer f.enter()()
	return nil, auth.ErrPasswordAuthNeeded
}

func (f *fakeLogin) Password(_ context.Context, pw string) (*tg.AuthAuthorization, error) {
	defer f.enter()()
	if pw != f.password {
		return nil, errors.New("invalid password")
	}
	return &tg.AuthAuthorization{}, nil
}

func newTestLogin(t *testing.T, f *fakeLogin) *webLogin {
	if f == nil {
		f = &fakeLogin{}
	}
	f.t = t
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &webLogin{
		ctx:  ctx,
		api:  tg.NewClient(telegram.InvokeFunc(f.invoke)),
		auth: f,
		migrate: func(_ context.Context, dc int) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.migrated = dc
			return nil
		},
		opt:   &Options{APIID: 1, APIHash: "x"},
		check: make(chan bool, 1),
		done:  make(chan struct{}),

		doneSeen: make(chan struct{}),
	}
}

func post(t *testing.T, h http.Handler, path string, form url.Values) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	h.ServeHTTP(rec, req)
	if rec.Code >= 400 {
		t.Fatalf("POST %s: code %d", path, rec.Code)
	}
}

func waitState(t *testing.T, h http.Handler, what string, ok func(loginState) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok(getState(t, h)) {
		if time.Now().After(deadline) {
			t.Fatalf("no %s, state %+v", what, getState(t, h))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func isView(v string) func(loginState) bool {
	return func(s loginState) bool { return s.View == v }
}

func testToken(s string) *tg.AuthLoginToken {
	return &tg.AuthLoginToken{Token: []byte(s), Expires: int(time.Now().Add(30 * time.Second).Unix())}
}

var (
	tokenAccepted  = &tg.AuthLoginTokenSuccess{Authorization: &tg.AuthAuthorization{}}
	passwordNeeded = tgerr.New(401, "SESSION_PASSWORD_NEEDED")
)

// TestQRLogin walks the QR flow: not scanned yet, then each way Telegram
// can report an accepted token.
func TestQRLogin(t *testing.T) {
	migrate := &tg.AuthLoginTokenMigrateTo{DCID: 4, Token: []byte("m")}
	for _, tc := range []struct {
		name     string
		accepted any
		imported any
		password bool
	}{
		{"same DC", tokenAccepted, nil, false},
		{"same DC with password", passwordNeeded, nil, true},
		{"other DC", migrate, tokenAccepted, false},
		{"other DC with password", migrate, passwordNeeded, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeLogin{
				password: "right",
				exports:  []any{testToken("a"), testToken("b"), tc.accepted},
				imported: tc.imported,
			}
			w := newTestLogin(t, f)
			h := w.handler()
			getState(t, h) // the page is open
			go w.runQR()
			post(t, h, "/check", nil)
			waitState(t, h, "not scanned message", func(s loginState) bool {
				return strings.Contains(s.Info, "No scan detected")
			})
			post(t, h, "/check", nil)
			if tc.password {
				waitState(t, h, "password view", isView("password"))
				// A typo must not end the login.
				post(t, h, "/password", url.Values{"password": {"wrong"}})
				if s := getState(t, h); s.View != "password" || s.Error == "" {
					t.Fatalf("after wrong password: %+v", s)
				}
				post(t, h, "/password", url.Values{"password": {"right"}})
			}
			waitState(t, h, "done view", isView("done"))
			<-w.done
			if w.err != nil {
				t.Fatal(w.err)
			}
			if tc.imported != nil && f.migrated != 4 {
				t.Errorf("migrated to DC %d, want 4", f.migrated)
			}
		})
	}
}

// TestQRFirstExportFails checks that a login which cannot even start ends
// with the error, instead of leaving the terminal waiting.
func TestQRFirstExportFails(t *testing.T) {
	w := newTestLogin(t, &fakeLogin{exports: []any{tgerr.New(400, "API_ID_INVALID")}})
	w.runQR()
	<-w.done
	if !tgerr.Is(w.err, "API_ID_INVALID") {
		t.Fatalf("got %v", w.err)
	}
}

// TestQRRefreshFails checks that a later failure is shown and retried.
func TestQRRefreshFails(t *testing.T) {
	w := newTestLogin(t, &fakeLogin{exports: []any{testToken("a"), errors.New("boom"), tokenAccepted}})
	h := w.handler()
	go w.runQR()
	post(t, h, "/check", nil)
	waitState(t, h, "error", func(s loginState) bool { return strings.Contains(s.Error, "boom") })
	post(t, h, "/check", nil)
	waitState(t, h, "done view", isView("done"))
}

// TestPhoneLoginWhileQRRefreshes checks the phone door, and that its steps
// never overlap with QR token refreshes (fakeLogin.enter).
func TestPhoneLoginWhileQRRefreshes(t *testing.T) {
	w := newTestLogin(t, &fakeLogin{password: "right", exports: []any{testToken("a")}})
	h := w.handler()
	go w.runQR()
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 20 {
			post(t, h, "/check", nil)
			time.Sleep(time.Millisecond)
		}
	})
	post(t, h, "/phone", url.Values{"phone": {"+10000000000"}})
	waitState(t, h, "code view", isView("code"))
	post(t, h, "/code", url.Values{"code": {"12345"}})
	waitState(t, h, "password view", isView("password"))
	// A double submit logs in once and reports no error.
	for range 2 {
		wg.Go(func() { post(t, h, "/password", url.Values{"password": {"right"}}) })
	}
	wg.Wait()
	if s := getState(t, h); s.View != "done" || s.Error != "" {
		t.Fatalf("state %+v", s)
	}
}

// startLogin runs the login on a real server, as rclone config does.
func startLogin(t *testing.T, w *webLogin) (url string, result <-chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	res := make(chan error, 1)
	go func() { res <- w.run(ln, "test") }()
	return fmt.Sprintf("http://%v/test/", ln.Addr()), res
}

func waitResult(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("login did not return")
		return nil
	}
}

func httpGet(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// TestDoneReachesPage checks that the server outlives the login until the
// page has shown it, then stops.
func TestDoneReachesPage(t *testing.T) {
	w := newTestLogin(t, &fakeLogin{exports: []any{testToken("a")}})
	base, result := startLogin(t, w)
	httpGet(t, base+"state")
	w.finish(nil)
	select {
	case <-result:
		t.Fatal("server stopped before the page could show the result")
	case <-time.After(100 * time.Millisecond):
	}
	if s := httpGet(t, base+"state"); !strings.Contains(s, `"view":"done"`) {
		t.Fatalf("state %s", s)
	}
	if err := waitResult(t, result); err != nil {
		t.Fatal(err)
	}
	if _, err := http.Get(base); err == nil {
		t.Error("server still running after the login")
	}
}

// TestPageNeedsSecret checks that the login is only reachable with the
// full URL, and that a form post leads back to it.
func TestPageNeedsSecret(t *testing.T) {
	w := newTestLogin(t, &fakeLogin{exports: []any{testToken("a")}})
	base, result := startLogin(t, w)
	root, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/", "/state", "/qr.png", "/wrong/state"} {
		resp, err := http.Get(root.Scheme + "://" + root.Host + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: code %d, want 404", path, resp.StatusCode)
		}
	}
	resp, err := http.PostForm(base+"phone", url.Values{"phone": {"+10000000000"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Request.URL.String() != base {
		t.Errorf("after form post: code %d, wrong page", resp.StatusCode)
	}
	if resp.Header.Get("Content-Security-Policy") == "" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Error("missing security headers")
	}
	if s := httpGet(t, base+"state"); !strings.Contains(s, `"view":"code"`) {
		t.Errorf("state %s", s)
	}
	w.finish(nil)
	httpGet(t, base+"state")
	if err := waitResult(t, result); err != nil {
		t.Fatal(err)
	}
}

// TestPasswordWithoutPage checks that a scan from the terminal of an
// account with two-step verification moves on to asking in the terminal.
func TestPasswordWithoutPage(t *testing.T) {
	w := newTestLogin(t, &fakeLogin{exports: []any{testToken("a"), passwordNeeded}})
	w.check <- true
	_, result := startLogin(t, w)
	if err := waitResult(t, result); !errors.Is(err, auth.ErrPasswordAuthNeeded) {
		t.Fatalf("got %v", err)
	}
}

// TestStepTimeoutIsNotLoginTimeout checks that a slow Telegram answer is not
// reported as a login nobody completed.
func TestStepTimeoutIsNotLoginTimeout(t *testing.T) {
	w := newTestLogin(t, &fakeLogin{exports: []any{context.DeadlineExceeded}})
	_, result := startLogin(t, w)
	if err := waitResult(t, result); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}

// TestLoginTimeout checks the error of a login nobody completed.
func TestLoginTimeout(t *testing.T) {
	w := newTestLogin(t, &fakeLogin{exports: []any{testToken("a")}})
	ctx, cancel := context.WithTimeout(w.ctx, 50*time.Millisecond)
	defer cancel()
	w.ctx = ctx
	_, result := startLogin(t, w)
	if err := waitResult(t, result); err == nil || !strings.Contains(err.Error(), "not completed") {
		t.Fatalf("got %v", err)
	}
}

// TestRestart checks the way back from a code that never came: the QR
// login pauses while the code is expected and resumes afterwards.
func TestRestart(t *testing.T) {
	f := &fakeLogin{exports: []any{testToken("a"), testToken("b"), tokenAccepted}}
	w := newTestLogin(t, f)
	h := w.handler()
	post(t, h, "/phone", url.Values{"phone": {"+10000000000"}})
	go w.runQR()
	for range 3 {
		post(t, h, "/check", nil)
		time.Sleep(5 * time.Millisecond)
	}
	if s := getState(t, h); s.View != "code" || s.QR != 0 {
		t.Fatalf("QR login did not pause: %+v", s)
	}
	post(t, h, "/restart", nil)
	waitState(t, h, "QR code after restart", func(s loginState) bool { return s.View == "choose" && s.QR > 0 })
	post(t, h, "/check", nil)
	waitState(t, h, "second QR code", func(s loginState) bool { return s.QR == 2 })
	post(t, h, "/check", nil)
	waitState(t, h, "done view", isView("done"))
}

func TestTokenWait(t *testing.T) {
	now := time.Unix(1000, 0)
	for _, tc := range []struct{ left, want time.Duration }{
		{20 * time.Second, 20 * time.Second},
		{time.Second, minTokenWait},
		{-time.Hour, maxTokenWait}, // local clock ahead
		{time.Hour, maxTokenWait},  // local clock behind
	} {
		if got := tokenWait(now.Add(tc.left), now); got != tc.want {
			t.Errorf("%v left: got %v, want %v", tc.left, got, tc.want)
		}
	}
}
