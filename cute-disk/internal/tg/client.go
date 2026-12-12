// Package tg implements remote.Remote on a private Telegram channel, using
// MTProto (gotd/td) logged in as a bot.
//
// Over MTProto a bot can upload and download files up to 2 GB, unlike the
// 20 MB download limit of the HTTP Bot API. Each blob is one document message
// in the channel; its Ref is the message ID in decimal.
//
// Channel resolution: bots cannot list dialogs, and a private channel has no
// username to resolve. Per https://core.telegram.org/api/peers a bot "must
// use" a zero access hash when it has no full one cached, so Open calls
// channels.getChannels with InputChannel{ChannelID, AccessHash: 0}; this works
// for channels the bot is a member/admin of (the same trick Pyrogram and
// Telethon use for bots). The full access_hash in the reply is then used for
// all later calls. Nothing extra has to be persisted: every Open resolves
// again the same way.
//
// Pinning: messages.updatePinnedMessage (silent) and channels.getFullChannel
// (pinned_msg_id) are both documented as usable by bots. The bot needs the
// "post messages", "edit messages" (to pin in channels) and "delete messages"
// admin rights.
package tg

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gotd/contrib/middleware/floodwait"
	"github.com/gotd/log/logslog"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"golang.org/x/sync/singleflight"

	"github.com/Vaib215/cute-apps/cute-disk/internal/remote"
)

// Config configures a Telegram remote.
type Config struct {
	AppID    int
	AppHash  string
	BotToken string
	// ChatID is the Bot-API style channel id, e.g. -1001234567890.
	ChatID int64
	// SessionPath is the gotd session file (dir is created 0700, file 0600).
	SessionPath string
	// Threads is the number of parallel upload/download part requests
	// (default 8).
	Threads int
	Logger  *slog.Logger
}

// Client is a remote.Remote backed by a Telegram channel.
type Client struct {
	cfg     Config
	log     *slog.Logger
	tc      *telegram.Client
	api     *tg.Client
	channel *tg.InputChannel
	peer    *tg.InputPeerChannel

	cancel     context.CancelFunc // stops the floodwait waiter
	waiterDone chan struct{}
	closeOnce  sync.Once

	// msgLimit paces message-producing calls (send, pin, delete).
	msgLimit *limiter
	// partSem bounds upload.getFile requests in flight across all Gets.
	partSem chan struct{}

	locMu sync.RWMutex
	locs  map[int]docLoc
	sf    singleflight.Group

	// Test seams; default to the real Telegram calls.
	getPart      func(ctx context.Context, loc docLoc, offset int64, limit int) ([]byte, error)
	fetchMessage func(ctx context.Context, msgID int) (docLoc, error)
}

var _ remote.Remote = (*Client)(nil)

// Open connects to Telegram, authorizes the bot (reusing the session file if
// present) and resolves the channel. The returned client stays connected and
// reconnects on its own until Close.
func Open(ctx context.Context, cfg Config) (*Client, error) {
	if cfg.AppID == 0 || cfg.AppHash == "" || cfg.BotToken == "" || cfg.ChatID == 0 || cfg.SessionPath == "" {
		return nil, errors.New("tg: AppID, AppHash, BotToken, ChatID and SessionPath are required")
	}
	if cfg.Threads <= 0 {
		cfg.Threads = 8
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	channelID, err := channelIDFromChatID(cfg.ChatID)
	if err != nil {
		return nil, err
	}
	botID, err := botIDFromToken(cfg.BotToken)
	if err != nil {
		return nil, err
	}
	store, err := newSessionStore(cfg.SessionPath)
	if err != nil {
		return nil, err
	}

	c := newClient(cfg)

	waiter := floodwait.NewWaiter().
		WithMaxWait(15 * time.Minute).
		WithMaxRetries(20).
		WithServerErrorRetries(5).
		WithCallback(func(ctx context.Context, w floodwait.FloodWait) {
			c.log.Info("tg: flood wait", "method", w.Name, "wait", w.Duration)
		})
	lifeCtx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	c.waiterDone = make(chan struct{})
	waiterReady := make(chan struct{})
	go func() {
		defer close(c.waiterDone)
		_ = waiter.Run(lifeCtx, func(ctx context.Context) error {
			close(waiterReady)
			<-ctx.Done()
			return nil
		})
	}()
	<-waiterReady

	files := int64(max(1, (cfg.Threads+3)/4))
	c.tc = telegram.NewClient(cfg.AppID, cfg.AppHash, telegram.Options{
		SessionStorage:   store,
		NoUpdates:        true,
		UploadPoolSize:   int64(cfg.Threads),
		FilePoolSize:     files,
		FileConnRequests: 4,
		// gotd logs very chattily at debug; keep it to warnings and above.
		Logger: logslog.New(slog.New(minLevel{c.log.Handler(), slog.LevelWarn})),
		Middlewares: []telegram.Middleware{
			retryMiddleware{attempts: 8, base: 500 * time.Millisecond, max: 15 * time.Second, log: c.log},
			waiter,
		},
	})
	c.api = c.tc.API()

	startCtx, stop := context.WithTimeout(ctx, 2*time.Minute)
	defer stop()
	if err := c.tc.Start(startCtx, telegram.WithLifetime(lifeCtx)); err != nil {
		c.Close()
		return nil, fmt.Errorf("tg: connect: %w", err)
	}
	if err := c.login(startCtx, botID); err != nil {
		c.Close()
		return nil, err
	}
	if err := c.resolveChannel(startCtx, channelID); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func newClient(cfg Config) *Client {
	c := &Client{
		cfg:      cfg,
		log:      cfg.Logger,
		msgLimit: newLimiter(3*time.Second, 5), // ≈20/min, small burst
		partSem:  make(chan struct{}, cfg.Threads),
		locs:     map[int]docLoc{},
	}
	c.getPart = c.rpcGetPart
	c.fetchMessage = c.rpcFetchMessage
	return c
}

func (c *Client) login(ctx context.Context, botID int64) error {
	st, err := c.tc.Auth().Status(ctx)
	if err != nil {
		return fmt.Errorf("tg: auth status: %w", err)
	}
	if st.Authorized {
		if st.User == nil || st.User.ID != botID {
			return fmt.Errorf("tg: session %s belongs to another account; delete it to log in with this bot", c.cfg.SessionPath)
		}
		return nil
	}
	if _, err := c.tc.Auth().Bot(ctx, c.cfg.BotToken); err != nil {
		// Don't wrap with anything that could echo the token.
		return fmt.Errorf("tg: bot login: %w", err)
	}
	c.log.Info("tg: bot logged in", "bot_id", botID)
	return nil
}

func (c *Client) resolveChannel(ctx context.Context, channelID int64) error {
	res, err := c.api.ChannelsGetChannels(ctx, []tg.InputChannelClass{
		&tg.InputChannel{ChannelID: channelID, AccessHash: 0},
	})
	if err != nil {
		return fmt.Errorf("tg: resolve channel %d (is the bot an admin of it?): %w", c.cfg.ChatID, err)
	}
	for _, ch := range res.GetChats() {
		switch ch := ch.(type) {
		case *tg.Channel:
			if ch.ID != channelID {
				continue
			}
			if ch.Min {
				return fmt.Errorf("tg: channel %d: only a min access hash is available", c.cfg.ChatID)
			}
			c.channel = &tg.InputChannel{ChannelID: ch.ID, AccessHash: ch.AccessHash}
			c.peer = &tg.InputPeerChannel{ChannelID: ch.ID, AccessHash: ch.AccessHash}
			c.log.Info("tg: channel resolved", "chat_id", c.cfg.ChatID, "title", ch.Title)
			return nil
		case *tg.ChannelForbidden:
			if ch.ID == channelID {
				return fmt.Errorf("tg: channel %d is forbidden for this bot", c.cfg.ChatID)
			}
		}
	}
	return fmt.Errorf("tg: channel %d not found (add the bot as an admin)", c.cfg.ChatID)
}

// Close disconnects. In-flight calls fail.
func (c *Client) Close() error {
	var err error
	c.closeOnce.Do(func() {
		if c.tc != nil {
			err = c.tc.Close()
		}
		if c.cancel != nil {
			c.cancel()
			<-c.waiterDone
		}
	})
	return err
}

func botIDFromToken(token string) (int64, error) {
	head, _, ok := strings.Cut(token, ":")
	id, err := strconv.ParseInt(head, 10, 64)
	if !ok || err != nil || id <= 0 {
		return 0, errors.New("tg: malformed bot token (want <id>:<secret>)")
	}
	return id, nil
}

// sessionStore is a gotd session file written atomically with mode 0600 in a
// 0700 directory.
type sessionStore struct {
	path string
	mu   sync.Mutex
}

func newSessionStore(path string) (*sessionStore, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("tg: session dir: %w", err)
	}
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("tg: session dir: %w", err)
	}
	if _, err := os.Stat(path); err == nil {
		if err := os.Chmod(path, 0o600); err != nil {
			return nil, fmt.Errorf("tg: session file: %w", err)
		}
	}
	return &sessionStore{path: path}, nil
}

func (s *sessionStore) LoadSession(context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return nil, session.ErrNotFound
	}
	return b, err
}

func (s *sessionStore) StoreSession(_ context.Context, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.CreateTemp(filepath.Dir(s.path), ".session-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o600)
	}
	if err == nil {
		err = os.Rename(tmp, s.path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// minLevel raises the minimum level of a slog handler.
type minLevel struct {
	slog.Handler
	min slog.Level
}

func (h minLevel) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= h.min && h.Handler.Enabled(ctx, l)
}
func (h minLevel) WithAttrs(a []slog.Attr) slog.Handler {
	return minLevel{h.Handler.WithAttrs(a), h.min}
}
func (h minLevel) WithGroup(n string) slog.Handler { return minLevel{h.Handler.WithGroup(n), h.min} }
