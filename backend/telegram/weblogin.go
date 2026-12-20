package telegram

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/tg"
	rscqr "rsc.io/qr"
)

// This file is the web login used by the "qr" login method. One local
// page offers every door Telegram has, but only one flow is visible at a
// time:
//
//   - first the user picks a method: QR code or phone number;
//   - QR code (auto-refreshed image, for accounts that never receive
//     codes), with an "I scanned it" button that checks for the scan
//     right away instead of waiting for the next token refresh;
//   - phone number -> login code -> done, for accounts that do;
//   - the two-step verification password, which the page switches to
//     automatically whenever Telegram requires it, after a code sign-in
//     or after a QR scan.
//
// The page is a static shell: the browser polls state every couple of
// seconds and swaps views client-side, so nothing is ever re-rendered
// (and no half-typed form wiped) by a page reload. Submitted values are
// only used in memory for the running login: they are never logged and
// never written to disk. The page is served only while the login runs.

// webAuth is the part of auth.Client the page uses.
type webAuth interface {
	SendCode(ctx context.Context, phone string, options auth.SendCodeOptions) (tg.AuthSentCodeClass, error)
	SignIn(ctx context.Context, phone, code, codeHash string) (*tg.AuthAuthorization, error)
	Password(ctx context.Context, password string) (*tg.AuthAuthorization, error)
}

// loginOpTimeout bounds one step of the login, so that a long FLOOD_WAIT
// is reported on the page instead of blocking it.
const loginOpTimeout = time.Minute

type webLogin struct {
	ctx     context.Context
	api     *tg.Client
	auth    webAuth
	migrate func(ctx context.Context, dcID int) error
	opt     *Options
	url     string

	// opMu serializes the login steps. They all act on the same Telegram
	// authorization key, so a QR token refresh must not run (and maybe
	// switch data centers) in the middle of a code or password check.
	opMu sync.Mutex

	mu           sync.Mutex
	qrPNG        []byte // current login QR code
	qrCount      int    // how many QR codes were shown so far
	phone        string
	codeHash     string
	needPassword bool
	lastError    string
	info         string
	authorized   bool
	lastSeen     time.Time // last time a browser polled the page

	doneSeen chan struct{} // closed once a browser got the "done" state
	seenOnce sync.Once

	// check wakes up the QR loop: true if the user pressed "I scanned it",
	// false if the QR login was resumed.
	check    chan bool
	done     chan struct{}
	doneOnce sync.Once
	err      error
}

// listenQR listens on the login page port, falling back to any free port.
func listenQR() (net.Listener, error) {
	ln, err := net.Listen("tcp", ":8899")
	if err == nil {
		return ln, nil
	}
	return net.Listen("tcp", ":0")
}

func newWebLogin(ctx context.Context, client *telegram.Client, opt *Options) *webLogin {
	return &webLogin{
		ctx:     ctx,
		api:     client.API(),
		auth:    client.Auth(),
		migrate: client.MigrateTo,
		opt:     opt,
		check:   make(chan bool, 1),

		doneSeen: make(chan struct{}),
		done:     make(chan struct{}),
	}
}

func (w *webLogin) finish(err error) {
	w.doneOnce.Do(func() {
		w.mu.Lock()
		w.err = err
		w.authorized = err == nil
		w.mu.Unlock()
		close(w.done)
	})
}

func (w *webLogin) setError(format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lastError = fmt.Sprintf(format, args...)
	w.info = ""
}

func (w *webLogin) setInfo(format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.info = fmt.Sprintf(format, args...)
	w.lastError = ""
}

func (w *webLogin) clearMessages() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lastError, w.info = "", ""
}

// requirePassword switches the page to the two-step password view. If
// nobody has opened the page (the QR code was scanned from the terminal),
// the login returns instead, to ask for the password in the terminal.
func (w *webLogin) requirePassword() {
	w.mu.Lock()
	w.needPassword, w.lastError, w.info = true, "", ""
	opened := !w.lastSeen.IsZero()
	w.mu.Unlock()
	if !opened {
		w.finish(auth.ErrPasswordAuthNeeded)
	}
}

// passwordPending reports whether Telegram is waiting for the password.
func (w *webLogin) passwordPending() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.needPassword && !w.authorized
}

// codePending reports whether a login code was sent and not used yet.
func (w *webLogin) codePending() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.codeHash != ""
}

func (w *webLogin) isAuthorized() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.authorized
}

// setPageQR stores the QR code shown on this login's page. It belongs to
// the webLogin, not the process: two logins running at once must never
// show each other's token.
func (w *webLogin) setPageQR(code *rscqr.Code) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.qrPNG = code.PNG()
	w.qrCount++
}

// loginState is the JSON the page polls to decide which view to show.
// View is the server-driven step: "choose" (nothing pending server-side,
// the browser's own method choice stands), "code", "password" or "done".
type loginState struct {
	View  string `json:"view"`
	Error string `json:"error"`
	Info  string `json:"info"`
	QR    int    `json:"qr"` // changes with every new QR code, 0 = none yet
}

func (w *webLogin) snapshot() loginState {
	w.mu.Lock()
	defer w.mu.Unlock()
	view := "choose"
	switch {
	case w.authorized:
		view = "done"
	case w.needPassword:
		view = "password"
	case w.codeHash != "":
		view = "code"
	}
	return loginState{View: view, Error: w.lastError, Info: w.info, QR: w.qrCount}
}

const (
	// minTokenWait and maxTokenWait bound the wait before a QR token is
	// refreshed. Telegram tokens live about 30 seconds; the bounds matter
	// when the local clock is off.
	minTokenWait = 5 * time.Second
	maxTokenWait = 30 * time.Second
	// maxQRRetryWait bounds the backoff after a failed refresh.
	maxQRRetryWait = time.Minute
)

// tokenWait returns how long to show a token before refreshing it.
func tokenWait(expires, now time.Time) time.Duration {
	wait := expires.Sub(now)
	if wait <= 0 || wait > maxTokenWait {
		// The token is fresh, so the local clock must be wrong.
		return maxTokenWait
	}
	return max(wait, minTokenWait)
}

// runQR keeps a valid QR code on the page until the login moves on. It is
// the only place that exports login tokens. qrlogin.Auth does not fit: it
// gives up after one wrong password, and cannot check for a scan on demand.
func (w *webLogin) runQR() {
	qr := qrlogin.NewQR(w.api, w.opt.APIID, w.opt.APIHash, qrlogin.Options{})
	var retry time.Duration
	for first, asked := true, false; ; first = false {
		token, err := w.stepQR(qr)
		var wait time.Duration
		switch {
		case w.ctx.Err() != nil:
			return
		case errors.Is(err, errCodePending):
			wait = maxTokenWait
		case err != nil && first:
			// No code was ever shown: report it in the terminal.
			w.finish(err)
			return
		case err != nil:
			w.setError("QR login: %v", err)
			retry = min(max(2*retry, minTokenWait), maxQRRetryWait)
			wait = retry
		case token == nil:
			return
		default:
			code, err := qrBitmap(token.URL())
			if err != nil {
				w.finish(err)
				return
			}
			w.setPageQR(code)
			printQRToTerminal(code, w.url)
			if asked {
				w.setInfo("No scan detected yet. Scan the QR code in Telegram (Settings > Devices > Link Device), then press the button again.")
			} else if retry > 0 {
				w.clearMessages()
			}
			retry = 0
			wait = tokenWait(token.Expires(), time.Now())
		}

		timer := time.NewTimer(wait)
		asked = false
		select {
		case <-timer.C:
		case asked = <-w.check:
		case <-w.done:
		case <-w.ctx.Done():
		}
		timer.Stop()
	}
}

// wakeQR makes the QR loop export a token now.
func (w *webLogin) wakeQR(asked bool) {
	select {
	case w.check <- asked:
	default: // already about to
	}
}

// errCodePending pauses the QR login while a login code is expected.
var errCodePending = errors.New("waiting for the login code")

// stepQR exports a login token, which also reports whether the previous
// one was accepted. It returns the new token to show, or nil when there is
// nothing left to show: logged in, or waiting for the password.
func (w *webLogin) stepQR(qr qrlogin.QR) (*qrlogin.Token, error) {
	w.opMu.Lock()
	defer w.opMu.Unlock()
	if w.isAuthorized() || w.passwordPending() {
		return nil, nil
	}
	if w.codePending() {
		// A scan could move the connection to another data center, where
		// the code is not valid.
		return nil, errCodePending
	}
	ctx, cancel := context.WithTimeout(w.ctx, loginOpTimeout)
	defer cancel()
	res, err := qr.ExportResult(ctx)
	if err == nil && res.MigrateTo != nil {
		err = w.importMigrated(ctx, res.MigrateTo)
	}
	switch {
	case errSessionPasswordNeeded(err):
		w.requirePassword()
		return nil, nil
	case err != nil:
		return nil, err
	case res.Token.Empty():
		w.finish(nil)
		return nil, nil
	}
	return &res.Token, nil
}

// importMigrated completes the login of an account on another data center.
func (w *webLogin) importMigrated(ctx context.Context, to *tg.AuthLoginTokenMigrateTo) error {
	if err := w.migrate(ctx, to.DCID); err != nil {
		return fmt.Errorf("switch to DC %d: %w", to.DCID, err)
	}
	res, err := w.api.AuthImportLoginToken(ctx, to.Token)
	if err != nil {
		return fmt.Errorf("import login token: %w", err)
	}
	if s, ok := res.(*tg.AuthLoginTokenSuccess); ok {
		if _, ok := s.Authorization.(*tg.AuthAuthorization); ok {
			return nil
		}
		return fmt.Errorf("unexpected authorization %T", s.Authorization)
	}
	return fmt.Errorf("unexpected response %T", res)
}

func (w *webLogin) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", w.handlePage)
	mux.HandleFunc("GET /state", w.handleState)
	mux.HandleFunc("GET /qr.png", w.handleQRImage)
	mux.HandleFunc("POST /check", w.handleCheck)
	mux.HandleFunc("POST /restart", w.handleRestart)
	mux.HandleFunc("POST /phone", w.handlePhone)
	mux.HandleFunc("POST /code", w.handleCode)
	mux.HandleFunc("POST /password", w.handlePassword)
	return mux
}

// protect serves h under a secret path only. The page is reachable from
// the network, and whoever opens it could finish the login with another
// account, so that the user's files end up there. The secret also stops
// other web sites from posting to the page.
func protect(secret string, h http.Handler) http.Handler {
	h = http.StripPrefix("/"+secret, h)
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		header := rw.Header()
		header.Set("Cache-Control", "no-store")
		header.Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		header.Set("Referrer-Policy", "no-referrer")
		header.Set("X-Content-Type-Options", "nosniff")
		r.Body = http.MaxBytesReader(rw, r.Body, 64<<10)
		h.ServeHTTP(rw, r)
	})
}

// markSeen records that a browser has the page open.
func (w *webLogin) markSeen() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lastSeen = time.Now()
}

func (w *webLogin) handlePage(rw http.ResponseWriter, r *http.Request) {
	w.markSeen()
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = rw.Write([]byte(loginPageHTML))
}

// handleQRImage serves the current QR code as a PNG.
func (w *webLogin) handleQRImage(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	img := w.qrPNG
	w.mu.Unlock()
	if img == nil {
		http.Error(rw, "QR not ready yet", http.StatusServiceUnavailable)
		return
	}
	rw.Header().Set("Content-Type", "image/png")
	_, _ = rw.Write(img)
}

func (w *webLogin) handleState(rw http.ResponseWriter, r *http.Request) {
	rw.Header().Set("Content-Type", "application/json")
	w.markSeen()
	s := w.snapshot()
	_ = json.NewEncoder(rw).Encode(s)
	if s.View == "done" {
		w.seenOnce.Do(func() { close(w.doneSeen) })
	}
}

// handleCheck answers the "I scanned it" button: it asks for an
// immediate scan check and returns the current state; the page keeps
// polling state and moves on (password or done view) as soon as the
// check lands.
func (w *webLogin) handleCheck(rw http.ResponseWriter, r *http.Request) {
	w.wakeQR(true)
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(w.snapshot())
}

// handleRestart goes back to the method choice, for example after a wrong
// phone number or a code that never came.
func (w *webLogin) handleRestart(rw http.ResponseWriter, _ *http.Request) {
	w.opMu.Lock()
	defer w.opMu.Unlock()
	w.clearMessages()
	if w.codePending() {
		w.mu.Lock()
		w.phone, w.codeHash = "", ""
		w.mu.Unlock()
		w.wakeQR(false)
	}
	rw.WriteHeader(http.StatusNoContent)
}

// redirectHome goes back to the page. The URL is relative because the
// handlers do not see the secret path prefix.
func (w *webLogin) redirectHome(rw http.ResponseWriter) {
	rw.Header().Set("Location", "./")
	rw.WriteHeader(http.StatusSeeOther)
}

func (w *webLogin) handlePhone(rw http.ResponseWriter, r *http.Request) {
	phone := strings.TrimSpace(r.PostFormValue("phone"))
	if phone == "" {
		w.setError("Phone number is empty.")
		w.redirectHome(rw)
		return
	}
	w.opMu.Lock()
	defer w.opMu.Unlock()
	if w.isAuthorized() || w.passwordPending() {
		w.redirectHome(rw)
		return
	}
	ctx, cancel := context.WithTimeout(w.ctx, loginOpTimeout)
	defer cancel()
	sent, err := w.auth.SendCode(ctx, phone, auth.SendCodeOptions{})
	if err != nil {
		w.setError("Sending code failed: %v", err)
		w.redirectHome(rw)
		return
	}
	switch s := sent.(type) {
	case *tg.AuthSentCode:
		w.mu.Lock()
		w.phone, w.codeHash, w.lastError, w.info = phone, s.PhoneCodeHash, "", ""
		w.mu.Unlock()
	case *tg.AuthSentCodeSuccess:
		w.finish(nil)
	default:
		w.setError("Unexpected response %T", sent)
	}
	w.redirectHome(rw)
}

func (w *webLogin) handleCode(rw http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.PostFormValue("code"))
	w.opMu.Lock()
	defer w.opMu.Unlock()
	if w.isAuthorized() || w.passwordPending() {
		w.redirectHome(rw)
		return
	}
	w.mu.Lock()
	phone, hash := w.phone, w.codeHash
	w.mu.Unlock()
	if phone == "" || hash == "" {
		w.setError("Enter your phone number first.")
		w.redirectHome(rw)
		return
	}
	ctx, cancel := context.WithTimeout(w.ctx, loginOpTimeout)
	defer cancel()
	_, err := w.auth.SignIn(ctx, phone, code, hash)
	switch {
	case err == nil:
		w.finish(nil)
	case errors.Is(err, auth.ErrPasswordAuthNeeded):
		w.requirePassword()
	default:
		w.setError("Sign in failed: %v", err)
	}
	w.redirectHome(rw)
}

func (w *webLogin) handlePassword(rw http.ResponseWriter, r *http.Request) {
	pw := r.PostFormValue("password") // never logged, never stored on disk
	w.opMu.Lock()
	defer w.opMu.Unlock()
	switch {
	case w.isAuthorized():
		// A double submit: the first one logged in.
	case !w.passwordPending():
		w.setError("No password was requested.")
	case pw == "":
		w.setError("Password is empty.")
	default:
		// The check is the same whether a code or a QR scan led here, and
		// a wrong password can be corrected and sent again.
		ctx, cancel := context.WithTimeout(w.ctx, loginOpTimeout)
		defer cancel()
		if _, err := w.auth.Password(ctx, pw); err != nil {
			w.setError("Password check failed: %v", err)
		} else {
			w.finish(nil)
		}
	}
	w.redirectHome(rw)
}

// runWebLogin serves the login page and blocks until one of the doors
// completes the login, the context ends, or ten minutes pass. It returns
// auth.ErrPasswordAuthNeeded if only the two-step password is missing and
// it was not given on the page.
func runWebLogin(ctx context.Context, client *telegram.Client, opt *Options) error {
	ctx, cancel := context.WithTimeout(ctx, webLoginTimeout)
	defer cancel()
	ln, err := listenQR()
	if err != nil {
		return fmt.Errorf("login page: %w", err)
	}
	return newWebLogin(ctx, client, opt).run(ln, rand.Text())
}

// webLoginTimeout is how long the login page stays up.
const webLoginTimeout = 10 * time.Minute

var errLoginTimeout = fmt.Errorf("not completed within %v", webLoginTimeout)

func (w *webLogin) run(ln net.Listener, secret string) error {
	ctx, cancel := context.WithCancel(w.ctx)
	w.ctx = ctx
	w.url = fmt.Sprintf("http://127.0.0.1:%d/%s/", ln.Addr().(*net.TCPAddr).Port, secret)
	server := &http.Server{
		Handler:           protect(secret, w.handler()),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
	}
	go func() { _ = server.Serve(ln) }()

	fmt.Fprintf(os.Stderr, "\nTelegram login page: %s\nTo open it on another device, replace 127.0.0.1 with this machine's address. Do not\nshare the link: it gives access to this login. The connection is not encrypted, so\nuse it over a network you trust.\n", w.url)
	qrDone := make(chan struct{})
	go func() {
		defer close(qrDone)
		w.runQR()
	}()

	select {
	case <-w.done:
		if w.err == nil {
			w.awaitDonePage()
		}
	case <-ctx.Done():
		err := ctx.Err()
		if errors.Is(err, context.DeadlineExceeded) {
			err = errLoginTimeout
		}
		w.finish(err) // no effect if the login completed just now
	}

	// Nothing may touch the client once the caller has it back, so wait for
	// the QR loop and the running requests.
	cancel()
	<-qrDone
	stopCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()
	if server.Shutdown(stopCtx) != nil {
		_ = server.Close()
	}
	if w.err == errLoginTimeout && w.passwordPending() {
		return auth.ErrPasswordAuthNeeded
	}
	return w.err
}

// awaitDonePage keeps the server up until the open page, if any, has
// picked up that the login is complete.
func (w *webLogin) awaitDonePage() {
	w.mu.Lock()
	open := time.Since(w.lastSeen) < 10*time.Second
	w.mu.Unlock()
	if !open {
		return
	}
	select {
	case <-w.doneSeen:
	case <-time.After(5 * time.Second):
	case <-w.ctx.Done():
	}
}

// loginPageHTML is the static page shell. Views are swapped client-side
// from the /state poll; the only full-page loads are the form posts,
// whose redirect lands back here and lets the poll pick the next view.
const loginPageHTML = `<!doctype html><html><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<link rel="icon" href="data:,">
<title>Telegram login</title></head>
<body style="background:#0e1621;color:#eee;font-family:sans-serif;text-align:center;padding-top:32px">
<h2>Log in to Telegram</h2>
<p id="status" style="min-height:1.2em"></p>

<div id="view-choose">
<p>How do you want to log in?</p>
<button id="btn-qr" style="font-size:18px;padding:10px 18px;margin:6px">QR code</button>
<button id="btn-phone" style="font-size:18px;padding:10px 18px;margin:6px">Phone number + code</button>
</div>

<div id="view-qr" hidden>
<img id="qrimg" alt="Waiting for the QR code..." style="background:#fff;border-radius:16px;width:300px;height:300px">
<p>Scan with Telegram: Settings &gt; Devices &gt; Link Device</p>
<button id="btn-scanned" style="font-size:18px;padding:10px 18px">I scanned it — next</button>
<p><a href="#" class="back" style="color:#8ab4f8">&larr; Other method</a></p>
</div>

<div id="view-phone" hidden>
<p>Log in with your phone number:</p>
<form method="post" action="phone">
<input type="tel" name="phone" placeholder="+33612345678" style="font-size:18px;padding:8px">
<button type="submit" style="font-size:18px;padding:8px">Send code</button>
</form>
<p><a href="#" class="back" style="color:#8ab4f8">&larr; Other method</a></p>
</div>

<div id="view-code" hidden>
<p>Enter the login code Telegram sent you:</p>
<form method="post" action="code">
<input type="text" name="code" inputmode="numeric" autocomplete="one-time-code" placeholder="Login code" style="font-size:18px;padding:8px">
<button type="submit" style="font-size:18px;padding:8px">Sign in</button>
</form>
<p><a href="#" class="back" style="color:#8ab4f8">&larr; Start over</a></p>
</div>

<div id="view-password" hidden>
<h3>Enter your cloud password</h3>
<p>Telegram asks for your two-step verification password to finish this login.</p>
<form method="post" action="password">
<input type="password" id="pwfield" name="password" placeholder="Cloud password" autocomplete="current-password" style="font-size:18px;padding:8px">
<button type="submit" style="font-size:18px;padding:8px">Continue</button>
</form>
</div>

<div id="view-done" hidden>
<h1 style="color:#6f6">Logged in</h1>
<p>You can close this page.</p>
</div>

<script>
var VIEWS = ['choose', 'qr', 'phone', 'code', 'password', 'done'];
var FOCUS = {phone: 'phone', code: 'code', password: 'password'};
var current = 'choose';
var shownQR = 0;
var failures = 0;
function byId(id) { return document.getElementById(id); }
// The method the user picked ('qr' or 'phone') survives the page load that
// follows a form post.
function getMethod() { try { return sessionStorage.getItem('method'); } catch (e) { return null; } }
function setMethod(m) {
  try {
    if (m) { sessionStorage.setItem('method', m); } else { sessionStorage.removeItem('method'); }
  } catch (e) {}
}
function show(v) {
  if (v === current) { return; }
  current = v;
  VIEWS.forEach(function(x) { byId('view-' + x).hidden = x !== v; });
  var f = FOCUS[v] && document.querySelector('input[name=' + FOCUS[v] + ']');
  if (f) { f.focus(); }
}
function setStatus(text, color) {
  byId('status').textContent = text;
  byId('status').style.color = color;
}
function update(s) {
  failures = 0;
  if (s.error) { setStatus(s.error, '#f66'); } else { setStatus(s.info, '#fc6'); }
  if (s.view === 'choose' && s.qr && s.qr !== shownQR) {
    shownQR = s.qr;
    byId('qrimg').src = 'qr.png?' + s.qr;
  }
  // Until the server is past the method choice, the choice made here stands.
  show(s.view !== 'choose' ? s.view : byId('view-' + getMethod()) ? getMethod() : 'choose');
}
function poll() {
  return fetch('state').then(function(r) {
    if (!r.ok) { throw new Error(r.status); }
    return r.json();
  }).then(update).catch(function() {
    if (++failures >= 3) { setStatus('This login has ended or the connection is lost. See the terminal.', '#f66'); }
  });
}
function loop() {
  poll().then(function() { if (current !== 'done') { setTimeout(loop, 2000); } });
}
function post(path) { return fetch(path, {method: 'POST'}).then(poll, poll); }
byId('btn-qr').onclick = function() { setMethod('qr'); show('qr'); };
byId('btn-phone').onclick = function() { setMethod('phone'); show('phone'); };
byId('btn-scanned').onclick = function() {
  var b = this;
  b.disabled = true;
  post('check').then(function() { setTimeout(function() { b.disabled = false; }, 2000); });
};
document.querySelectorAll('.back').forEach(function(a) {
  a.onclick = function(e) { e.preventDefault(); setMethod(null); post('restart'); };
});
document.querySelectorAll('form').forEach(function(f) {
  f.onsubmit = function() { f.querySelector('button').disabled = true; };
});
loop();
</script>
</body></html>`
