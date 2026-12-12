package nfsfs

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	nfs "github.com/willscott/go-nfs"

	"github.com/Vaib215/cute-apps/cute-disk/internal/fsapi"
)

// FlushInterval is how long written data may sit before the server calls
// Backend.Fsync on it (NFS WRITE replies claim FILE_SYNC; see FS.Flush).
var FlushInterval = time.Second

// concurrentHandlers is how many requests on the (single) macOS client
// connection run at once, so one slow read (e.g. a cache miss fetching from
// Telegram) does not stall the whole mount.
const concurrentHandlers = 16

// Serve starts an NFSv3 server for b on a free loopback port.
// diskID is a fixed per-disk number embedded in every file handle.
// stop shuts the server down (also done when ctx ends) and flushes pending fsyncs.
func Serve(ctx context.Context, b fsapi.Backend, diskID uint64) (addr *net.TCPAddr, stop func() error, err error) {
	return ServePort(ctx, b, diskID, 0)
}

// ServePort is Serve on a fixed loopback port (0 = any). A daemon that restarts
// while the disk is still mounted must come back on the port the mount uses;
// because handles are inode-based, the mount then simply carries on.
func ServePort(ctx context.Context, b fsapi.Backend, diskID uint64, port int) (addr *net.TCPAddr, stop func() error, err error) {
	if diskID == 0 {
		return nil, nil, errors.New("nfsfs: diskID must be non-zero")
	}
	l, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		return nil, nil, fmt.Errorf("nfsfs: listen: %w", err)
	}
	installQuietLogger()
	f := NewFS(b)
	ctx, cancel := context.WithCancel(ctx)
	srv := &nfs.Server{
		Handler:            newHandler(f, diskID),
		ConcurrentHandlers: concurrentHandlers,
		EnabledNFSVersions: []uint32{3},
		Context:            ctx,
	}

	var wg sync.WaitGroup
	serveErr := make(chan error, 1)
	wg.Go(func() { serveErr <- srv.Serve(l) })
	wg.Go(func() {
		t := time.NewTicker(FlushInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_ = f.Flush()
			}
		}
	})

	var once sync.Once
	var stopErr error
	stop = func() error {
		once.Do(func() {
			sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer scancel()
			_ = srv.Shutdown(sctx)
			cancel()
			wg.Wait()
			if err := <-serveErr; err != nil && !errors.Is(err, nfs.ErrServerClosed) {
				stopErr = err
			}
			if err := f.Flush(); err != nil && stopErr == nil {
				stopErr = err
			}
		})
		return stopErr
	}
	go func() {
		<-ctx.Done()
		_ = stop()
	}()
	return l.Addr().(*net.TCPAddr), stop, nil
}

var quietOnce sync.Once

// quietLogger drops go-nfs's ERROR line for exclusive CREATE, which it does not
// support: macOS sends one for every O_EXCL open (ditto, Finder copies) and then
// retries as a normal create, so the message is pure noise.
type quietLogger struct{ nfs.Logger }

func (q quietLogger) Errorf(format string, args ...any) {
	if strings.HasPrefix(format, "failing create to indicate lack of support for 'exclusive' mode") {
		return
	}
	q.Logger.Errorf(format, args...)
}

func installQuietLogger() {
	quietOnce.Do(func() { nfs.SetLogger(quietLogger{nfs.Log}) })
}
