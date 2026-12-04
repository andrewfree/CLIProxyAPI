package api

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
)

// responsesWebsocketShutdown tracks the entire HTTP handler, including request
// log finalizers, after net/http stops tracking its hijacked connection.
type responsesWebsocketShutdown struct {
	mu       sync.Mutex
	draining chan struct{}
	done     chan struct{}
	stopping bool
	active   map[*responsesWebsocketShutdownSession]struct{}
}

type responsesWebsocketShutdownSession struct {
	cancel context.CancelCauseFunc
	mu     sync.Mutex
	conn   net.Conn
	forced bool
}

func (s *responsesWebsocketShutdownSession) registerConnection(conn net.Conn) {
	s.mu.Lock()
	s.conn = conn
	forced := s.forced
	s.mu.Unlock()
	if forced {
		_ = conn.Close()
	}
}

type responsesWebsocketShutdownWriter struct {
	http.ResponseWriter
	session *responsesWebsocketShutdownSession
}

func (w *responsesWebsocketShutdownWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *responsesWebsocketShutdownWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		// Register before the upgrader writes the 101 response: that write
		// can block too, after net/http has relinquished the connection.
		w.session.registerConnection(conn)
	}
	return conn, rw, err
}

func (w *responsesWebsocketShutdownWriter) Flush() {
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *responsesWebsocketShutdownWriter) CloseNotify() <-chan bool {
	if notifier, ok := w.ResponseWriter.(http.CloseNotifier); ok {
		return notifier.CloseNotify()
	}
	return make(chan bool)
}

func (s *responsesWebsocketShutdownSession) forceClose() {
	s.mu.Lock()
	s.forced = true
	conn := s.conn
	// Publish the interruption cause before closing the socket can wake its
	// reader, so finalization consistently recognizes a forced shutdown.
	s.cancel(openai.ErrResponsesWebsocketShutdown)
	s.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

func (s *responsesWebsocketShutdown) wrap(next http.Handler) http.Handler {
	s.draining = make(chan struct{})
	s.active = make(map[*responsesWebsocketShutdownSession]struct{})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet ||
			(r.URL.Path != "/v1/responses" && r.URL.Path != "/backend-api/codex/responses") ||
			!strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
			next.ServeHTTP(w, r)
			return
		}
		ctx, cancel := context.WithCancelCause(r.Context())
		session := &responsesWebsocketShutdownSession{cancel: cancel}
		s.mu.Lock()
		if s.stopping {
			s.mu.Unlock()
			cancel(nil)
			http.Error(w, "server is shutting down", http.StatusServiceUnavailable)
			return
		}
		if len(s.active) == 0 {
			s.done = make(chan struct{})
		}
		s.active[session] = struct{}{}
		s.mu.Unlock()
		defer func() {
			cancel(nil)
			s.mu.Lock()
			delete(s.active, session)
			if len(s.active) == 0 {
				close(s.done)
			}
			s.mu.Unlock()
		}()
		writer := &responsesWebsocketShutdownWriter{ResponseWriter: w, session: session}
		next.ServeHTTP(writer, r.WithContext(openai.WithResponsesWebsocketShutdown(ctx, s.draining)))
	})
}

func (s *responsesWebsocketShutdown) beginDrain() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.stopping {
		s.stopping = true
		if s.draining != nil {
			close(s.draining)
		}
	}
}

func (s *responsesWebsocketShutdown) wait(ctx context.Context) error {
	s.mu.Lock()
	done := s.done
	s.mu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *responsesWebsocketShutdown) forceClose() {
	s.mu.Lock()
	sessions := make([]*responsesWebsocketShutdownSession, 0, len(s.active))
	for session := range s.active {
		sessions = append(sessions, session)
	}
	s.mu.Unlock()
	for _, session := range sessions {
		session.forceClose()
	}
}

func (s *responsesWebsocketShutdown) drain(ctx context.Context) error {
	deadline, _ := ctx.Deadline()
	// Reserve the last fifth of the shared budget, at most one second, for
	// interrupted handlers to unwind and finalize their retained request logs.
	finalizeBudget := min(time.Second, time.Until(deadline)/5)
	graceCtx, cancel := context.WithDeadline(ctx, deadline.Add(-finalizeBudget))
	err := s.wait(graceCtx)
	cancel()
	if err == nil {
		return nil
	}
	s.forceClose()
	return s.wait(ctx)
}
