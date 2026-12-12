package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"
)

// The daemon answers small JSON requests on a unix socket (owner-only) so the CLI can
// ask for status or trigger a sync. Handlers return a JSON-able value or an error.
type controlHandler func(ctx context.Context) (any, error)

func serveControl(sock string, handlers map[string]controlHandler) (stop func(), err error) {
	_ = os.Remove(sock)
	l, err := net.Listen("unix", sock)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	mux := http.NewServeMux()
	for name, h := range handlers {
		mux.HandleFunc("/"+name, func(w http.ResponseWriter, r *http.Request) {
			v, err := h(r.Context())
			w.Header().Set("Content-Type", "application/json")
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
				return
			}
			json.NewEncoder(w).Encode(v)
		})
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(l)
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
		os.Remove(sock)
	}, nil
}

var errNotRunning = errors.New("Cute Disk isn't running (start it with `cutedisk start`)")

// callControl performs one request; timeout 0 means wait indefinitely (e.g. sync).
func callControl(sock, name string, timeout time.Duration, out any) error {
	c := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		}},
	}
	resp, err := c.Post("http://cutedisk/"+name, "application/json", nil)
	if err != nil {
		var ne *net.OpError
		if errors.As(err, &ne) {
			return errNotRunning
		}
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct{ Error string }
		json.Unmarshal(body, &e)
		return fmt.Errorf("%s", e.Error)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(body, out)
}
