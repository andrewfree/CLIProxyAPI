package api

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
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
