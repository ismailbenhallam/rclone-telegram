package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/fshttp"
)

// Limits of the Bot API.
const (
	// botMaxFile is the largest file a bot can upload, through its own
	// server.
	botMaxFile = int64(maxChunk)
	// botPublicUpload and botPublicDownload apply to api.telegram.org.
	botPublicUpload   = 50 << 20
	botPublicDownload = 20 << 20
)

// botRetries is how often a Bot API call is repeated.
const botRetries = 5

// botRetryDelay is the first delay between retries. Tests shorten it.
var botRetryDelay = time.Second

// botAPI is a minimal Bot API client. Request URLs contain the bot token,
// so every error leaving it goes through redact.
type botAPI struct {
	cfg *botConfig
	hc  *http.Client

	mu        sync.Mutex
	notBefore time.Time // flood wait: no call may start earlier
}

func newBotAPI(ctx context.Context, cfg *botConfig) *botAPI {
	ctx, ci := fs.AddConfig(ctx)
	ci.Dump = 0 // --dump would log the token as part of the URL
	if !cfg.public {
		// A local server answers only after it has passed the whole file
		// on to or from Telegram, which can take longer than --timeout.
		ci.Timeout = 0
	}
	hc := fshttp.NewClientCustom(ctx, func(t *http.Transport) {
		t.DisableCompression = true // files are read by byte range
	})
	// A redirect would send the token to another host as the referrer.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &botAPI{cfg: cfg, hc: hc}
}

// redactedError hides the bot token in the text of an error.
type redactedError struct {
	err   error
	token string
}

func (e *redactedError) Error() string {
	s := strings.ReplaceAll(e.err.Error(), e.token, "<token>")
	s = strings.ReplaceAll(s, url.PathEscape(e.token), "<token>")
	// The server names directories like this on Windows.
	return strings.ReplaceAll(s, strings.ReplaceAll(e.token, ":", "~"), "<token>")
}

func (e *redactedError) Unwrap() error { return e.err }

func (a *botAPI) redact(err error) error {
	if err == nil {
		return nil
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err // drops the URL
	}
	return &redactedError{err: err, token: a.cfg.token}
}

// botError is an error answered by the Bot API server.
type botError struct {
	Code       int
	Desc       string
	RetryAfter time.Duration
	MigratedTo int64
}

func (e *botError) Error() string {
	s := fmt.Sprintf("%s (%d)", e.Desc, e.Code)
	if e.MigratedTo != 0 {
		s += fmt.Sprintf(": set bot_chat_id to %d", e.MigratedTo)
	}
	return s
}

// isBotError reports whether the server answered with a description that
// contains text.
func isBotError(err error, text string) bool {
	var be *botError
	return errors.As(err, &be) && strings.Contains(strings.ToLower(be.Desc), text)
}

// botBody creates a request body, once per attempt. size is -1 if unknown.
type botBody func() (r io.Reader, size int64, contentType string)

// waitFlood waits until a flood wait is over.
func (a *botAPI) waitFlood(ctx context.Context) error {
	for {
		a.mu.Lock()
		d := time.Until(a.notBefore)
		a.mu.Unlock()
		if d <= 0 {
			return ctx.Err()
		}
		if err := sleep(ctx, d); err != nil {
			return err
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// once makes one call and decodes the result into out.
func (a *botAPI) once(ctx context.Context, method string, body botBody, out any) error {
	if err := a.waitFlood(ctx); err != nil {
		return err
	}
	r, size, contentType := body()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.url+"/bot"+a.cfg.token+"/"+method, r)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", contentType)
	res, err := a.hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return err
	}
	var ans struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfter int   `json:"retry_after"`
			MigratedTo int64 `json:"migrate_to_chat_id"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal(data, &ans); err != nil || (!ans.OK && ans.ErrorCode == 0) {
		// Not from the Bot API server, e.g. a proxy's error page.
		return &botError{Code: res.StatusCode, Desc: "unexpected answer: " + http.StatusText(res.StatusCode)}
	}
	if !ans.OK {
		be := &botError{Code: ans.ErrorCode, Desc: ans.Description, MigratedTo: ans.Parameters.MigratedTo,
			RetryAfter: time.Duration(ans.Parameters.RetryAfter) * time.Second}
		if be.Code == http.StatusTooManyRequests {
			a.mu.Lock()
			if t := time.Now().Add(be.RetryAfter); t.After(a.notBefore) {
				a.notBefore = t
			}
			a.mu.Unlock()
		}
		return be
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(ans.Result, out)
}

// do calls a method, waiting out flood limits. Server and network errors
// are only retried if repeating the call is harmless.
func (a *botAPI) do(ctx context.Context, method string, body botBody, out any, idempotent bool) error {
	delay := botRetryDelay
	for attempt := 0; ; attempt++ {
		err := a.once(ctx, method, body, out)
		if err == nil {
			return nil
		}
		err = fmt.Errorf("telegram: bot API %s: %w", method, a.redact(err))
		if ctx.Err() != nil || attempt >= botRetries {
			return err
		}
		var be *botError
		answered := errors.As(err, &be)
		switch {
		case answered && be.Code == http.StatusTooManyRequests:
			fs.Debugf(nil, "%v, retrying in %v", err, be.RetryAfter)
			continue // once waits
		case idempotent && (answered && be.Code >= 500 || !answered && fserrors.ShouldRetry(err)):
		default:
			return err
		}
		fs.Debugf(nil, "%v, retrying in %v", err, delay)
		if sleep(ctx, delay) != nil {
			return err
		}
		delay *= 2
	}
}

// call calls a method with JSON parameters.
func (a *botAPI) call(ctx context.Context, method string, params map[string]any, out any, idempotent bool) error {
	b, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return a.do(ctx, method, func() (io.Reader, int64, string) {
		return bytes.NewReader(b), int64(len(b)), "application/json"
	}, out, idempotent)
}

// multipartBody streams r as form field "document" after the other
// fields. size is -1 if unknown.
func multipartBody(fields map[string]string, name string, r io.Reader, size int64) (io.Reader, int64, string) {
	var head bytes.Buffer
	mw := multipart.NewWriter(&head)
	for k, v := range fields {
		_ = mw.WriteField(k, v) // writing to a buffer cannot fail
	}
	_, _ = mw.CreateFormFile("document", name)
	tail := "\r\n--" + mw.Boundary() + "--\r\n"
	if size >= 0 {
		size += int64(head.Len() + len(tail))
	}
	return io.MultiReader(&head, r, strings.NewReader(tail)), size, mw.FormDataContentType()
}

// botDoc is a document as the Bot API identifies it. File IDs only work
// for the bot that received them.
type botDoc struct {
	FileID string `json:"file_id"`
	Size   int64  `json:"file_size"`
}

// botMessage is the part of a Bot API message the backend needs.
type botMessage struct {
	ID      int    `json:"message_id"`
	Caption string `json:"caption"`
	// Telegram may file a document under another type, e.g. a GIF.
	Document  *botDoc `json:"document"`
	Animation *botDoc `json:"animation"`
	Audio     *botDoc `json:"audio"`
	Video     *botDoc `json:"video"`
	Voice     *botDoc `json:"voice"`
	Sticker   *botDoc `json:"sticker"`
}

func (m *botMessage) doc() *botDoc {
	for _, d := range []*botDoc{m.Document, m.Animation, m.Audio, m.Video, m.Voice, m.Sticker} {
		if d != nil && d.FileID != "" {
			return d
		}
	}
	return nil
}

// botFile reads a stored file. It keeps the download open between blocks,
// so a sequential read is a single request.
type botFile struct {
	api *botAPI
	doc botDoc

	mu   sync.Mutex
	path string // from getFile
	src  io.ReadCloser
	pos  int64 // position of src
}

// Close ends the open download. The file can still be read afterwards.
func (f *botFile) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closeLocked()
	return nil
}

func (f *botFile) closeLocked() {
	if f.src != nil {
		_ = f.src.Close()
		f.src = nil
	}
}

// readBlock reads up to blockSize bytes at offset.
func (f *botFile) readBlock(ctx context.Context, offset int64) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delay := botRetryDelay
	for attempt := 0; ; attempt++ {
		b, err := f.tryReadLocked(ctx, offset)
		if err == nil {
			return b, nil
		}
		f.closeLocked()
		f.path = "" // it expires
		err = fmt.Errorf("telegram: download: %w", f.api.redact(err))
		var be *botError
		if ctx.Err() != nil || attempt >= botRetries || errors.As(err, &be) || fserrors.IsNoRetryError(err) {
			return nil, err
		}
		fs.Debugf(nil, "%v, retrying in %v", err, delay)
		if sleep(ctx, delay) != nil {
			return nil, err
		}
		delay *= 2
	}
}

func (f *botFile) tryReadLocked(ctx context.Context, offset int64) ([]byte, error) {
	if f.src == nil || f.pos != offset {
		f.closeLocked()
		src, err := f.open(ctx, offset)
		if err != nil {
			return nil, err
		}
		f.src, f.pos = src, offset
	}
	b := make([]byte, max(0, min(blockSize, f.doc.Size-offset)))
	n, err := io.ReadFull(f.src, b)
	f.pos += int64(n)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// open starts reading at offset.
func (f *botFile) open(ctx context.Context, offset int64) (io.ReadCloser, error) {
	a := f.api
	if f.path == "" {
		var res struct {
			Path string `json:"file_path"`
		}
		err := a.call(ctx, "getFile", map[string]any{"file_id": f.doc.FileID}, &res, true)
		if a.cfg.public && isBotError(err, "file is too big") {
			return nil, fmt.Errorf("%w: api.telegram.org only serves files of up to 20 MB, set bot_api_url to a local server", err)
		}
		if err != nil {
			return nil, err
		}
		if res.Path == "" {
			return nil, errors.New("getFile returned no file_path")
		}
		f.path = res.Path
	}

	// A server in --local mode returns an absolute path on its own disk
	// and does not serve files over HTTP.
	remote := f.path
	if !a.cfg.public && (filepath.IsAbs(remote) || strings.HasPrefix(remote, "/")) {
		if file, err := os.Open(remote); err == nil {
			if _, err := file.Seek(offset, io.SeekStart); err != nil {
				_ = file.Close()
				return nil, err
			}
			return file, nil
		}
		// The server runs elsewhere, e.g. in a container. Its files may
		// be published under the same URLs as on api.telegram.org.
		_, rest, ok := strings.Cut(remote, a.cfg.token+"/")
		if !ok {
			return nil, fserrors.NoRetryError(errors.New("cannot open the file_path returned by the Bot API server: rclone must be able to read the server's files"))
		}
		remote = rest
	}
	u := a.cfg.url + "/file/bot" + a.cfg.token + "/" + (&url.URL{Path: strings.TrimLeft(remote, "/")}).EscapedPath()
	if err := a.waitFlood(ctx); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if offset > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(offset, 10)+"-")
	}
	res, err := a.hc.Do(req)
	if err != nil {
		return nil, err
	}
	switch {
	case offset > 0 && res.StatusCode == http.StatusPartialContent:
		return res.Body, nil
	case res.StatusCode == http.StatusOK:
		// The whole file: skip to offset.
		if _, err := io.CopyN(io.Discard, res.Body, offset); err != nil {
			_ = res.Body.Close()
			return nil, err
		}
		return res.Body, nil
	}
	_ = res.Body.Close()
	err = fmt.Errorf("server answered %s", res.Status)
	if !a.cfg.public && res.StatusCode == http.StatusNotFound {
		err = fserrors.NoRetryError(fmt.Errorf("%w: a local Bot API server does not serve files itself. Start it with --local and give rclone read access to its files", err))
	}
	return nil, err
}
