package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestServerStop_ViolentShutdownImmediatelyClosesWithoutContextDeadlineError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Create a listener on a random available port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}

	port := ln.Addr().(*net.TCPAddr).Port

	cfg := &config.Config{
		Host: "127.0.0.1",
		Port: port,
	}

	server := NewServer(cfg, nil, nil, "")
	engine := gin.New()
	reqStarted := make(chan struct{})
	engine.GET("/slow", func(c *gin.Context) {
		close(reqStarted)
		time.Sleep(2 * time.Second)
		c.String(http.StatusOK, "ok")
	})
	server.server.Handler = engine

	// Start the server with the listener.
	go func() {
		_ = server.server.Serve(ln)
	}()

	// Start an in-flight request.
	reqDone := make(chan error, 1)
	go func() {
		resp, errGet := http.Get("http://" + ln.Addr().String() + "/slow")
		if errGet != nil {
			reqDone <- errGet
			return
		}
		defer func() {
			if errCloseBody := resp.Body.Close(); errCloseBody != nil {
				t.Logf("response body close error: %v", errCloseBody)
			}
		}()
		reqDone <- nil
	}()

	<-reqStarted

	// Call server.Stop with an expired context (simulating the expired shutdown deadline).
	// Under violent shutdown (s.server.Close), the server should immediately close in-flight
	// connections without waiting and without returning context deadline exceeded.
	expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	stopStart := time.Now()
	errStop := server.Stop(expiredCtx)
	stopDuration := time.Since(stopStart)

	if stopDuration >= time.Second {
		t.Fatalf("server.Stop took %v, want immediate violent shutdown (<1s)", stopDuration)
	}
	if errStop != nil {
		t.Fatalf("server.Stop error = %v, want nil for violent shutdown", errStop)
	}

	// Verify the in-flight request was terminated / interrupted.
	select {
	case errReq := <-reqDone:
		if errReq == nil {
			t.Fatal("expected in-flight request to be interrupted/error, but it completed successfully")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for in-flight request to be interrupted by server.Stop")
	}
}

func TestServerStopDrainsActiveStreamAndPublishesItsLog(t *testing.T) {
	testStopWithActiveStream(t, true)
}

func TestServerStopPreservesInterruptedStreamAsIncomplete(t *testing.T) {
	testStopWithActiveStream(t, false)
}

type shutdownWebsocketExecutor struct {
	auth.ProviderExecutor
	finish chan struct{}
	done   chan struct{}
	duplex bool
}

func (e *shutdownWebsocketExecutor) Identifier() string {
	if e.duplex {
		return "codex"
	}
	return "shutdown-websocket"
}

func (e *shutdownWebsocketExecutor) ExecuteStream(ctx context.Context, _ *auth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	chunks := make(chan coreexecutor.StreamChunk)
	go func() {
		defer close(e.done)
		defer close(chunks)
		select {
		case chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"type":"response.created","response":{"id":"shutdown-response"}}`)}:
		case <-ctx.Done():
			return
		}
		select {
		case <-e.finish:
		case <-ctx.Done():
			return
		}
		select {
		case chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"type":"response.completed","response":{"id":"shutdown-response","output":[]}}`)}:
		case <-ctx.Done():
		}
		if e.duplex {
			<-ctx.Done() // A duplex executor stays open between turns.
		}
	}()
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

type shutdownWebsocketFinalizer struct {
	logging.RequestLogger
	started chan struct{}
	finish  chan struct{}
}

type shutdownWebsocketListener struct {
	net.Listener
	blocked chan struct{}
}

func (l *shutdownWebsocketListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &shutdownWebsocketWriteConn{Conn: conn, blocked: l.blocked, closed: make(chan struct{})}, nil
}

type shutdownWebsocketWriteConn struct {
	net.Conn
	blocked chan struct{}
	closed  chan struct{}
	once    sync.Once
}

func (c *shutdownWebsocketWriteConn) Write(payload []byte) (int, error) {
	if bytes.Contains(payload, []byte("response.completed")) {
		close(c.blocked)
		<-c.closed
		return 0, net.ErrClosed
	}
	return c.Conn.Write(payload)
}

func (c *shutdownWebsocketWriteConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func (l *shutdownWebsocketFinalizer) LogRequest(url, method string, requestHeaders map[string][]string, body []byte, statusCode int, responseHeaders map[string][]string, response, websocketTimeline, apiRequest, apiResponse, apiWebsocketTimeline []byte, apiResponseErrors []*interfaces.ErrorMessage, requestID string, requestTimestamp, apiResponseTimestamp time.Time) error {
	close(l.started)
	<-l.finish
	return l.RequestLogger.LogRequest(url, method, requestHeaders, body, statusCode, responseHeaders, response, websocketTimeline, apiRequest, apiResponse, apiWebsocketTimeline, apiResponseErrors, requestID, requestTimestamp, apiResponseTimestamp)
}

func TestServerStopDrainsActiveResponsesWebsocketAndPublishesItsLog(t *testing.T) {
	testStopWithResponsesWebsocket(t, "graceful")
}

func TestServerStopCapturesResponsesWebsocketInputDiscardedDuringDrain(t *testing.T) {
	testStopWithResponsesWebsocket(t, "discarded")
}

func TestServerStopForcesResponsesWebsocketClosedOnDrainCancellation(t *testing.T) {
	testStopWithResponsesWebsocket(t, "cancelled")
}

func TestServerStopForcesResponsesWebsocketClosedWithExpiredContext(t *testing.T) {
	testStopWithResponsesWebsocket(t, "expired")
}

func TestServerStopClosesIdleResponsesWebsocket(t *testing.T) {
	testStopWithResponsesWebsocket(t, "idle")
}

func TestServerStopFinalizesForcedResponsesWebsocketWithinDeadline(t *testing.T) {
	testStopWithResponsesWebsocket(t, "deadline")
}

func TestServerStopWaitsForResponsesWebsocketLogFinalizer(t *testing.T) {
	testStopWithResponsesWebsocket(t, "finalizer")
}

func TestServerStopDrainsActiveDuplexResponsesWebsocket(t *testing.T) {
	testStopWithResponsesWebsocket(t, "duplex")
}

func TestServerStopInterruptsBlockedResponsesWebsocketTerminalWrite(t *testing.T) {
	testStopWithResponsesWebsocket(t, "terminal")
}

func testStopWithResponsesWebsocket(t *testing.T, mode string) {
	t.Helper()
	for _, route := range []string{"/v1/responses", "/backend-api/codex/responses"} {
		t.Run(route, func(t *testing.T) { testStopWithResponsesWebsocketRoute(t, mode, route) })
	}
}

func testStopWithResponsesWebsocketRoute(t *testing.T, mode, route string) {
	t.Helper()
	deadlineForce := mode == "deadline" || mode == "terminal"
	force := mode == "cancelled" || mode == "expired" || deadlineForce
	dir := t.TempDir()
	executor := &shutdownWebsocketExecutor{finish: make(chan struct{}), done: make(chan struct{}), duplex: mode == "duplex"}
	finalizer := &shutdownWebsocketFinalizer{started: make(chan struct{}), finish: make(chan struct{})}
	releaseFinalizer := sync.OnceFunc(func() { close(finalizer.finish) })
	defer releaseFinalizer()
	cfg := &config.Config{SDKConfig: config.SDKConfig{RequestLog: true}}
	cfg.Codex.ResponseSteering = executor.duplex
	server := newTestServerWithConfig(t, cfg, WithRequestLoggerFactory(func(*config.Config, string) logging.RequestLogger {
		logger := logging.NewFileRequestLogger(true, dir, "", 0)
		if mode == "finalizer" {
			finalizer.RequestLogger = logger
			return finalizer
		}
		return logger
	}))
	server.handlers.AuthManager.RegisterExecutor(executor)
	credential := &auth.Auth{ID: t.Name(), Provider: executor.Identifier(), Status: auth.StatusActive}
	if executor.duplex {
		credential.Attributes = map[string]string{"websockets": "true"}
	}
	if _, err := server.handlers.AuthManager.Register(context.Background(), credential); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(credential.ID, credential.Provider, []*registry.ModelInfo{{ID: "shutdown-websocket-model"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(credential.ID) })
	finalized := make(chan struct{})
	serve := server.server.Handler
	server.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(finalized)
		serve.ServeHTTP(w, r)
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	blockedWrite := make(chan struct{})
	if mode == "terminal" {
		listener = &shutdownWebsocketListener{Listener: listener, blocked: blockedWrite}
	}
	go func() { _ = server.server.Serve(listener) }()
	t.Cleanup(func() { _ = server.server.Close() })
	conn, _, err := websocket.DefaultDialer.Dial("ws://"+listener.Addr().String()+route, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(4 * time.Second))
	t.Cleanup(func() {
		_ = conn.Close()
		select {
		case <-finalized:
		case <-time.After(4 * time.Second):
			t.Error("Responses WebSocket finalizer did not finish during cleanup")
		}
	})
	if mode != "idle" {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"shutdown-websocket-model","input":[]}`)); err != nil {
			t.Fatal(err)
		}
		if _, payload, err := conn.ReadMessage(); err != nil || !strings.Contains(string(payload), "response.created") {
			t.Fatalf("first response = %s, %v", payload, err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	stopCtx, stopCancel := context.WithCancel(ctx)
	if deadlineForce {
		stopCancel()
		stopCtx, stopCancel = context.WithTimeout(ctx, time.Second)
	}
	defer stopCancel()
	if mode == "expired" {
		stopCancel()
	}
	stopping := make(chan struct{})
	server.server.RegisterOnShutdown(func() { close(stopping) })
	stopped := make(chan error, 1)
	go func() { stopped <- server.Stop(stopCtx) }()
	if mode != "idle" && mode != "expired" {
		select {
		case err := <-stopped:
			t.Fatalf("shutdown returned while a Responses WebSocket was active: %v", err)
		case <-stopping:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if mode == "discarded" || mode == "duplex" {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"shutdown-websocket-model","input":[]}`)); err != nil {
			t.Fatal(err)
		}
		// The interrupt bypasses the create queue. Its rejection proves the
		// reader observed the preceding frame before completion tears it down.
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.interrupt"}`)); err != nil {
			t.Fatal(err)
		}
		if _, payload, err := conn.ReadMessage(); err != nil || !strings.Contains(string(payload), `"type":"error"`) {
			t.Fatalf("interrupt rejection = %s, %v", payload, err)
		}
	}
	if force && !deadlineForce {
		stopCancel()
	} else if mode == "terminal" {
		close(executor.finish)
		select {
		case <-blockedWrite:
		case <-ctx.Done():
			t.Fatal("WebSocket terminal write did not block")
		}
	} else if !force && mode != "idle" {
		close(executor.finish)
		if _, payload, err := conn.ReadMessage(); err != nil || !strings.Contains(string(payload), "response.completed") {
			t.Fatalf("last response = %s, %v", payload, err)
		}
	}
	if mode == "finalizer" {
		select {
		case <-finalizer.started:
		case <-ctx.Done():
			t.Fatal("WebSocket did not reach its log finalizer")
		}
		select {
		case err := <-stopped:
			t.Fatalf("shutdown skipped a blocked WebSocket log finalizer: %v", err)
		default:
		}
		releaseFinalizer()
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("shutdown did not finish within its context")
	}
	if deadlineForce && stopCtx.Err() != nil {
		t.Fatal("forced shutdown exhausted the finalization reserve")
	}
	// A real downstream read must fail after Stop, even though net/http has
	// removed the hijacked connection from its own connection set.
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("Responses WebSocket remains open after shutdown")
	} else {
		var networkErr net.Error
		if errors.As(err, &networkErr) && networkErr.Timeout() {
			t.Fatalf("Responses WebSocket stayed open until the read deadline: %v", err)
		}
	}
	if mode != "idle" {
		select {
		case <-executor.done:
		case <-ctx.Done():
			t.Fatal("WebSocket execution was not released")
		}
	}
	if force && !deadlineForce {
		// Stop must remain bounded when its context expires, but the interrupted
		// handler must still unwind and publish its retained timeline as incomplete.
		select {
		case <-finalized:
		case <-ctx.Done():
			t.Fatal("forced WebSocket finalizer did not finish")
		}
	}
	pattern, marker := "*-closed--*.log", "response.completed"
	interrupted := force || mode == "duplex" || mode == "discarded"
	if interrupted {
		pattern, marker = "incomplete-*.log", "[RESPONSE WEBSOCKET INTERRUPTED]"
		if files, _ := filepath.Glob(filepath.Join(dir, "*-closed--*.log")); len(files) != 0 {
			t.Fatalf("interrupted WebSocket published as closed: %v", files)
		}
	}
	files, _ := filepath.Glob(filepath.Join(dir, pattern))
	if len(files) != 1 {
		t.Fatalf("WebSocket capture %s = %v", pattern, files)
	}
	capture, err := os.ReadFile(files[0])
	if err != nil || (mode != "idle" && (!strings.Contains(string(capture), "response.created") || !strings.Contains(string(capture), marker))) {
		t.Fatalf("WebSocket capture = %s, %v", capture, err)
	}
	if mode == "duplex" || mode == "discarded" {
		if !strings.Contains(string(capture), "response.completed") || !strings.Contains(string(capture), "request.discarded") {
			t.Fatalf("shutdown capture lost completion or discarded-frame diagnostic: %s", capture)
		}
	}
}

func testStopWithActiveStream(t *testing.T, drain bool) {
	t.Helper()
	dir := t.TempDir()
	logger := logging.NewFileRequestLogger(true, dir, "", 0)
	server := NewServer(&config.Config{}, nil, nil, "", WithRequestLoggerFactory(func(*config.Config, string) logging.RequestLogger {
		return logger
	}))
	finishStream := make(chan struct{})
	stopping := make(chan struct{})
	finalized := make(chan struct{})
	server.server.RegisterOnShutdown(func() { close(stopping) })
	server.engine.POST("/active-stream", func(c *gin.Context) {
		c.Header("Content-Type", "text/event-stream")
		c.Status(http.StatusOK)
		_, _ = c.Writer.WriteString("data: first\n\n")
		c.Writer.Flush()
		select {
		case <-finishStream:
			_, _ = c.Writer.WriteString("data: last\n\n")
		case <-c.Request.Context().Done():
		}
	})
	serve := server.server.Handler
	server.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(finalized)
		serve.ServeHTTP(w, r)
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.server.Serve(listener) }()
	t.Cleanup(func() { _ = server.server.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, "POST", "http://"+listener.Addr().String()+"/active-stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	stopCtx, stopCancel := context.WithCancel(ctx)
	defer stopCancel()
	if !drain {
		stopCancel()
	}
	stopped := make(chan error, 1)
	go func() { stopped <- server.Stop(stopCtx) }()
	if drain {
		select {
		case errStop := <-stopped:
			t.Fatalf("shutdown returned while an SSE response was active: %v", errStop)
		case <-stopping:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if files, _ := filepath.Glob(filepath.Join(dir, "*-closed--*.log")); len(files) != 0 {
			t.Fatalf("published before the stream was released: %v", files)
		}
		close(finishStream)
		raw, errRead := io.ReadAll(response.Body)
		if errRead != nil || !strings.Contains(string(raw), "data: last") {
			t.Fatalf("stream did not finish: %q, %v", raw, errRead)
		}
	}
	select {
	case errStop := <-stopped:
		if errStop != nil {
			t.Fatal(errStop)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if drain {
		select {
		case <-finalized:
		default:
			t.Fatal("graceful shutdown returned before the finalizer finished")
		}
	} else {
		select {
		case <-finalized:
		case <-ctx.Done():
			t.Fatal("cancelled handler did not finish")
		}
	}
	pattern, marker := "*-closed--*.log", "data: last"
	if !drain {
		pattern, marker = "incomplete-*.log", "[RESPONSE STREAM INTERRUPTED]"
		if files, _ := filepath.Glob(filepath.Join(dir, "*-closed--*.log")); len(files) != 0 {
			t.Fatalf("interrupted stream published as closed: %v", files)
		}
	}
	files, _ := filepath.Glob(filepath.Join(dir, pattern))
	if len(files) != 1 {
		t.Fatalf("capture %q = %v", pattern, files)
	}
	capture, err := os.ReadFile(files[0])
	if err != nil || !strings.Contains(string(capture), "data: first") || !strings.Contains(string(capture), marker) {
		t.Fatalf("log is missing retained stream data or its final marker: %q, %v", capture, err)
	}
}

func TestHealthzReportsRequestLogPublicationFailure(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocked, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	server := NewServer(&config.Config{}, nil, nil, "", WithRequestLoggerFactory(func(*config.Config, string) logging.RequestLogger {
		return logging.NewFileRequestLogger(true, blocked, "", 0)
	}))
	server.engine.POST("/request-log-fixture", func(c *gin.Context) {
		c.String(http.StatusOK, "fixture response")
	})
	client := httptest.NewRecorder()
	server.engine.ServeHTTP(client, httptest.NewRequest(http.MethodPost, "/request-log-fixture", nil))
	if client.Code != http.StatusOK || client.Body.String() != "fixture response" {
		t.Fatalf("client status = %d, body = %q", client.Code, client.Body.String())
	}
	health := httptest.NewRecorder()
	server.engine.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if health.Code != http.StatusOK || !strings.Contains(health.Body.String(), `"request_log_failures":1`) {
		t.Fatalf("health status = %d, body = %q", health.Code, health.Body.String())
	}
}
