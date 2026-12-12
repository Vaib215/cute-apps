package tg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"golang.org/x/sync/errgroup"

	"github.com/Vaib215/cute-apps/cute-disk/internal/remote"
)

// maxBlob is the largest document a bot can upload: 4000 parts of 512 KiB.
const maxBlob = 4000 * 512 << 10

// docLoc is everything needed to download a document.
type docLoc struct {
	ID            int64
	AccessHash    int64
	FileReference []byte
	DC            int
	Size          int64
}

func (d docLoc) input() *tg.InputDocumentFileLocation {
	return &tg.InputDocumentFileLocation{ID: d.ID, AccessHash: d.AccessHash, FileReference: d.FileReference}
}

// docFromMessage extracts the document of msg, if any.
func docFromMessage(m tg.MessageClass) (docLoc, bool) {
	msg, ok := m.(*tg.Message)
	if !ok {
		return docLoc{}, false
	}
	media, ok := msg.Media.(*tg.MessageMediaDocument)
	if !ok {
		return docLoc{}, false
	}
	doc, ok := media.Document.(*tg.Document)
	if !ok {
		return docLoc{}, false
	}
	return docLoc{ID: doc.ID, AccessHash: doc.AccessHash, FileReference: doc.FileReference, DC: doc.DCID, Size: doc.Size}, true
}

func (c *Client) cacheLoc(id int, d docLoc) {
	c.locMu.Lock()
	c.locs[id] = d
	c.locMu.Unlock()
}

func (c *Client) dropLoc(id int) {
	c.locMu.Lock()
	delete(c.locs, id)
	c.locMu.Unlock()
}

// location returns the cached location of msgID, fetching the message if
// needed. Concurrent callers share one fetch.
func (c *Client) location(ctx context.Context, msgID int) (docLoc, error) {
	c.locMu.RLock()
	d, ok := c.locs[msgID]
	c.locMu.RUnlock()
	if ok {
		return d, nil
	}
	return c.refresh(ctx, msgID)
}

// refresh re-fetches the message to get a fresh file reference.
func (c *Client) refresh(ctx context.Context, msgID int) (docLoc, error) {
	for i := 0; ; i++ {
		d, err := c.refreshOnce(ctx, msgID)
		// The shared fetch ran under another caller's ctx; if that one was
		// canceled but ours is alive, fetch again.
		if err != nil && ctx.Err() == nil && i < 3 &&
			(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			continue
		}
		return d, err
	}
}

func (c *Client) refreshOnce(ctx context.Context, msgID int) (docLoc, error) {
	v, err, _ := c.sf.Do(strconv.Itoa(msgID), func() (any, error) {
		d, err := c.fetchMessage(ctx, msgID)
		if err != nil {
			if errors.Is(err, remote.ErrNotFound) {
				c.dropLoc(msgID)
			}
			return docLoc{}, err
		}
		c.cacheLoc(msgID, d)
		return d, nil
	})
	if err != nil {
		return docLoc{}, err
	}
	return v.(docLoc), nil
}

func (c *Client) rpcFetchMessage(ctx context.Context, msgID int) (docLoc, error) {
	res, err := c.api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
		Channel: c.channel,
		ID:      []tg.InputMessageClass{&tg.InputMessageID{ID: msgID}},
	})
	if err != nil {
		if tgerr.Is(err, tg.ErrMessageIDInvalid, "MSG_ID_INVALID") {
			return docLoc{}, remote.ErrNotFound
		}
		return docLoc{}, fmt.Errorf("tg: get message %d: %w", msgID, err)
	}
	mod, ok := res.AsModified()
	if !ok {
		return docLoc{}, fmt.Errorf("tg: get message %d: unexpected %T", msgID, res)
	}
	for _, m := range mod.GetMessages() {
		if m.GetID() != msgID {
			continue
		}
		if d, ok := docFromMessage(m); ok {
			return d, nil
		}
	}
	// messageEmpty (deleted) or a message without a document.
	return docLoc{}, remote.ErrNotFound
}

func (c *Client) rpcGetPart(ctx context.Context, loc docLoc, offset int64, limit int) ([]byte, error) {
	inv, err := c.tc.FileDC(ctx, loc.DC) // follows FILE_MIGRATE_X itself
	if err != nil {
		return nil, err
	}
	res, err := tg.NewClient(inv).UploadGetFile(ctx, &tg.UploadGetFileRequest{
		Location: loc.input(),
		Offset:   offset,
		Limit:    limit,
	})
	if err != nil {
		return nil, err
	}
	f, ok := res.(*tg.UploadFile)
	if !ok {
		return nil, fmt.Errorf("unexpected %T (CDN redirect was not requested)", res)
	}
	return f.Bytes, nil
}

// isRefErr reports errors cured by re-fetching the message: an expired or
// invalid file reference, or a location the server no longer accepts.
func isRefErr(err error) bool {
	rpcErr, ok := tgerr.As(err)
	if !ok {
		return false
	}
	return strings.HasPrefix(rpcErr.Type, "FILE_REFERENCE_") ||
		rpcErr.IsOneOf("FILE_ID_INVALID", "LOCATION_INVALID", "MEDIA_EMPTY")
}

// part fetches one window, refreshing the file reference on demand.
func (c *Client) part(ctx context.Context, msgID int, w window) ([]byte, error) {
	select {
	case c.partSem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.partSem }()

	loc, err := c.location(ctx, msgID)
	for attempt := 0; ; attempt++ {
		if err != nil {
			return nil, err
		}
		var b []byte
		b, err = c.getPart(ctx, loc, w.Offset, w.Limit)
		if err == nil {
			return b, nil
		}
		if !isRefErr(err) || attempt >= 3 {
			return nil, fmt.Errorf("tg: get %d [%d+%d]: %w", msgID, w.Offset, w.Limit, err)
		}
		c.log.Debug("tg: refreshing file reference", "msg", msgID, "err", err)
		loc, err = c.refresh(ctx, msgID)
	}
}

// Get returns exactly length bytes at off within the blob.
func (c *Client) Get(ctx context.Context, ref remote.Ref, off, length int64) ([]byte, error) {
	msgID, err := parseRef(ref)
	if err != nil {
		return nil, err
	}
	if off < 0 || length < 0 {
		return nil, fmt.Errorf("tg: get %s: bad range [%d+%d]", ref, off, length)
	}
	loc, err := c.location(ctx, msgID)
	if err != nil {
		return nil, err
	}
	if off+length > loc.Size {
		return nil, fmt.Errorf("tg: get %s [%d+%d]: beyond blob size %d: %w", ref, off, length, loc.Size, io.ErrUnexpectedEOF)
	}
	out := make([]byte, length)
	g, gctx := errgroup.WithContext(ctx)
	for _, w := range planWindows(off, length) {
		g.Go(func() error {
			b, err := c.part(gctx, msgID, w)
			if err != nil {
				return err
			}
			if len(b) < w.Skip+w.N {
				return fmt.Errorf("tg: get %s: short part at %d: got %d bytes, want %d", ref, w.Offset, len(b), w.Skip+w.N)
			}
			copy(out[w.Dst:w.Dst+int64(w.N)], b[w.Skip:w.Skip+w.N])
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return out, nil
}

// countingReader counts bytes read.
type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n.Add(int64(n))
	return n, err
}

// Put uploads size bytes from r as a document named name and returns its
// message ID.
func (c *Client) Put(ctx context.Context, name string, r io.Reader, size int64) (remote.Ref, error) {
	if size <= 0 || size > maxBlob {
		return "", fmt.Errorf("tg: put %s: size %d out of range (1..%d)", name, size, int64(maxBlob))
	}
	if name == "" {
		name = "blob"
	}
	cr := &countingReader{r: io.LimitReader(r, size)}
	file, err := c.tc.Uploader().WithThreads(c.cfg.Threads).Upload(ctx, uploader.NewUpload(name, cr, size))
	if err != nil {
		return "", c.ctxOr(ctx, fmt.Errorf("tg: upload %s: %w", name, err))
	}
	if n := cr.n.Load(); n != size {
		return "", fmt.Errorf("tg: put %s: got %d bytes, want %d", name, n, size)
	}

	randomID, err := c.tc.RandInt64()
	if err != nil {
		return "", err
	}
	if err := c.msgLimit.Wait(ctx); err != nil {
		return "", err
	}
	upd, err := c.api.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{
		Silent: true,
		Peer:   c.peer,
		Media: &tg.InputMediaUploadedDocument{
			ForceFile:  true,
			File:       file,
			MimeType:   "application/octet-stream",
			Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: name}},
		},
		RandomID: randomID,
	})
	if err != nil {
		return "", c.ctxOr(ctx, fmt.Errorf("tg: send %s: %w", name, err))
	}
	msgID, msg := sentMessage(upd, randomID)
	if msgID == 0 {
		return "", fmt.Errorf("tg: send %s: no message id in %T", name, upd)
	}
	if d, ok := docFromMessage(msg); ok {
		if d.Size != size {
			return "", fmt.Errorf("tg: send %s: stored size %d, want %d", name, d.Size, size)
		}
		c.cacheLoc(msgID, d)
	}
	c.log.Debug("tg: put", "name", name, "size", size, "msg", msgID)
	return formatRef(msgID), nil
}

// updateList flattens the update containers.
func updateList(u tg.UpdatesClass) []tg.UpdateClass {
	switch u := u.(type) {
	case *tg.Updates:
		return u.Updates
	case *tg.UpdatesCombined:
		return u.Updates
	case *tg.UpdateShort:
		return []tg.UpdateClass{u.Update}
	}
	return nil
}

// sentMessage finds the message created by a send with randomID.
func sentMessage(u tg.UpdatesClass, randomID int64) (int, tg.MessageClass) {
	id := 0
	var msgs []tg.MessageClass
	for _, up := range updateList(u) {
		switch up := up.(type) {
		case *tg.UpdateMessageID:
			if up.RandomID == randomID {
				id = up.ID
			}
		case *tg.UpdateNewChannelMessage:
			msgs = append(msgs, up.Message)
		case *tg.UpdateNewMessage:
			msgs = append(msgs, up.Message)
		}
	}
	for _, m := range msgs {
		if _, isMsg := m.(*tg.Message); isMsg && (id == 0 || m.GetID() == id) {
			return m.GetID(), m
		}
	}
	return id, nil
}

// Delete removes blobs in batches of 100. Missing refs are not an error.
func (c *Client) Delete(ctx context.Context, refs []remote.Ref) error {
	ids := make([]int, 0, len(refs))
	for _, r := range refs {
		id, err := parseRef(r)
		if err != nil {
			return err
		}
		ids = append(ids, id)
	}
	for _, b := range batches(ids, 100) {
		if err := c.deleteIDs(ctx, b); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) deleteIDs(ctx context.Context, ids []int) error {
	if err := c.msgLimit.Wait(ctx); err != nil {
		return err
	}
	_, err := c.api.ChannelsDeleteMessages(ctx, &tg.ChannelsDeleteMessagesRequest{Channel: c.channel, ID: ids})
	if err != nil && !tgerr.Is(err, tg.ErrMessageIDInvalid, "MESSAGE_IDS_EMPTY") {
		return c.ctxOr(ctx, fmt.Errorf("tg: delete %d messages: %w", len(ids), err))
	}
	for _, id := range ids {
		c.dropLoc(id)
	}
	return nil
}

// SetPinned pins ref silently and unpins whatever else is pinned, so that
// Pinned (the most recent pinned message) returns ref even when ref is older
// than a previously pinned message. The "message pinned" service message a
// channel gets is deleted.
func (c *Client) SetPinned(ctx context.Context, ref remote.Ref) error {
	msgID, err := parseRef(ref)
	if err != nil {
		return err
	}
	if err := c.msgLimit.Wait(ctx); err != nil {
		return err
	}
	upd, err := c.api.MessagesUpdatePinnedMessage(ctx, &tg.MessagesUpdatePinnedMessageRequest{
		Silent: true,
		Peer:   c.peer,
		ID:     msgID,
	})
	if err != nil && !tgerr.Is(err, "CHAT_NOT_MODIFIED") {
		if tgerr.Is(err, tg.ErrMessageIDInvalid) {
			return fmt.Errorf("tg: pin %s: %w", ref, remote.ErrNotFound)
		}
		return c.ctxOr(ctx, fmt.Errorf("tg: pin %s: %w", ref, err))
	}
	if svc := pinServiceMessages(upd); len(svc) > 0 {
		if err := c.deleteIDs(ctx, svc); err != nil {
			c.log.Warn("tg: could not delete pin service message", "err", err)
		}
	}
	// Unpin stale pins until ref is the current one.
	for i := 0; i < 10; i++ {
		cur, err := c.Pinned(ctx)
		if err != nil {
			if errors.Is(err, remote.ErrNotFound) {
				return fmt.Errorf("tg: pin %s: pinned message not visible after pinning", ref)
			}
			return err
		}
		if cur == ref {
			return nil
		}
		old, _ := parseRef(cur)
		if err := c.msgLimit.Wait(ctx); err != nil {
			return err
		}
		_, err = c.api.MessagesUpdatePinnedMessage(ctx, &tg.MessagesUpdatePinnedMessageRequest{
			Unpin: true,
			Peer:  c.peer,
			ID:    old,
		})
		if err != nil && !tgerr.Is(err, "CHAT_NOT_MODIFIED", tg.ErrMessageIDInvalid) {
			return c.ctxOr(ctx, fmt.Errorf("tg: unpin %s: %w", cur, err))
		}
	}
	return fmt.Errorf("tg: pin %s: other pins remain", ref)
}

func pinServiceMessages(u tg.UpdatesClass) []int {
	var ids []int
	for _, up := range updateList(u) {
		up, ok := up.(*tg.UpdateNewChannelMessage)
		if !ok {
			continue
		}
		if svc, ok := up.Message.(*tg.MessageService); ok {
			if _, ok := svc.Action.(*tg.MessageActionPinMessage); ok {
				ids = append(ids, svc.ID)
			}
		}
	}
	return ids
}

// Pinned returns the most recently pinned message of the channel.
func (c *Client) Pinned(ctx context.Context) (remote.Ref, error) {
	full, err := c.api.ChannelsGetFullChannel(ctx, c.channel)
	if err != nil {
		return "", c.ctxOr(ctx, fmt.Errorf("tg: get full channel: %w", err))
	}
	cf, ok := full.FullChat.(*tg.ChannelFull)
	if !ok {
		return "", fmt.Errorf("tg: get full channel: unexpected %T", full.FullChat)
	}
	id, ok := cf.GetPinnedMsgID()
	if !ok || id <= 0 {
		return "", remote.ErrNotFound
	}
	return formatRef(id), nil
}

// ctxOr returns ctx.Err() if ctx is done (callers see cancellation, not the
// transport error it caused), else err.
func (c *Client) ctxOr(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}
