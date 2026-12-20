package telegram

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/fserrors"
)

// Bot mode keeps everything in one chat. A bot can neither read a chat's
// history nor search it, so the log that account mode leaves in its
// channels would be unreadable. The only message a bot can find again is
// the pinned one (getChat returns it), so the registry is a single pinned
// document: the bucket list, the index of every bucket, and the message ID
// and file ID of every stored file. Each change edits that document in
// place before the operation returns. Changes made at the same time share
// one edit.
//
// The Bot API has no compare-and-swap, so only one process may write to a
// chat at a time. Any number may read.

// botIndexName is the file name of the registry document.
const botIndexName = "rclone-index.json.gz"

// botBuffered is the largest upload kept in memory, so that it can be sent
// again after a flood wait.
const botBuffered = 8 << 20

// botCleanupTimeout bounds deletions that must outlive a cancelled call.
const botCleanupTimeout = time.Minute

// errBotUnsure means it is not known whether a change was saved.
var errBotUnsure = errors.New("the change may have been saved")

// botState is the content of the registry document.
type botState struct {
	Version int                  `json:"v"`
	Rev     int64                `json:"rev"`             // saves so far
	Ops     []rawMsg             `json:"ops"`             // bucket registry log
	Buckets map[int64]*botBucket `json:"buckets"`         // by channelRef ID
	Trash   []int                `json:"trash,omitempty"` // messages still to delete
}

// botBucket is one bucket. The parts in its index are message IDs.
type botBucket struct {
	Index *index         `json:"index"`
	Docs  map[int]botDoc `json:"docs"` // by message ID
}

func newBotState() *botState {
	return &botState{Version: 1, Buckets: map[int64]*botBucket{}}
}

func (st *botState) encode() ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if err := json.NewEncoder(zw).Encode(st); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decodeBotState(data []byte) (*botState, error) {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	st := newBotState()
	st.Version = 0
	if err := json.NewDecoder(zr).Decode(st); err != nil {
		return nil, err
	}
	if st.Version != 1 {
		return nil, fmt.Errorf("unsupported version %d", st.Version)
	}
	for id, b := range st.Buckets {
		if b == nil || b.Index == nil {
			return nil, fmt.Errorf("bucket %d has no index", id)
		}
		b.Index.init()
		if b.Docs == nil {
			b.Docs = map[int]botDoc{}
		}
	}
	return st, nil
}

func (st *botState) bucket(id int64) (*botBucket, error) {
	if b := st.Buckets[id]; b != nil {
		return b, nil
	}
	return nil, errNoBucket
}

// prune moves documents no file refers to, because they were deleted or
// replaced, to the trash.
func (st *botState) prune() {
	for _, b := range st.Buckets {
		used := make(map[int]bool, len(b.Docs))
		for _, e := range b.Index.Files {
			for _, id := range e.Parts {
				used[id] = true
			}
		}
		for id := range b.Docs {
			if !used[id] {
				delete(b.Docs, id)
				st.Trash = append(st.Trash, id)
			}
		}
	}
}

// botChange is a change waiting to be saved.
type botChange struct {
	apply func(st *botState) error // must not change st if it fails
	err   error
	done  bool
}

// botAccount implements account with a bot and one chat.
type botAccount struct {
	api *botAPI
	cfg *botConfig
	m   configmap.Mapper

	queueMu sync.Mutex
	queue   []*botChange

	mu      sync.Mutex // protects the fields below and serialises saves
	st      *botState  // nil: must be read again
	caption string     // caption of the registry message st came from
	indexID int        // registry message, 0 if there is none yet

	unfiledMu sync.Mutex
	unfiled   map[int]botDoc // copies that have no path yet
}

// newBotAccount checks that the bot can use the chat and loads the
// registry.
func newBotAccount(ctx context.Context, opt *Options, m configmap.Mapper) (account, error) {
	cfg, err := parseBotConfig(opt)
	if err != nil {
		return nil, err
	}
	a := &botAccount{api: newBotAPI(ctx, cfg), cfg: cfg, m: m, unfiled: map[int]botDoc{}}
	if cfg.public {
		fs.Logf(nil, "telegram: bots on api.telegram.org can upload files of up to 50 MB and download files of up to 20 MB. "+
			"Set bot_api_url to a local telegram-bot-api server to raise both to 2 GB")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.refreshLocked(ctx); err != nil {
		return nil, err
	}
	return a, nil
}

// pinned returns the chat's newest pinned message, or nil.
func (a *botAccount) pinned(ctx context.Context) (*botMessage, error) {
	var chat struct {
		Pinned *botMessage `json:"pinned_message"`
	}
	err := a.api.call(ctx, "getChat", map[string]any{"chat_id": a.cfg.chat}, &chat, true)
	return chat.Pinned, err
}

// The registry message ID is also kept in the config, next to the index
// hints of account mode. It only serves to notice that the pin was lost:
// starting over with an empty registry would hide every stored file.

func (a *botAccount) knownIndex() int {
	h := map[string]int{}
	if v, ok := a.m.Get("index_msg_ids"); ok && v != "" {
		_ = json.Unmarshal([]byte(v), &h)
	}
	return h["bot:"+a.cfg.chat]
}

func (a *botAccount) rememberIndex(id int) {
	if a.knownIndex() == id {
		return
	}
	h := map[string]int{}
	if v, ok := a.m.Get("index_msg_ids"); ok && v != "" {
		_ = json.Unmarshal([]byte(v), &h)
	}
	h["bot:"+a.cfg.chat] = id
	b, _ := json.Marshal(h)
	a.m.Set("index_msg_ids", string(b))
}

// refreshLocked makes st current. It costs one small request unless
// another process changed the registry.
func (a *botAccount) refreshLocked(ctx context.Context) error {
	p, err := a.pinned(ctx)
	if err != nil {
		return err
	}
	if p == nil {
		if id := max(a.indexID, a.knownIndex()); id != 0 {
			a.st = nil
			return fmt.Errorf("telegram: the index (message %d) is no longer pinned in the chat: pin it again. "+
				"If it was deleted on purpose, remove index_msg_ids from the remote's config to start over", id)
		}
		if a.st == nil {
			a.st = newBotState()
		}
		return nil
	}
	if p.doc() == nil || !strings.HasPrefix(p.Caption, indexTag) {
		a.st = nil
		return fmt.Errorf("telegram: the newest pinned message of the chat (message %d) is not the rclone index: "+
			"unpin it, so that the index is found", p.ID)
	}
	if a.st != nil && p.ID == a.indexID && p.Caption == a.caption {
		return nil
	}
	f := &botFile{api: a.api, doc: *p.doc()}
	defer func() { _ = f.Close() }()
	var buf bytes.Buffer
	for off := int64(0); off < f.doc.Size; off += blockSize {
		b, err := f.readBlock(ctx, off)
		if err != nil {
			return fmt.Errorf("telegram: read index (message %d): %w", p.ID, err)
		}
		buf.Write(b)
	}
	st, err := decodeBotState(buf.Bytes())
	if err != nil {
		return fmt.Errorf("telegram: read index (message %d): %w", p.ID, err)
	}
	a.st, a.indexID, a.caption = st, p.ID, p.Caption
	a.rememberIndex(p.ID)
	return nil
}

// view runs fn with the registry, reading it first if needed.
func (a *botAccount) view(ctx context.Context, refresh bool, fn func(st *botState) error) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if refresh || a.st == nil {
		if err := a.refreshLocked(ctx); err != nil {
			return err
		}
	}
	return fn(a.st)
}

// commit applies a change to the registry and returns once it is saved.
// Whoever gets the lock first saves the changes of everyone waiting.
func (a *botAccount) commit(ctx context.Context, apply func(st *botState) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c := &botChange{apply: apply}
	a.queueMu.Lock()
	a.queue = append(a.queue, c)
	a.queueMu.Unlock()

	a.mu.Lock()
	defer a.mu.Unlock()
	if c.done {
		return c.err
	}
	a.queueMu.Lock()
	batch := a.queue
	a.queue = nil
	a.queueMu.Unlock()
	// The batch holds changes of other callers: do not cancel theirs.
	err := a.saveLocked(context.WithoutCancel(ctx), batch)
	for _, b := range batch {
		b.done = true
		if b.err == nil {
			b.err = err
		}
	}
	return c.err
}

func (a *botAccount) saveLocked(ctx context.Context, batch []*botChange) error {
	if err := a.refreshLocked(ctx); err != nil {
		return err
	}
	changed := false
	for _, c := range batch {
		c.err = c.apply(a.st)
		changed = changed || c.err == nil
	}
	if !changed {
		return nil
	}
	a.st.prune()
	a.st.Rev++
	err := a.writeLocked(ctx)
	if err != nil {
		a.st = nil // has changes that were not saved
	}
	return err
}

// writeLocked uploads the registry.
func (a *botAccount) writeLocked(ctx context.Context) error {
	data, err := a.st.encode()
	if err != nil {
		return err
	}
	if a.cfg.public && len(data) > botPublicDownload {
		return fserrors.NoRetryError(errors.New("telegram: the index has outgrown the 20 MB a bot can download from api.telegram.org: " +
			"set bot_api_url to a local server, or use another chat for new files"))
	}
	// The random part tells apart equal revisions of two processes.
	caption := fmt.Sprintf("%s {\"v\":1,\"rev\":%d,\"id\":%q}", indexTag, a.st.Rev, randomHex())
	if a.indexID == 0 {
		return a.createIndexLocked(ctx, data, caption)
	}
	media, err := json.Marshal(map[string]any{
		"type": "document", "media": "attach://document", "caption": caption, "disable_content_type_detection": true,
	})
	if err != nil {
		return err
	}
	fields := map[string]string{
		"chat_id": a.cfg.chat, "message_id": strconv.Itoa(a.indexID), "media": string(media),
	}
	err = a.api.do(ctx, "editMessageMedia", func() (io.Reader, int64, string) {
		return multipartBody(fields, botIndexName, bytes.NewReader(data), int64(len(data)))
	}, nil, true)
	if err != nil {
		// The edit may have arrived although its answer did not.
		p, perr := a.pinned(ctx)
		if perr != nil {
			return fmt.Errorf("%w (%w)", err, errBotUnsure)
		}
		if p == nil || p.Caption != caption {
			return err
		}
	}
	a.caption = caption
	return nil
}

// createIndexLocked posts and pins the first registry document.
func (a *botAccount) createIndexLocked(ctx context.Context, data []byte, caption string) error {
	msg, err := a.sendDocument(ctx, botIndexName, bytes.NewReader(data), int64(len(data)), caption)
	if err != nil {
		return err
	}
	err = a.api.call(ctx, "pinChatMessage", map[string]any{
		"chat_id": a.cfg.chat, "message_id": msg.ID, "disable_notification": true,
	}, nil, true)
	if err != nil {
		err = fmt.Errorf("%w: the bot must be an administrator that can pin messages (in a channel: edit messages)", err)
	} else {
		var p *botMessage
		if p, err = a.pinned(ctx); err == nil && (p == nil || p.ID != msg.ID) {
			err = errors.New("telegram: the index was pinned but the chat does not show it as its newest pinned message")
		}
	}
	if err != nil {
		if derr := a.deleteIDs(ctx, []int{msg.ID}); derr != nil {
			fs.Debugf(nil, "telegram: delete unused index: %v", derr)
		}
		return err
	}
	a.indexID, a.caption = msg.ID, caption
	a.rememberIndex(msg.ID)
	fs.Logf(nil, "telegram: created the index (message %d) and pinned it. Keep it pinned", msg.ID)
	return nil
}

// sendDocument uploads r (size -1 if unknown) to the chat. Only small
// uploads are repeated after a flood wait: r cannot be read again.
func (a *botAccount) sendDocument(ctx context.Context, name string, r io.Reader, size int64, caption string) (*botMessage, error) {
	fields := map[string]string{
		"chat_id":                        a.cfg.chat,
		"disable_notification":           "true",
		"disable_content_type_detection": "true",
	}
	if caption != "" {
		fields["caption"] = caption
	}
	if a.cfg.thread != 0 {
		fields["message_thread_id"] = strconv.FormatInt(a.cfg.thread, 10)
	}
	var msg botMessage
	var err error
	if size >= 0 && size <= botBuffered {
		data, rerr := io.ReadAll(io.LimitReader(r, size))
		if rerr == nil && int64(len(data)) != size {
			rerr = io.ErrUnexpectedEOF
		}
		if rerr != nil {
			return nil, rerr
		}
		err = a.api.do(ctx, "sendDocument", func() (io.Reader, int64, string) {
			return multipartBody(fields, name, bytes.NewReader(data), size)
		}, &msg, false)
	} else if err = a.api.once(ctx, "sendDocument", func() (io.Reader, int64, string) {
		return multipartBody(fields, name, r, size)
	}, &msg); err != nil {
		err = fmt.Errorf("telegram: bot API sendDocument: %w", a.api.redact(err))
	}
	if err != nil {
		var be *botError
		retry := errors.As(err, &be) && (be.Code == 429 || be.Code >= 500)
		if retry {
			err = fserrors.RetryError(err) // lets rclone start the file again
		}
		return nil, err
	}
	if msg.ID == 0 || msg.doc() == nil {
		return nil, errors.New("telegram: bot API sendDocument: no document in the answer")
	}
	return &msg, nil
}

// deleteIDs deletes messages of the chat. Missing messages are ignored.
func (a *botAccount) deleteIDs(ctx context.Context, ids []int) error {
	for len(ids) > 0 {
		n := min(len(ids), 100)
		params := map[string]any{"chat_id": a.cfg.chat}
		method := "deleteMessages"
		if n == 1 {
			method, params["message_id"] = "deleteMessage", ids[0]
		} else {
			params["message_ids"] = ids[:n]
		}
		err := a.api.call(ctx, method, params, nil, true)
		if isBotError(err, "message can't be deleted") {
			return fmt.Errorf("%w: the bot needs the administrator right to delete messages once they are 48 hours old", err)
		}
		if err != nil && !isBotError(err, "message to delete not found") {
			return err
		}
		ids = ids[n:]
	}
	return nil
}

// drop deletes messages and takes them off the trash. That is saved with
// the next change.
func (a *botAccount) drop(ctx context.Context, ids []int) error {
	gone := map[int]bool{}
	var del []int
	for _, id := range ids {
		if id != 0 && !gone[id] { // 0: an empty file, which has no message
			gone[id] = true
			del = append(del, id)
		}
	}
	if err := a.deleteIDs(ctx, del); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.st != nil {
		a.st.Trash = without(a.st.Trash, gone)
	}
	return nil
}

func without(ids []int, gone map[int]bool) []int {
	var out []int
	for _, id := range ids {
		if !gone[id] {
			out = append(out, id)
		}
	}
	return out
}

func (a *botAccount) registry() store { return &botRegistry{a: a} }

func (a *botAccount) channel(ref channelRef) store { return &botStore{a: a, id: ref.ID} }

// createChannel only picks an ID: the bucket starts to exist when it is
// recorded in the registry.
func (a *botAccount) createChannel(context.Context, string) (channelRef, error) {
	for {
		if id := randomID() >> 1; id > 0 {
			return channelRef{ID: id}, nil
		}
	}
}

func (a *botAccount) setTitle(context.Context, channelRef, string) error { return nil }

// deleteChannel deletes a bucket's index and messages.
func (a *botAccount) deleteChannel(ctx context.Context, ref channelRef) error {
	var ids []int
	err := a.commit(ctx, func(st *botState) error {
		ids = nil
		b, err := st.bucket(ref.ID)
		if err != nil {
			return err
		}
		for id := range b.Docs {
			ids = append(ids, id)
		}
		st.Trash = append(st.Trash, ids...)
		delete(st.Buckets, ref.ID)
		return nil
	})
	if errors.Is(err, errNoBucket) {
		return nil
	}
	if err != nil {
		return err
	}
	return a.drop(ctx, ids)
}

func (a *botAccount) close() error { return nil }

// errBotUnsupported is returned by store methods that bot mode never needs.
var errBotUnsupported = errors.New("telegram: not supported in bot mode")

// botRegistry implements the part of store used for the bucket list.
type botRegistry struct {
	store // nil: the other methods are never called
	a     *botAccount
}

func (r *botRegistry) sendText(ctx context.Context, text string) (int, error) {
	op, ok := parseBucketOp(text)
	if !ok {
		return 0, errBotUnsupported
	}
	id := 0
	err := r.a.commit(ctx, func(st *botState) error {
		id = 1
		if n := len(st.Ops); n > 0 {
			id = st.Ops[n-1].ID + 1
		}
		st.Ops = append(st.Ops, rawMsg{ID: id, Text: text, Date: time.Now()})
		if op.Op == opBucketAdd {
			st.Buckets[op.ID] = &botBucket{Index: newIndex(), Docs: map[int]botDoc{}}
		}
		return nil
	})
	return id, err
}

func (r *botRegistry) history(ctx context.Context, minID int) (out []rawMsg, err error) {
	err = r.a.view(ctx, true, func(st *botState) error {
		for _, op := range st.Ops {
			if op.ID > minID {
				out = append(out, op)
			}
		}
		return nil
	})
	return out, err
}

// botStore implements store and indexStore for one bucket.
type botStore struct {
	a  *botAccount
	id int64
}

// botUpload is an uploaded document that is not in the index yet.
type botUpload struct {
	id  int
	doc botDoc
}

// limitedUpload counts bytes and fails beyond the upload limit, which
// aborts the request before the message is posted.
type limitedUpload struct {
	r io.Reader
	n int64
}

func (l *limitedUpload) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	l.n += int64(n)
	if l.n > botMaxFile {
		return 0, errBotTooLarge
	}
	return n, err
}

var errBotTooLarge = fserrors.NoRetryError(errors.New("telegram: file is larger than the 2 GB (2000 MiB) a bot can upload: " +
	"put a chunker remote in front of this one"))

// upload posts the document. Posting and uploading are one step in the
// Bot API, so sendFile only adds it to the index.
func (s *botStore) upload(ctx context.Context, name string, r io.Reader, size int64) (any, error) {
	if size > botMaxFile {
		return nil, errBotTooLarge
	}
	lr := &limitedUpload{r: r}
	msg, err := s.a.sendDocument(ctx, name, lr, size, "")
	if err != nil {
		if errors.Is(err, errBotTooLarge) {
			return nil, errBotTooLarge
		}
		if s.a.cfg.public && max(size, lr.n) > botPublicUpload {
			err = fserrors.NoRetryError(fmt.Errorf("%w: api.telegram.org accepts files of up to 50 MB, set bot_api_url to a local server", err))
		}
		return nil, err
	}
	up := &botUpload{id: msg.ID, doc: botDoc{FileID: msg.doc().FileID, Size: lr.n}}
	if got := msg.doc().Size; got != 0 && got != lr.n {
		s.discard(ctx, up.id)
		return nil, fmt.Errorf("telegram: Telegram stored %d of %d bytes", got, lr.n)
	}
	if s.a.cfg.public && lr.n > botPublicDownload {
		fs.Logf(nil, "telegram: %q is larger than 20 MB: it is stored, but only a local Bot API server can download it again", name)
	}
	return up, nil
}

// discard deletes a message that did not make it into the index.
func (s *botStore) discard(ctx context.Context, id int) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), botCleanupTimeout)
	defer cancel()
	if err := s.a.deleteIDs(ctx, []int{id}); err != nil {
		fs.Debugf(nil, "telegram: delete unused message %d: %v", id, err)
	}
}

// file records document id and the change described by caption.
func (s *botStore) file(ctx context.Context, id int, doc botDoc, caption string) error {
	m, ok := parseMeta(caption)
	if !ok || m.Op != "" || !m.Last || m.Part != 0 {
		return errBotUnsupported
	}
	return s.a.commit(ctx, func(st *botState) error {
		b, err := st.bucket(s.id)
		if err != nil {
			return err
		}
		b.Docs[id] = doc
		b.Index.apply(id, m)
		return nil
	})
}

func (s *botStore) sendFile(ctx context.Context, _ string, file any, caption string) (int, error) {
	up, ok := file.(*botUpload)
	if !ok {
		return 0, fmt.Errorf("telegram: bad upload handle %T", file)
	}
	if err := s.file(ctx, up.id, up.doc, caption); err != nil {
		if !errors.Is(err, errBotUnsure) {
			s.discard(ctx, up.id)
		}
		return 0, err
	}
	return up.id, nil
}

// sendText records a change or an empty file. Nothing is posted.
func (s *botStore) sendText(ctx context.Context, text string) (int, error) {
	m, ok := parseMeta(text)
	if !ok {
		return 0, errBotUnsupported
	}
	return 0, s.a.commit(ctx, func(st *botState) error {
		b, err := st.bucket(s.id)
		if err != nil {
			return err
		}
		b.Index.apply(0, m)
		return nil
	})
}

func (s *botStore) deleteMessages(ctx context.Context, ids []int) error { return s.a.drop(ctx, ids) }

// forward posts the documents again by file ID, without re-uploading.
// They enter the index when editCaption gives them a path.
func (s *botStore) forward(ctx context.Context, src store, ids []int) (out []int, err error) {
	from, ok := src.(*botStore)
	if !ok || from.a != s.a {
		return nil, fmt.Errorf("telegram: cannot forward from %T", src)
	}
	docs, err := from.docs(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, doc := range docs {
		params := map[string]any{"chat_id": s.a.cfg.chat, "document": doc.FileID, "disable_notification": true}
		if s.a.cfg.thread != 0 {
			params["message_thread_id"] = s.a.cfg.thread
		}
		var msg botMessage
		err := s.a.api.call(ctx, "sendDocument", params, &msg, false)
		if err == nil && (msg.ID == 0 || msg.doc() == nil) {
			err = errors.New("telegram: bot API sendDocument: no document in the answer")
		}
		if err != nil {
			for _, id := range out {
				s.discard(ctx, id)
			}
			return nil, err
		}
		s.a.unfiledMu.Lock()
		s.a.unfiled[msg.ID] = botDoc{FileID: msg.doc().FileID, Size: doc.Size}
		s.a.unfiledMu.Unlock()
		out = append(out, msg.ID)
	}
	return out, nil
}

func (s *botStore) editCaption(ctx context.Context, id int, caption string) error {
	s.a.unfiledMu.Lock()
	doc, ok := s.a.unfiled[id]
	delete(s.a.unfiled, id)
	s.a.unfiledMu.Unlock()
	if !ok {
		return errBotUnsupported
	}
	return s.file(ctx, id, doc, caption)
}

// docs looks up stored documents, checking for changes by other processes
// if one is not known.
func (s *botStore) docs(ctx context.Context, ids []int) (out []botDoc, err error) {
	for _, refresh := range []bool{false, true} {
		err = s.a.view(ctx, refresh, func(st *botState) error {
			out = out[:0]
			b, err := st.bucket(s.id)
			if err != nil {
				return fs.ErrorObjectNotFound
			}
			for _, id := range ids {
				doc, ok := b.Docs[id]
				if !ok {
					return fs.ErrorObjectNotFound
				}
				out = append(out, doc)
			}
			return nil
		})
		if !errors.Is(err, fs.ErrorObjectNotFound) {
			break
		}
	}
	return out, err
}

func (s *botStore) resolve(ctx context.Context, ids []int) ([]part, error) {
	docs, err := s.docs(ctx, ids)
	if err != nil {
		return nil, err
	}
	parts := make([]part, len(docs))
	for i, doc := range docs {
		parts[i] = part{ref: &botFile{api: s.a.api, doc: doc}, size: doc.Size}
	}
	return parts, nil
}

func (s *botStore) readBlock(ctx context.Context, p part, offset int64) ([]byte, error) {
	return p.ref.(*botFile).readBlock(ctx, offset)
}

// history and latestIndex are replaced by currentIndex.

func (s *botStore) history(context.Context, int) ([]rawMsg, error) { return nil, errBotUnsupported }

func (s *botStore) latestIndex(context.Context, int) (int, []byte, error) {
	return 0, nil, errBotUnsupported
}

func (s *botStore) currentIndex(ctx context.Context) (x *index, err error) {
	err = s.a.view(ctx, true, func(st *botState) error {
		if b := st.Buckets[s.id]; b != nil {
			x = b.Index.clone()
		} else {
			x = newIndex() // deleted by another process
		}
		return nil
	})
	return x, err
}

// cleanup retries deletions that failed. The trash is shared by every
// bucket of the chat.
func (s *botStore) cleanup(ctx context.Context) (int, error) {
	var ids []int
	err := s.a.view(ctx, true, func(st *botState) error {
		ids = append(ids, st.Trash...)
		return nil
	})
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	if err := s.a.deleteIDs(ctx, ids); err != nil {
		return 0, err
	}
	gone := map[int]bool{}
	for _, id := range ids {
		gone[id] = true
	}
	return len(ids), s.a.commit(ctx, func(st *botState) error {
		st.Trash = without(st.Trash, gone)
		return nil
	})
}

var (
	_ account    = (*botAccount)(nil)
	_ store      = (*botStore)(nil)
	_ indexStore = (*botStore)(nil)
)
