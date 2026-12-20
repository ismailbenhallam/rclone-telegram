package telegram

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fstest/fstests"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testChat = "-100500"

func init() { botRetryDelay = time.Millisecond }

// mockBotAPI is a Bot API server with one chat. Like the real one it
// cannot list messages: only the pinned message can be found.
type mockBotAPI struct {
	t   *testing.T
	srv *httptest.Server
	dir string // set: --local mode, files are only on disk

	mu      sync.Mutex
	nextID  int
	msgs    map[int]*mockBotMsg
	files   map[string][]byte // by file ID
	pinned  int
	calls   map[string]int
	ranges  []string // Range header of every file download
	noRange bool     // ignore Range headers
	// fail, if set, may answer a call itself.
	fail func(method string, w http.ResponseWriter) bool
	// after, if set, runs after a call took effect and may replace the answer.
	after func(method string, w http.ResponseWriter) bool
}

type mockBotMsg struct {
	fileID, caption, name, thread string
}

func newMockBotAPI(t *testing.T) *mockBotAPI {
	s := &mockBotAPI{t: t, nextID: 100, msgs: map[int]*mockBotMsg{}, files: map[string][]byte{}, calls: map[string]int{}}
	s.srv = httptest.NewServer(s)
	t.Cleanup(s.srv.Close)
	return s
}

func botFail(w http.ResponseWriter, code int, desc string, params map[string]any) bool {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": code, "description": desc, "parameters": params})
	return true
}

func (s *mockBotAPI) message(id int) map[string]any {
	m := s.msgs[id]
	return map[string]any{
		"message_id": id, "caption": m.caption,
		"document": map[string]any{"file_id": m.fileID, "file_size": len(s.files[m.fileID]), "file_name": m.name},
	}
}

func (s *mockBotAPI) addFile(data []byte) string {
	id := fmt.Sprintf("file-%d", len(s.files)+1)
	s.files[id] = data
	if s.dir != "" {
		p := filepath.Join(s.dir, testBotToken, "documents", id)
		assert.NoError(s.t, os.MkdirAll(filepath.Dir(p), 0o755))
		assert.NoError(s.t, os.WriteFile(p, data, 0o644))
	}
	return id
}

func (s *mockBotAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p, ok := strings.CutPrefix(r.URL.Path, "/file/bot"+testBotToken+"/documents/"); ok && s.dir == "" {
		s.mu.Lock()
		data, found := s.files[p]
		s.ranges = append(s.ranges, r.Header.Get("Range"))
		if s.noRange {
			r.Header.Del("Range")
		}
		s.mu.Unlock()
		if !found {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
		return
	}
	method, ok := strings.CutPrefix(r.URL.Path, "/bot"+testBotToken+"/")
	if !ok {
		botFail(w, 404, "Not Found", nil)
		return
	}

	// Parameters arrive as JSON or as a form with one file.
	params := map[string]string{}
	var upload []byte
	var uploadName string
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		mr, err := r.MultipartReader()
		if err != nil {
			botFail(w, 400, "Bad Request", nil)
			return
		}
		for {
			p, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			var b []byte
			if err == nil {
				b, err = io.ReadAll(p)
			}
			if err != nil {
				botFail(w, 400, "Bad Request: truncated upload", nil)
				return
			}
			if p.FileName() != "" {
				upload, uploadName = b, p.FileName()
			} else {
				params[p.FormName()] = string(b)
			}
		}
	} else {
		var raw map[string]json.RawMessage
		dec := json.NewDecoder(r.Body)
		if err := dec.Decode(&raw); err != nil {
			botFail(w, 400, "Bad Request", nil)
			return
		}
		for k, v := range raw {
			var str string
			if json.Unmarshal(v, &str) != nil {
				str = string(v)
			}
			params[k] = str
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[method]++
	if s.fail != nil && s.fail(method, w) {
		return
	}
	if c := params["chat_id"]; method != "getFile" && c != testChat {
		botFail(w, 400, "Bad Request: chat not found", nil)
		return
	}
	id, _ := strconv.Atoi(params["message_id"])
	var result any = true
	switch method {
	case "getChat":
		chat := map[string]any{"id": -100500, "type": "supergroup"}
		if s.msgs[s.pinned] != nil {
			chat["pinned_message"] = s.message(s.pinned)
		}
		result = chat
	case "sendDocument":
		fileID := params["document"]
		if uploadName != "" {
			if len(upload) == 0 {
				botFail(w, 400, "Bad Request: file must be non-empty", nil)
				return
			}
			fileID = s.addFile(upload)
		} else if s.files[fileID] == nil {
			botFail(w, 400, "Bad Request: wrong file identifier", nil)
			return
		}
		s.nextID++
		s.msgs[s.nextID] = &mockBotMsg{fileID: fileID, caption: params["caption"], name: uploadName, thread: params["message_thread_id"]}
		result = s.message(s.nextID)
	case "editMessageMedia":
		var media struct{ Type, Media, Caption string }
		if s.msgs[id] == nil || json.Unmarshal([]byte(params["media"]), &media) != nil || media.Media != "attach://document" || upload == nil {
			botFail(w, 400, "Bad Request: message to edit not found", nil)
			return
		}
		s.msgs[id].fileID, s.msgs[id].caption = s.addFile(upload), media.Caption
		result = s.message(id)
	case "pinChatMessage":
		s.pinned = max(s.pinned, id)
	case "deleteMessage":
		if s.msgs[id] == nil {
			botFail(w, 400, "Bad Request: message to delete not found", nil)
			return
		}
		delete(s.msgs, id)
	case "deleteMessages":
		var ids []int
		assert.NoError(s.t, json.Unmarshal([]byte(params["message_ids"]), &ids))
		for _, id := range ids {
			delete(s.msgs, id)
		}
	case "getFile":
		fileID := params["file_id"]
		if s.files[fileID] == nil {
			botFail(w, 400, "Bad Request: invalid file_id", nil)
			return
		}
		p := "documents/" + fileID
		if s.dir != "" {
			p = filepath.Join(s.dir, testBotToken, p)
		}
		result = map[string]any{"file_id": fileID, "file_path": p}
	default:
		botFail(w, 404, "Not Found: method not found", nil)
		return
	}
	if s.after != nil && s.after(method, w) {
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
}

// dataMsgs returns the number of messages other than the index.
func (s *mockBotAPI) dataMsgs() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, m := range s.msgs {
		if !strings.HasPrefix(m.caption, indexTag) {
			n++
		}
	}
	return n
}

func (s *mockBotAPI) set(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn()
}

func (s *mockBotAPI) config() configmap.Simple {
	return configmap.Simple{
		"mode": "bot", "bot_token": obscure.MustObscure(testBotToken), "bot_chat_id": testChat, "bot_api_url": s.srv.URL,
		"chunk_size": "2000Mi", "encoding": "Slash,InvalidUtf8", "refresh_interval": "0",
	}
}

var botRemotes int

// botFs opens the chat as a new process would.
func botFs(t *testing.T, m configmap.Simple) (*Fs, error) {
	t.Helper()
	botRemotes++
	f, err := NewFs(context.Background(), fmt.Sprintf("bot%d", botRemotes), "", m)
	if err != nil {
		return nil, err
	}
	return f.(*Fs), nil
}

func mustBotFs(t *testing.T, m configmap.Simple) *Fs {
	t.Helper()
	f, err := botFs(t, m)
	require.NoError(t, err)
	return f
}

func botPut(f *Fs, name string, data []byte, size int64) (fs.Object, error) {
	info := object.NewStaticObjectInfo(name, time.Unix(1700000000, 123), size, true, nil, nil)
	return f.Put(context.Background(), bytes.NewReader(data), info)
}

func readObj(t *testing.T, o fs.Object, opts ...fs.OpenOption) []byte {
	t.Helper()
	rc, err := o.Open(context.Background(), opts...)
	require.NoError(t, err)
	b, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	return b
}

func testBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.New(rand.NewSource(int64(n))).Read(b)
	return b
}

// Upload, list, download and delete, with a new process for every step.
func TestBotRoundTrip(t *testing.T) {
	for _, mode := range []string{"http", "http without ranges", "local files"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			s := newMockBotAPI(t)
			s.noRange = mode == "http without ranges"
			if mode == "local files" {
				s.dir = t.TempDir()
			}
			m := s.config()
			m["bot_thread_id"] = "42"
			data := testBytes(3*blockSize + 777)

			_, err := botPut(mustBotFs(t, m), "b/dir/file.bin", data, int64(len(data)))
			require.NoError(t, err)
			assert.Equal(t, 1, s.dataMsgs())
			for _, msg := range s.msgs {
				assert.Equal(t, "42", msg.thread)
			}

			f := mustBotFs(t, m)
			entries, err := f.List(ctx, "b/dir")
			require.NoError(t, err)
			require.Len(t, entries, 1)
			o := entries[0].(fs.Object)
			assert.Equal(t, "b/dir/file.bin", o.Remote())
			assert.Equal(t, int64(len(data)), o.Size())
			assert.True(t, o.ModTime(ctx).Equal(time.Unix(1700000000, 123)))
			sum := md5.Sum(data)
			got, err := o.Hash(ctx, hash.MD5)
			require.NoError(t, err)
			assert.Equal(t, hex.EncodeToString(sum[:]), got)

			f = mustBotFs(t, m)
			fo, err := f.NewObject(ctx, "b/dir/file.bin")
			require.NoError(t, err)
			s.set(func() { s.ranges = nil })
			assert.True(t, bytes.Equal(data, readObj(t, fo)))
			if s.dir == "" {
				assert.Equal(t, []string{""}, s.ranges, "a sequential read is one request")
			}
			off := int64(blockSize + 5)
			assert.True(t, bytes.Equal(data[off:off+blockSize+9], readObj(t, fo, &fs.RangeOption{Start: off, End: off + blockSize + 8})))

			f = mustBotFs(t, m)
			fo, err = f.NewObject(ctx, "b/dir/file.bin")
			require.NoError(t, err)
			require.NoError(t, fo.Remove(ctx))
			assert.Equal(t, 0, s.dataMsgs())
			_, err = mustBotFs(t, m).NewObject(ctx, "b/dir/file.bin")
			assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
		})
	}
}

// TestBotIntegration runs rclone's generic backend test suite in bot mode.
func TestBotIntegration(t *testing.T) {
	s := newMockBotAPI(t)
	fstests.Run(t, &fstests.Opt{
		RemoteName: fmt.Sprintf(`:telegram,mode=bot,bot_token=%s,bot_chat_id="%s",bot_api_url="%s":`,
			obscure.MustObscure(testBotToken), testChat, s.srv.URL),
		NilObject:   (*Object)(nil),
		QuickTestOK: true,
	})
	assert.Equal(t, 0, s.dataMsgs(), "no message is left behind")
}

// Copy and replace do not leak messages, and copies are not re-uploaded.
func TestBotCopyReplacePurge(t *testing.T) {
	ctx := context.Background()
	s := newMockBotAPI(t)
	m := s.config()
	f := mustBotFs(t, m)
	o, err := botPut(f, "b/a", []byte("one"), 3)
	require.NoError(t, err)
	files := len(s.files)
	_, err = f.Copy(ctx, o, "c/copy")
	require.NoError(t, err)
	assert.Equal(t, files+2, len(s.files), "only the index was uploaded: for the new bucket and for the copy")
	_, err = botPut(f, "b/a", []byte("two!"), 4)
	require.NoError(t, err)
	_, err = botPut(f, "b/empty", nil, 0)
	require.NoError(t, err)
	assert.Equal(t, 2, s.dataMsgs())

	g := mustBotFs(t, m)
	for name, want := range map[string]string{"b/a": "two!", "c/copy": "one", "b/empty": ""} {
		o, err := g.NewObject(ctx, name)
		require.NoError(t, err)
		assert.Equal(t, want, string(readObj(t, o)))
	}
	require.NoError(t, g.Purge(ctx, "b"))
	assert.Equal(t, []string{"c"}, names(t, mustBotFs(t, m), ""))
	assert.Equal(t, 1, s.dataMsgs())
}

// Changes of concurrent uploads are all saved, in fewer edits than files.
func TestBotConcurrentUploads(t *testing.T) {
	s := newMockBotAPI(t)
	m := s.config()
	f := mustBotFs(t, m)
	require.NoError(t, f.Mkdir(context.Background(), "b"))
	s.set(func() {
		s.after = func(method string, _ http.ResponseWriter) bool {
			if method == "editMessageMedia" {
				time.Sleep(5 * time.Millisecond)
			}
			return false
		}
	})
	const n = 40
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = botPut(f, fmt.Sprintf("b/%02d", i), []byte{byte(i), 1}, 2)
		}()
	}
	wg.Wait()
	require.NoError(t, errors.Join(errs...))
	assert.Len(t, names(t, mustBotFs(t, m), "b"), n)
	t.Logf("%d edits for %d files", s.calls["editMessageMedia"], n)
	assert.Less(t, s.calls["editMessageMedia"], n)
}

// A process picks up what another one saved, also before it writes.
func TestBotTwoProcesses(t *testing.T) {
	ctx := context.Background()
	s := newMockBotAPI(t)
	m := s.config()
	a, b := mustBotFs(t, m), mustBotFs(t, m)
	_, err := botPut(a, "b/a", []byte("a"), 1)
	require.NoError(t, err)
	_, err = botPut(b, "b/b", []byte("b"), 1)
	require.NoError(t, err)
	_, err = botPut(a, "b/c", []byte("c"), 1)
	require.NoError(t, err)
	assert.Equal(t, []string{"b/a", "b/b", "b/c"}, names(t, mustBotFs(t, m), "b"))
	_, err = a.Command(ctx, "rebuild", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"b/a", "b/b", "b/c"}, names(t, a, "b"))
}

func TestBotErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("flood wait", func(t *testing.T) {
		s := newMockBotAPI(t)
		f := mustBotFs(t, s.config())
		failed := map[string]bool{}
		s.set(func() {
			s.fail = func(method string, w http.ResponseWriter) bool {
				if failed[method] {
					return false
				}
				failed[method] = true
				return botFail(w, 429, "Too Many Requests: retry after 1", map[string]any{"retry_after": 1})
			}
		})
		_, err := botPut(f, "b/x", []byte("x"), 1)
		require.NoError(t, err)
		assert.Equal(t, 1, s.dataMsgs(), "the upload is not posted twice")
	})

	t.Run("server errors while saving", func(t *testing.T) {
		s := newMockBotAPI(t)
		m := s.config()
		f := mustBotFs(t, m)
		_, err := botPut(f, "b/x", []byte("x"), 1)
		require.NoError(t, err)
		s.set(func() {
			s.fail = func(method string, w http.ResponseWriter) bool {
				return method == "editMessageMedia" && botFail(w, 500, "Internal Server Error", nil)
			}
		})
		_, err = botPut(f, "b/y", []byte("y"), 1)
		require.Error(t, err)
		assert.Equal(t, 1, s.dataMsgs(), "the upload that was not recorded is deleted")
		s.set(func() { s.fail = nil })
		assert.Equal(t, []string{"b/x"}, names(t, f, "b"))
		_, err = botPut(f, "b/z", []byte("z"), 1)
		require.NoError(t, err)
		assert.Equal(t, []string{"b/x", "b/z"}, names(t, mustBotFs(t, m), "b"))
	})

	t.Run("saved but the answer is lost", func(t *testing.T) {
		s := newMockBotAPI(t)
		m := s.config()
		f := mustBotFs(t, m)
		require.NoError(t, f.Mkdir(ctx, "b"))
		s.set(func() {
			s.after = func(method string, w http.ResponseWriter) bool {
				return method == "editMessageMedia" && botFail(w, 502, "Bad Gateway", nil)
			}
		})
		_, err := botPut(f, "b/x", []byte("x"), 1)
		require.NoError(t, err)
		assert.Equal(t, 1, s.dataMsgs())
		assert.Equal(t, []string{"b/x"}, names(t, mustBotFs(t, m), "b"))
	})

	t.Run("failed deletion is retried by cleanup", func(t *testing.T) {
		s := newMockBotAPI(t)
		m := s.config()
		f := mustBotFs(t, m)
		o, err := botPut(f, "b/x", []byte("x"), 1)
		require.NoError(t, err)
		s.set(func() {
			s.fail = func(method string, w http.ResponseWriter) bool {
				return method == "deleteMessage" && botFail(w, 400, "Bad Request: message can't be deleted", nil)
			}
		})
		assert.ErrorContains(t, o.Remove(ctx), "administrator right")
		assert.Empty(t, names(t, f, "b"))
		s.set(func() { s.fail = nil })
		require.NoError(t, mustBotFs(t, m).CleanUp(ctx))
		assert.Equal(t, 0, s.dataMsgs())
	})

	t.Run("lost pin", func(t *testing.T) {
		s := newMockBotAPI(t)
		m := s.config()
		f := mustBotFs(t, m)
		_, err := botPut(f, "b/x", []byte("x"), 1)
		require.NoError(t, err)
		pin := s.pinned
		s.set(func() { s.pinned = 0 })
		_, err = botFs(t, m)
		assert.ErrorContains(t, err, "no longer pinned")
		_, err = botPut(f, "b/y", []byte("y"), 1)
		assert.ErrorContains(t, err, "no longer pinned")

		s.set(func() {
			s.msgs[9999] = &mockBotMsg{caption: "hello"}
			s.pinned = 9999
		})
		_, err = botFs(t, m)
		assert.ErrorContains(t, err, "not the rclone index")

		s.set(func() { s.pinned = pin })
		assert.Equal(t, []string{"b/x"}, names(t, mustBotFs(t, m), "b"))
	})

	t.Run("bot may not pin", func(t *testing.T) {
		s := newMockBotAPI(t)
		f := mustBotFs(t, s.config())
		s.set(func() {
			s.fail = func(method string, w http.ResponseWriter) bool {
				return method == "pinChatMessage" && botFail(w, 400, "Bad Request: not enough rights to manage pinned messages in the chat", nil)
			}
		})
		_, err := botPut(f, "b/x", []byte("x"), 1)
		assert.ErrorContains(t, err, "administrator")
		assert.Empty(t, s.msgs)
	})
}

func TestBotUploadLimit(t *testing.T) {
	s := newMockBotAPI(t)
	f := mustBotFs(t, s.config())
	_, err := botPut(f, "b/big", nil, botMaxFile+1)
	assert.ErrorIs(t, err, errBotTooLarge)
	assert.Equal(t, 0, s.dataMsgs())

	// A stream fails once it passes the limit.
	lr := &limitedUpload{r: bytes.NewReader(make([]byte, 10)), n: botMaxFile - 5}
	_, err = io.ReadAll(lr)
	assert.ErrorIs(t, err, errBotTooLarge)

	// chunk_size does not split files in bot mode.
	m := s.config()
	m["chunk_size"] = "1Ki"
	data := testBytes(5000)
	for _, size := range []int64{5000, -1} {
		o, err := botPut(mustBotFs(t, m), "b/whole", data, size)
		require.NoError(t, err)
		assert.Equal(t, 1, s.dataMsgs())
		assert.True(t, bytes.Equal(data, readObj(t, o)))
	}
	for _, msg := range s.msgs {
		assert.NotContains(t, msg.name, ".part")
	}
}

// No error may contain the token, whatever layer it comes from.
func TestBotTokenNotInErrors(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "TEST-token")
	}
	s := newMockBotAPI(t)
	m := s.config()
	o, err := botPut(mustBotFs(t, m), "b/x", []byte("x"), 1)
	require.NoError(t, err)

	s.set(func() {
		s.fail = func(method string, w http.ResponseWriter) bool {
			return botFail(w, 400, "Bad Request: /srv/"+testBotToken+"/documents", nil)
		}
	})
	_, err = o.Open(ctx)
	require.NoError(t, err)
	_, err = botFs(t, m)
	check(err)
	s.set(func() {
		s.fail = func(method string, w http.ResponseWriter) bool {
			w.Header().Set("Location", "http://127.0.0.1:1/bot"+testBotToken)
			w.WriteHeader(http.StatusFound)
			return true
		}
	})
	_, err = botFs(t, m)
	check(err)
	s.set(func() { s.fail = nil })

	// A local-mode path that rclone cannot read.
	s.dir = t.TempDir()
	_, err = botFs(t, m)
	check(err)
	assert.ErrorContains(t, err, "--local")

	s.srv.Close()
	_, err = botFs(t, m)
	check(err)
}

func TestBotPublicHints(t *testing.T) {
	s := newMockBotAPI(t)
	m := s.config()
	f := mustBotFs(t, m)
	o, err := botPut(f, "b/x", []byte("x"), 1)
	require.NoError(t, err)
	f.r.acct.(*botAccount).cfg.public = true
	s.set(func() {
		s.fail = func(method string, w http.ResponseWriter) bool {
			return method == "getFile" && botFail(w, 400, "Bad Request: file is too big", nil)
		}
	})
	rc, err := o.Open(context.Background())
	require.NoError(t, err)
	_, err = io.ReadAll(rc)
	assert.ErrorContains(t, err, "up to 20 MB")
}
