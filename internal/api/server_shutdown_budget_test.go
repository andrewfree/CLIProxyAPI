package api

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

type shutdownCloseGate struct {
	net.Conn
	entered chan struct{}
	release <-chan struct{}
	once    sync.Once
	calls   atomic.Int32
}

func (c *shutdownCloseGate) Close() error {
	c.calls.Add(1)
	c.once.Do(func() { close(c.entered) })
	<-c.release
	return nil
}

func TestResponsesShutdownClosesLateHijackOnceWithoutBlockingRegistration(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	session := &responsesWebsocketShutdownSession{cancel: cancel, websocket: true}
	session.forceClose()
	if context.Cause(ctx) == nil {
		t.Fatal("force-close did not cancel the session before its connection arrived")
	}
	release := make(chan struct{})
	releaseClose := sync.OnceFunc(func() { close(release) })
	defer releaseClose()
	conn := &shutdownCloseGate{entered: make(chan struct{}), release: release}
	registered := make(chan struct{})
	go func() {
		session.registerConnection(conn)
		close(registered)
	}()
	select {
	case <-registered:
	case <-time.After(time.Second):
		t.Fatal("late hijack registration blocked in transport Close")
	}
	select {
	case <-conn.entered:
	case <-time.After(time.Second):
		t.Fatal("late hijack was not closed after force-close")
	}
	session.forceClose()
	session.registerConnection(conn)
	if got := conn.calls.Load(); got != 1 {
		t.Fatalf("transport Close calls = %d, want 1", got)
	}
}

func TestResponsesShutdownStartsEveryCloseWithoutBlockingItsDeadline(t *testing.T) {
	release := make(chan struct{})
	releaseCloses := sync.OnceFunc(func() { close(release) })
	defer releaseCloses()
	server := &Server{server: &http.Server{}}
	tracker := &server.responsesWebsocketShutdown
	tracker.done = make(chan struct{})
	tracker.active = make(map[*responsesWebsocketShutdownSession]struct{})
	var conns []*shutdownCloseGate
	for range 3 {
		_, cancel := context.WithCancelCause(context.Background())
		conn := &shutdownCloseGate{entered: make(chan struct{}), release: release}
		tracker.active[&responsesWebsocketShutdownSession{cancel: cancel, conn: conn}] = struct{}{}
		conns = append(conns, conn)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- server.Stop(ctx) }()
	for i, conn := range conns {
		select {
		case <-conn.entered:
		case <-ctx.Done():
			t.Errorf("connection %d Close did not start within the shared deadline", i)
		}
	}
	select {
	case <-result:
	case <-time.After(time.Second):
		t.Error("Stop waited for a blocked Close beyond its deadline")
		releaseCloses()
		<-result
	}
}

func TestResponsesShutdownBlockedTLSCloseRespectsDeadline(t *testing.T) {
	for _, buffered := range []bool{false, true} {
		t.Run(fmt.Sprintf("buffered=%t", buffered), func(t *testing.T) {
			testResponsesShutdownBlockedTLSClose(t, buffered)
		})
	}
}

type shutdownObservedCloseConn struct {
	net.Conn
	closed chan struct{}
	once   sync.Once
}

func (c *shutdownObservedCloseConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func testResponsesShutdownBlockedTLSClose(t *testing.T, buffered bool) {
	t.Helper()
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	defer fixture.Close()
	serverWire, clientWire := net.Pipe()
	defer serverWire.Close()
	defer clientWire.Close()
	observedWire := &shutdownObservedCloseConn{Conn: serverWire, closed: make(chan struct{})}
	serverConn := tls.Server(observedWire, &tls.Config{Certificates: fixture.TLS.Certificates, MaxVersion: tls.VersionTLS12})
	clientConn := tls.Client(clientWire, &tls.Config{InsecureSkipVerify: true, MaxVersion: tls.VersionTLS12})
	handshakeCtx, cancelHandshake := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelHandshake()
	handshake := make(chan error, 1)
	go func() { handshake <- serverConn.HandshakeContext(handshakeCtx) }()
	if err := clientConn.HandshakeContext(handshakeCtx); err != nil {
		t.Fatal(err)
	}
	if err := <-handshake; err != nil {
		t.Fatal(err)
	}
	_, cancelSession := context.WithCancelCause(context.Background())
	var conn net.Conn = serverConn
	if buffered {
		conn = &bufferedConn{Conn: conn}
	}
	session := &responsesWebsocketShutdownSession{cancel: cancelSession, conn: conn}
	server := &Server{server: &http.Server{}}
	server.responsesWebsocketShutdown.done = make(chan struct{})
	server.responsesWebsocketShutdown.active = map[*responsesWebsocketShutdownSession]struct{}{session: {}}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- server.Stop(ctx) }()
	select {
	case <-result:
	case <-time.After(time.Second):
		t.Error("Stop exceeded its deadline while TLS Close waited to write close_notify")
		_ = clientWire.Close()
		<-result
	}
	select {
	case <-observedWire.closed:
	default:
		t.Error("forced TLS close did not abort its underlying transport within the shared deadline")
	}
}

func TestServerStopBoundsQueuedTransportCloseByCallerDeadline(t *testing.T) {
	release := make(chan struct{})
	releaseClose := sync.OnceFunc(func() { close(release) })
	defer releaseClose()
	conn := &shutdownCloseGate{entered: make(chan struct{}), release: release}
	listener := newMuxListener(&net.TCPAddr{}, 1)
	if err := listener.Put(conn); err != nil {
		t.Fatal(err)
	}
	server := &Server{server: &http.Server{}, muxHTTPListener: listener}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- server.Stop(ctx) }()
	select {
	case <-conn.entered:
	case <-time.After(time.Second):
		t.Fatal("queued transport Close did not start")
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Error("Stop blocked closing a queued transport beyond the caller deadline")
		releaseClose()
		<-result
	}
}

func TestServerStopTracksAcceptedUpgradeHeaderTokens(t *testing.T) {
	for _, route := range []string{"/v1/responses", "/backend-api/codex/responses"} {
		t.Run(route, func(t *testing.T) {
			server := newTestServerWithConfig(t, &config.Config{})
			finalized := make(chan struct{})
			original := server.server.Handler
			server.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(finalized)
				original.ServeHTTP(w, r)
			})
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			go func() { _ = server.server.Serve(listener) }()
			t.Cleanup(func() { _ = server.server.Close() })
			conn, err := net.Dial("tcp", listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: keep-alive, Upgrade\r\nUpgrade: other\r\nUpgrade: OTHER, WebSocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n", route, listener.Addr()); err != nil {
				t.Fatal(err)
			}
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil || response.StatusCode != http.StatusSwitchingProtocols {
				t.Fatalf("real upgrader response = %v, %v", response, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := server.Stop(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case <-finalized:
			default:
				t.Error("Stop returned after a successful 101 before the Responses handler finalized")
			}
			_ = conn.Close()
			select {
			case <-finalized:
			case <-time.After(time.Second):
				t.Fatal("Responses handler did not finish after client cleanup")
			}
		})
	}
}

func TestServerStopReservesTimeForHTTPLogFinalizers(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			dir := t.TempDir()
			finalizing := make(chan struct{})
			finalized := make(chan struct{})
			release := make(chan struct{})
			releaseFinalizer := sync.OnceFunc(func() { close(release) })
			defer releaseFinalizer()
			server := NewServer(&config.Config{}, nil, nil, "", WithRequestLoggerFactory(func(*config.Config, string) logging.RequestLogger {
				return logging.NewFileRequestLogger(true, dir, "", 0)
			}), WithMiddleware(func(c *gin.Context) {
				c.Next()
				close(finalizing)
				<-release
			}))
			server.engine.POST("/shutdown-finalizer", func(c *gin.Context) {
				if stream {
					c.Header("Content-Type", "text/event-stream")
				}
				c.Status(http.StatusOK)
				_, _ = c.Writer.WriteString("data: retained\n\n")
				c.Writer.Flush()
				<-c.Request.Context().Done()
			})
			original := server.server.Handler
			server.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(finalized)
				original.ServeHTTP(w, r)
			})
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			go func() { _ = server.server.Serve(listener) }()
			t.Cleanup(func() { _ = server.server.Close() })
			response, err := http.Post("http://"+listener.Addr().String()+"/shutdown-finalizer", "application/json", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- server.Stop(ctx) }()
			select {
			case <-finalizing:
			case <-time.After(2 * time.Second):
				t.Fatal("forced HTTP handler did not reach its finalizer")
			}
			if ctx.Err() != nil {
				t.Error("HTTP shutdown consumed the finalization reserve before forcing the handler")
			}
			returned := false
			select {
			case err := <-result:
				returned = true
				t.Errorf("Stop returned before the HTTP log finalizer completed: %v", err)
			default:
			}
			releaseFinalizer()
			if !returned {
				select {
				case err := <-result:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(time.Second):
					t.Fatal("Stop did not finish after the HTTP finalizer was released")
				}
			}
			select {
			case <-finalized:
			case <-time.After(time.Second):
				t.Fatal("HTTP finalizer did not finish")
			}
			files, _ := filepath.Glob(filepath.Join(dir, "*.log"))
			if len(files) != 1 {
				t.Fatalf("published logs = %v", files)
			}
			capture, err := os.ReadFile(files[0])
			if err != nil || !strings.Contains(string(capture), "data: retained") {
				t.Fatalf("retained HTTP capture = %q, %v", capture, err)
			}
			if stream && (!strings.HasPrefix(filepath.Base(files[0]), "incomplete-") || !strings.Contains(string(capture), "[RESPONSE STREAM INTERRUPTED]")) {
				t.Fatalf("forced SSE stream was not published as incomplete: %s, %q", files[0], capture)
			}
		})
	}
}

func TestServerStopBoundsBlockedHTTPFinalizerByCallerContext(t *testing.T) {
	for _, cancelDuringFinalize := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", cancelDuringFinalize), func(t *testing.T) {
			finalizing := make(chan struct{})
			finalized := make(chan struct{})
			release := make(chan struct{})
			releaseFinalizer := sync.OnceFunc(func() { close(release) })
			defer releaseFinalizer()
			server := newTestServerWithConfig(t, &config.Config{})
			server.engine.POST("/blocked-finalizer", func(c *gin.Context) {
				defer close(finalized)
				c.Status(http.StatusOK)
				c.Writer.Flush()
				<-c.Request.Context().Done()
				close(finalizing)
				<-release
			})
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			go func() { _ = server.server.Serve(listener) }()
			t.Cleanup(func() { _ = server.server.Close() })
			response, err := http.Post("http://"+listener.Addr().String()+"/blocked-finalizer", "application/json", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- server.Stop(ctx) }()
			select {
			case <-finalizing:
			case <-time.After(time.Second):
				t.Fatal("forced HTTP handler did not begin finalization")
			}
			if cancelDuringFinalize {
				cancel()
			}
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("Stop waited on an HTTP finalizer beyond caller cancellation or deadline")
			}
			select {
			case <-finalized:
				t.Fatal("fixture finalizer unexpectedly completed before release")
			default:
			}
			releaseFinalizer()
			select {
			case <-finalized:
			case <-time.After(time.Second):
				t.Fatal("fixture finalizer did not exit after release")
			}
		})
	}
}
