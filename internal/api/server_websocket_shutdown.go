package api

import (
	"bufio"
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/middleware"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
)

// responsesWebsocketShutdown tracks all HTTP handlers through request log
// finalization, including WebSockets relinquished by net/http after hijacking.
type responsesWebsocketShutdown struct {
	mu       sync.Mutex
	draining chan struct{}
	done     chan struct{}
	stopping bool
	active   map[*responsesWebsocketShutdownSession]struct{}
}

type responsesWebsocketShutdownSession struct {
	cancel    context.CancelCauseFunc
	mu        sync.Mutex
	conn      net.Conn
	closeOnce *sync.Once
	forced    bool
	websocket bool
}

type shutdownConnectionKey struct{}

type shutdownConnection struct {
	conn      net.Conn
	closeOnce sync.Once
}

func shutdownConnectionContext(ctx context.Context, conn net.Conn) context.Context {
	return context.WithValue(ctx, shutdownConnectionKey{}, &shutdownConnection{conn: conn})
}

func forceCloseShutdownConnection(conn net.Conn, once *sync.Once) {
	once.Do(func() {
		go func() {
			// A forced close must not wait for TLS close_notify to reach a
			// stalled peer. Peel off the server's known transport wrappers.
			for {
				switch wrapped := conn.(type) {
				case *tls.Conn:
					conn = wrapped.NetConn()
				case *bufferedConn:
					conn = wrapped.Conn
				default:
					_ = conn.Close()
					return
				}
			}
		}()
	})
}

func (s *responsesWebsocketShutdownSession) registerConnection(conn net.Conn) {
	s.mu.Lock()
	if s.conn == nil {
		s.conn = conn
	}
	if s.closeOnce == nil {
		s.closeOnce = &sync.Once{}
	}
	conn, closeOnce := s.conn, s.closeOnce
	forced := s.forced
	s.mu.Unlock()
	if forced {
		forceCloseShutdownConnection(conn, closeOnce)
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
	if s.forced {
		s.mu.Unlock()
		return
	}
	s.forced = true
	if s.closeOnce == nil {
		s.closeOnce = &sync.Once{}
	}
	conn := s.conn
	closeOnce := s.closeOnce
	// Publish the interruption cause before closing the socket can wake its
	// reader, so finalization consistently recognizes a forced shutdown.
	cause := error(context.Canceled)
	if s.websocket {
		cause = openai.ErrResponsesWebsocketShutdown
	}
	s.cancel(cause)
	s.mu.Unlock()
	if conn != nil {
		forceCloseShutdownConnection(conn, closeOnce)
	}
}

func (s *responsesWebsocketShutdown) wrap(next http.Handler) http.Handler {
	s.draining = make(chan struct{})
	s.active = make(map[*responsesWebsocketShutdownSession]struct{})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancelCause(r.Context())
		session := &responsesWebsocketShutdownSession{
			cancel: cancel, websocket: r.Method == http.MethodGet && middleware.IsResponsesWebsocketUpgrade(r),
		}
		if connection, ok := ctx.Value(shutdownConnectionKey{}).(*shutdownConnection); ok {
			session.conn, session.closeOnce = connection.conn, &connection.closeOnce
		}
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
		if session.websocket {
			w = &responsesWebsocketShutdownWriter{ResponseWriter: w, session: session}
			ctx = openai.WithResponsesWebsocketShutdown(ctx, s.draining)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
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

func shutdownGraceDeadline(deadline time.Time) time.Time {
	// Reserve the last fifth of the shared budget, at most one second, for
	// interrupted handlers to unwind and finalize their retained request logs.
	finalizeBudget := min(time.Second, max(0, time.Until(deadline))/5)
	return deadline.Add(-finalizeBudget)
}
