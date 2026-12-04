package middleware

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestExtractRequestBodyPrefersOverride(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	wrapper := &ResponseWriterWrapper{
		requestInfo: &RequestInfo{Body: []byte("original-body")},
	}

	body, errExtract := wrapper.extractRequestBody(c)
	if errExtract != nil {
		t.Fatal(errExtract)
	}
	if string(body) != "original-body" {
		t.Fatalf("request body = %q, want %q", string(body), "original-body")
	}

	c.Set(requestBodyOverrideContextKey, []byte("override-body"))
	body, errExtract = wrapper.extractRequestBody(c)
	if errExtract != nil {
		t.Fatal(errExtract)
	}
	if string(body) != "override-body" {
		t.Fatalf("request body = %q, want %q", string(body), "override-body")
	}
}

func TestExtractRequestBodySupportsStringOverride(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	wrapper := &ResponseWriterWrapper{body: &bytes.Buffer{}}
	c.Set(requestBodyOverrideContextKey, "override-as-string")

	body, errExtract := wrapper.extractRequestBody(c)
	if errExtract != nil {
		t.Fatal(errExtract)
	}
	if string(body) != "override-as-string" {
		t.Fatalf("request body = %q, want %q", string(body), "override-as-string")
	}
}

func TestExtractResponseBodyPrefersOverride(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	wrapper := &ResponseWriterWrapper{body: &bytes.Buffer{}}
	wrapper.body.WriteString("original-response")

	body := wrapper.extractResponseBody(c)
	if string(body) != "original-response" {
		t.Fatalf("response body = %q, want %q", string(body), "original-response")
	}

	c.Set(responseBodyOverrideContextKey, []byte("override-response"))
	body = wrapper.extractResponseBody(c)
	if string(body) != "override-response" {
		t.Fatalf("response body = %q, want %q", string(body), "override-response")
	}

	body[0] = 'X'
	if got := wrapper.extractResponseBody(c); string(got) != "override-response" {
		t.Fatalf("response override should be cloned, got %q", string(got))
	}
}

func TestExtractResponseBodySupportsStringOverride(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	wrapper := &ResponseWriterWrapper{}
	c.Set(responseBodyOverrideContextKey, "override-response-as-string")

	body := wrapper.extractResponseBody(c)
	if string(body) != "override-response-as-string" {
		t.Fatalf("response body = %q, want %q", string(body), "override-response-as-string")
	}
}

func TestExtractBodyOverrideClonesBytes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	override := []byte("body-override")
	c.Set(requestBodyOverrideContextKey, override)

	body := extractBodyOverride(c, requestBodyOverrideContextKey)
	if !bytes.Equal(body, override) {
		t.Fatalf("body override = %q, want %q", string(body), string(override))
	}

	body[0] = 'X'
	if !bytes.Equal(override, []byte("body-override")) {
		t.Fatalf("override mutated: %q", string(override))
	}
}

func TestExtractWebsocketTimelineUsesOverride(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	wrapper := &ResponseWriterWrapper{}
	if got := wrapper.extractWebsocketTimeline(c); got != nil {
		t.Fatalf("expected nil websocket timeline, got %q", string(got))
	}

	c.Set(websocketTimelineOverrideContextKey, []byte("timeline"))
	body := wrapper.extractWebsocketTimeline(c)
	if string(body) != "timeline" {
		t.Fatalf("websocket timeline = %q, want %q", string(body), "timeline")
	}
}

func TestFinalizeStreamingWritesAPIWebsocketTimeline(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	streamWriter := &testStreamingLogWriter{}
	wrapper := &ResponseWriterWrapper{
		ResponseWriter: c.Writer,
		logger:         &testRequestLogger{enabled: true},
		requestInfo: &RequestInfo{
			URL:       "/v1/responses",
			Method:    "POST",
			Headers:   map[string][]string{"Content-Type": {"application/json"}},
			RequestID: "req-1",
			Timestamp: time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC),
		},
		isStreaming:  true,
		streamWriter: streamWriter,
	}

	c.Set("API_WEBSOCKET_TIMELINE", []byte("Timestamp: 2026-04-01T12:00:00Z\nEvent: api.websocket.request\n{}"))

	if err := wrapper.Finalize(c); err != nil {
		t.Fatalf("Finalize error: %v", err)
	}
	if string(streamWriter.apiWebsocketTimeline) != "Timestamp: 2026-04-01T12:00:00Z\nEvent: api.websocket.request\n{}" {
		t.Fatalf("stream writer websocket timeline = %q", string(streamWriter.apiWebsocketTimeline))
	}
	if !streamWriter.closed {
		t.Fatal("expected stream writer to be closed")
	}
}

func TestStreamingLogMarksMiddlewareQueueDrops(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name      string
		saturated bool
	}{
		{name: "normal"},
		{name: "saturated", saturated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			logsDir := t.TempDir()
			logger := logging.NewFileRequestLogger(true, logsDir, "", 0)
			wrapper := NewResponseWriterWrapper(c.Writer, logger, &RequestInfo{
				URL: "/v1/responses", Method: http.MethodPost, RequestID: "stream",
			})
			wrapper.Header().Set("Content-Type", "text/event-stream")
			if tc.saturated {
				// Start the file writer but pause the middleware consumer with a full queue.
				streamWriter, errLog := logger.LogStreamingRequest("/v1/responses", http.MethodPost, nil, nil, "stream")
				if errLog != nil {
					t.Fatal(errLog)
				}
				wrapper.streamWriter = streamWriter
				wrapper.chunkChannel = make(chan []byte, 1)
				wrapper.chunkChannel <- []byte("data: retained")
				wrapper.streamDone = make(chan struct{})
			}
			wrapper.WriteHeader(http.StatusOK)

			const first = "data: one\n\n"
			const second = "data: 猫\n\n"
			nByte, errByte := wrapper.Write([]byte(first))
			nString, errString := wrapper.WriteString(second)
			if tc.saturated {
				go processStreamingChunks(wrapper.streamDone, wrapper.chunkChannel, wrapper.streamWriter, nil)
			}
			if errFinalize := wrapper.Finalize(c); errFinalize != nil {
				t.Fatal(errFinalize)
			}

			if nByte != len(first) || nString != len(second) || errByte != nil || errString != nil {
				t.Fatalf("client writes: (%d, %v), (%d, %v)", nByte, errByte, nString, errString)
			}
			if got := recorder.Body.String(); got != first+second {
				t.Fatalf("client body = %q, want %q", got, first+second)
			}
			logs, errGlob := filepath.Glob(filepath.Join(logsDir, "*.log"))
			if errGlob != nil || len(logs) != 1 {
				t.Fatalf("expected one log, got %v (err=%v)", logs, errGlob)
			}
			raw, errRead := os.ReadFile(logs[0])
			if errRead != nil {
				t.Fatal(errRead)
			}
			_, response, found := strings.Cut(string(raw), "=== RESPONSE ===\n")
			if !found {
				t.Fatalf("response section missing: %q", raw)
			}
			if tc.saturated {
				want := fmt.Sprintf("data: retained\n[RESPONSE STREAM CHUNKS DROPPED FROM LOG: 2 chunks, %d bytes]\n", len(first)+len(second))
				if !strings.HasSuffix(response, want) {
					t.Fatalf("response log = %q, want suffix %q", response, want)
				}
			} else {
				chunks, byteCount := wrapper.streamLogDrops.Counts()
				if !strings.HasSuffix(response, first+second) ||
					strings.Contains(response, "RESPONSE STREAM CHUNKS DROPPED FROM LOG") ||
					chunks != 0 || byteCount != 0 {
					t.Fatalf("normal response log = %q, middleware dropped %d chunks and %d bytes", response, chunks, byteCount)
				}
			}
		})
	}
}

func TestStreamingLogIgnoresEmptyWrites(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	w := NewResponseWriterWrapper(c.Writer, &testRequestLogger{enabled: true}, &RequestInfo{})
	w.isStreaming = true
	w.chunkChannel = make(chan []byte)

	if n, err := w.Write(nil); n != 0 || err != nil {
		t.Fatalf("empty Write = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := w.WriteString(""); n != 0 || err != nil {
		t.Fatalf("empty WriteString = (%d, %v), want (0, nil)", n, err)
	}
	if chunks, bytes := w.streamLogDrops.Counts(); chunks != 0 || bytes != 0 {
		t.Fatalf("drop counts = (%d, %d), want (0, 0)", chunks, bytes)
	}
}

func TestStreamingLogFlushWithStuckQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		wrapper := NewResponseWriterWrapper(c.Writer, &testRequestLogger{enabled: true}, &RequestInfo{})
		wrapper.isStreaming = true
		wrapper.chunkChannel = make(chan []byte, 1)
		wrapper.chunkChannel <- []byte("retained")

		const frames = 100
		const data = "data: frame"
		start := time.Now()
		for range frames {
			if _, errWrite := wrapper.Write([]byte(data)); errWrite != nil {
				t.Fatal(errWrite)
			}
			if _, errWrite := wrapper.WriteString("\n\n"); errWrite != nil {
				t.Fatal(errWrite)
			}
		}
		if errFlush := wrapper.FlushError(); errFlush != nil {
			t.Fatal(errFlush)
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("%d frames and flush took %s, want no wait", frames, elapsed)
		}
		if !recorder.Flushed || recorder.Body.String() != strings.Repeat(data+"\n\n", frames) {
			t.Fatal("flush did not deliver all client frames unchanged")
		}
	})
}

func TestStreamingLogWritesNeverWaitForSlowConsumer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		logsDir := t.TempDir()
		logger := logging.NewFileRequestLogger(true, logsDir, "", 0)
		streamWriter, errLog := logger.LogStreamingRequest("/v1/responses", http.MethodPost, nil, nil, "slow-stream")
		if errLog != nil {
			t.Fatal(errLog)
		}
		wrapper := NewResponseWriterWrapper(c.Writer, logger, &RequestInfo{
			URL: "/v1/responses", Method: http.MethodPost, RequestID: "slow-stream",
		})
		wrapper.isStreaming = true
		wrapper.streamWriter = streamWriter
		wrapper.chunkChannel = make(chan []byte, 1)
		wrapper.streamDone = make(chan struct{})
		wrapper.WriteHeader(http.StatusOK)
		go func(chunks <-chan []byte) {
			defer close(wrapper.streamDone)
			for chunk := range chunks {
				time.Sleep(2900 * time.Microsecond)
				streamWriter.WriteChunkAsync(chunk)
			}
		}(wrapper.chunkChannel)

		const writes = 1000
		const data = "data: frame\n\n"
		start := time.Now()
		for range writes {
			if _, errWrite := wrapper.WriteString(data); errWrite != nil {
				t.Fatal(errWrite)
			}
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("%d client writes took %s, want no wait", writes, elapsed)
		}
		if got := recorder.Body.String(); got != strings.Repeat(data, writes) {
			t.Fatal("slow log consumer changed the client response")
		}
		chunks, byteCount := wrapper.streamLogDrops.Counts()
		if chunks == 0 || byteCount != chunks*uint64(len(data)) {
			t.Fatalf("dropped %d chunks and %d bytes, want nonzero drops with %d bytes each", chunks, byteCount, len(data))
		}
		if errFinalize := wrapper.Finalize(c); errFinalize != nil {
			t.Fatal(errFinalize)
		}

		logs, errGlob := filepath.Glob(filepath.Join(logsDir, "*.log"))
		if errGlob != nil || len(logs) != 1 {
			t.Fatalf("expected one log, got %v (err=%v)", logs, errGlob)
		}
		if name := filepath.Base(logs[0]); !strings.HasPrefix(name, "incomplete-") || strings.Contains(name, "-closed--") {
			t.Fatalf("a response with dropped chunks entered the closed namespace: %s", name)
		}
		raw, errRead := os.ReadFile(logs[0])
		if errRead != nil {
			t.Fatal(errRead)
		}
		_, response, found := strings.Cut(string(raw), "=== RESPONSE ===\n")
		marker := logging.StreamLogDropMarker(chunks, byteCount)
		if !found || !strings.Contains(response, marker) {
			t.Fatalf("response log missing drop marker %q: %q", marker, raw)
		}
	})
}

func TestStreamingLogFinalizeCancelsSinkQueueWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		writer := &stalledStreamingLogWriter{}
		logger := &testRequestLogger{enabled: true, streamWriter: writer}
		wrapper := NewResponseWriterWrapper(c.Writer, logger, &RequestInfo{})
		wrapper.Header().Set("Content-Type", "text/event-stream")
		wrapper.WriteHeader(http.StatusOK)
		if _, errWrite := wrapper.WriteString("in flight"); errWrite != nil {
			t.Fatal(errWrite)
		}
		synctest.Wait()
		for range logging.StreamLogQueueDepth {
			if _, errWrite := wrapper.WriteString("queued"); errWrite != nil {
				t.Fatal(errWrite)
			}
		}
		start := time.Now()
		if errFinalize := wrapper.Finalize(c); errFinalize != nil {
			t.Fatal(errFinalize)
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("Finalize advanced time by %s while draining a stalled sink", elapsed)
		}
		if !writer.closed || writer.attempts != 1+logging.StreamLogQueueDepth {
			t.Fatalf("sink closed = %t, attempts = %d, want closed with %d attempts", writer.closed, writer.attempts, 1+logging.StreamLogQueueDepth)
		}
	})
}

type stalledStreamingLogWriter struct {
	testStreamingLogWriter
	attempts int
}

func (w *stalledStreamingLogWriter) WriteChunkAsync(chunk []byte) {
	w.WriteChunkAsyncUntil(chunk, nil)
}

func (w *stalledStreamingLogWriter) WriteChunkAsyncUntil(_ []byte, drain <-chan struct{}) {
	w.attempts++
	timer := time.NewTimer(3 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-drain:
	case <-timer.C:
	}
}

func TestStreamingLogLegacyWriterReceivesOnlyResponseChunks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		writer := &legacyStreamingLogWriter{chunks: make(chan string, 1)}
		wrapper := NewResponseWriterWrapper(c.Writer, &testRequestLogger{enabled: true}, &RequestInfo{})
		wrapper.isStreaming = true
		wrapper.streamWriter = writer
		wrapper.chunkChannel = make(chan []byte, 1)
		wrapper.chunkChannel <- []byte("retained")
		wrapper.streamDone = make(chan struct{})
		if _, errWrite := wrapper.WriteString("dropped"); errWrite != nil {
			t.Fatal(errWrite)
		}

		go processStreamingChunks(wrapper.streamDone, wrapper.chunkChannel, writer, nil)
		if errFinalize := wrapper.Finalize(c); errFinalize != nil {
			t.Fatal(errFinalize)
		}
		select {
		case got := <-writer.chunks:
			if got != "retained" || !writer.closed {
				t.Fatalf("legacy writer retained %q and closed = %t", got, writer.closed)
			}
		default:
			t.Fatal("legacy writer did not receive the retained chunk")
		}
		if writer.attempts != 1 {
			t.Fatalf("legacy writer received %d enqueue attempts, want one response chunk", writer.attempts)
		}
	})
}

func TestStreamingLogIgnoresNilWriter(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	wrapper := NewResponseWriterWrapper(c.Writer, &testRequestLogger{enabled: true, nilStreamWriter: true}, &RequestInfo{})
	wrapper.Header().Set("Content-Type", "text/event-stream")
	wrapper.WriteHeader(http.StatusOK)
	const data = "data: client bytes\n\n"
	if _, errWrite := wrapper.WriteString(data); errWrite != nil {
		t.Fatal(errWrite)
	}
	if errFinalize := wrapper.Finalize(c); errFinalize != nil {
		t.Fatal(errFinalize)
	}
	if wrapper.streamWriter != nil || wrapper.chunkChannel != nil || wrapper.streamDone != nil {
		t.Fatal("nil SDK writer initialized streaming log state")
	}
	if got := recorder.Body.String(); got != data {
		t.Fatalf("client body = %q, want %q", got, data)
	}
}

type legacyStreamingLogWriter struct {
	testStreamingLogWriter
	chunks   chan string
	attempts int
}

func (w *legacyStreamingLogWriter) WriteChunkAsync(chunk []byte) {
	w.attempts++
	select {
	case w.chunks <- string(chunk):
	default:
	}
}

type testRequestLogger struct {
	enabled         bool
	streamWriter    logging.StreamingLogWriter
	nilStreamWriter bool
}

func (l *testRequestLogger) LogRequest(string, string, map[string][]string, []byte, int, map[string][]string, []byte, []byte, []byte, []byte, []byte, []*interfaces.ErrorMessage, string, time.Time, time.Time) error {
	return nil
}

func (l *testRequestLogger) LogStreamingRequest(string, string, map[string][]string, []byte, string) (logging.StreamingLogWriter, error) {
	if l.nilStreamWriter {
		return nil, nil
	}
	if l.streamWriter != nil {
		return l.streamWriter, nil
	}
	return &testStreamingLogWriter{}, nil
}

func (l *testRequestLogger) IsEnabled() bool {
	return l.enabled
}

type testStreamingLogWriter struct {
	apiWebsocketTimeline []byte
	apiResponseErrors    []*interfaces.ErrorMessage
	closed               bool
}

func (w *testStreamingLogWriter) WriteChunkAsync([]byte) {}

func (w *testStreamingLogWriter) WriteStatus(int, map[string][]string) error {
	return nil
}

func (w *testStreamingLogWriter) WriteAPIRequest([]byte) error {
	return nil
}

func (w *testStreamingLogWriter) WriteAPIResponse([]byte) error {
	return nil
}

func (w *testStreamingLogWriter) WriteAPIWebsocketTimeline(apiWebsocketTimeline []byte) error {
	w.apiWebsocketTimeline = bytes.Clone(apiWebsocketTimeline)
	return nil
}

func (w *testStreamingLogWriter) WriteAPIResponseErrors(errors []*interfaces.ErrorMessage) error {
	w.apiResponseErrors = append([]*interfaces.ErrorMessage(nil), errors...)
	return nil
}

func (w *testStreamingLogWriter) SetFirstChunkTimestamp(time.Time) {}

func (w *testStreamingLogWriter) Close() error {
	w.closed = true
	return nil
}

func TestHasActionableError(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name       string
		statusCode int
		ctx        context.Context
		apiErrors  []*interfaces.ErrorMessage
		want       bool
	}{
		{
			name:       "200 ok without errors",
			statusCode: http.StatusOK,
			want:       false,
		},
		{
			name:       "499 client closed request",
			statusCode: clienterror.StatusClientClosedRequest,
			want:       false,
		},
		{
			name:       "499 with context canceled api error",
			statusCode: clienterror.StatusClientClosedRequest,
			apiErrors:  []*interfaces.ErrorMessage{{StatusCode: clienterror.StatusClientClosedRequest, Error: context.Canceled}},
			want:       false,
		},
		{
			name:       "200 with canceled context",
			statusCode: http.StatusOK,
			ctx:        canceledCtx,
			want:       false,
		},
		{
			name:       "0 with canceled context",
			statusCode: 0,
			ctx:        canceledCtx,
			want:       false,
		},
		{
			name:       "400 bad request",
			statusCode: http.StatusBadRequest,
			want:       true,
		},
		{
			name:       "429 rate limit",
			statusCode: http.StatusTooManyRequests,
			want:       true,
		},
		{
			name:       "500 internal server error",
			statusCode: http.StatusInternalServerError,
			want:       true,
		},
		{
			name:       "503 with canceled context",
			statusCode: http.StatusServiceUnavailable,
			ctx:        canceledCtx,
			want:       true,
		},
		{
			name:       "200 with actionable upstream api error",
			statusCode: http.StatusOK,
			apiErrors:  []*interfaces.ErrorMessage{{StatusCode: http.StatusBadGateway, Error: errors.New("upstream failed")}},
			want:       true,
		},
		{
			name:       "200 with non-actionable cancellation api error",
			statusCode: http.StatusOK,
			apiErrors:  []*interfaces.ErrorMessage{{StatusCode: 0, Error: fmt.Errorf("read: %w", context.Canceled)}},
			want:       false,
		},
		{
			name:       "404 unrouted without api errors",
			statusCode: http.StatusNotFound,
			want:       false,
		},
		{
			name:       "404 with actionable upstream api error",
			statusCode: http.StatusNotFound,
			apiErrors:  []*interfaces.ErrorMessage{{StatusCode: http.StatusNotFound, Error: errors.New("upstream 404")}},
			want:       true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			if tc.ctx != nil {
				req = req.WithContext(tc.ctx)
			}
			c.Request = req

			got := hasActionableError(c, tc.statusCode, tc.apiErrors)
			if got != tc.want {
				t.Fatalf("hasActionableError(status=%d, errors=%v) = %t, want %t", tc.statusCode, tc.apiErrors, got, tc.want)
			}
		})
	}
}

type recordingRequestLogger struct {
	loggedCalls  []int
	apiResponses [][]byte
	enabled      bool
}

func (l *recordingRequestLogger) LogRequest(url, method string, requestHeaders map[string][]string, body []byte, statusCode int, responseHeaders map[string][]string, response, websocketTimeline, apiRequest, apiResponse, apiWebsocketTimeline []byte, apiResponseErrors []*interfaces.ErrorMessage, requestID string, requestTimestamp, apiResponseTimestamp time.Time) error {
	l.loggedCalls = append(l.loggedCalls, statusCode)
	l.apiResponses = append(l.apiResponses, bytes.Clone(apiResponse))
	return nil
}

func (l *recordingRequestLogger) LogStreamingRequest(string, string, map[string][]string, []byte, string) (logging.StreamingLogWriter, error) {
	return &testStreamingLogWriter{}, nil
}

func (l *recordingRequestLogger) IsEnabled() bool {
	return l.enabled
}

func (l *recordingRequestLogger) LogRequestWithOptions(url, method string, requestHeaders map[string][]string, body []byte, statusCode int, responseHeaders map[string][]string, response, websocketTimeline, apiRequest, apiResponse, apiWebsocketTimeline []byte, apiResponseErrors []*interfaces.ErrorMessage, force bool, requestID string, requestTimestamp, apiResponseTimestamp time.Time) error {
	if force || l.enabled {
		l.loggedCalls = append(l.loggedCalls, statusCode)
		l.apiResponses = append(l.apiResponses, bytes.Clone(apiResponse))
	}
	return nil
}

type stubDeferredAPIResponse struct {
	section []byte
	renders int
}

func (s *stubDeferredAPIResponse) HasPayload() bool {
	return s != nil && len(s.section) > 0
}

func (s *stubDeferredAPIResponse) RenderAPIResponse() []byte {
	if s == nil {
		return nil
	}
	s.renders++
	return s.section
}

func TestFinalizeForceLogUsesDeferredAPIResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("error log uses deferred upstream response instead of fallback proxy error", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		stub := &stubDeferredAPIResponse{
			section: []byte("=== API RESPONSE 1 ===\nTimestamp: 2026-11-11T00:45:05Z\n\nStatus: 502\n\nBody:\nupstream-error-body\n"),
		}
		c.Set(logging.DeferredAPIResponseContextKey, stub)
		c.Set("API_RESPONSE", []byte(`{"error":{"message":"proxy synthesized error"}}`))

		logger := &recordingRequestLogger{enabled: false}
		wrapper := &ResponseWriterWrapper{
			ResponseWriter: c.Writer,
			logger:         logger,
			logOnErrorOnly: true,
			statusCode:     http.StatusBadGateway,
			requestInfo:    &RequestInfo{URL: "/v1/chat/completions", Method: http.MethodPost, Timestamp: time.Now()},
		}
		if errFinalize := wrapper.Finalize(c); errFinalize != nil {
			t.Fatalf("Finalize error: %v", errFinalize)
		}
		if len(logger.apiResponses) != 1 {
			t.Fatalf("logged apiResponses = %d, want 1", len(logger.apiResponses))
		}
		got := string(logger.apiResponses[0])
		if !strings.Contains(got, "upstream-error-body") {
			t.Fatalf("logged API response missing upstream body:\n%s", got)
		}
		if strings.Contains(got, "proxy synthesized error") {
			t.Fatalf("logged API response should not include proxy synthesized fallback JSON:\n%s", got)
		}
	})

	t.Run("local error without upstream attempt preserves fallback API_RESPONSE", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Set(logging.DeferredAPIResponseContextKey, &stubDeferredAPIResponse{})
		c.Set("API_RESPONSE", []byte(`{"error":{"message":"local cooldown"}}`))

		logger := &recordingRequestLogger{enabled: false}
		wrapper := &ResponseWriterWrapper{
			ResponseWriter: c.Writer,
			logger:         logger,
			logOnErrorOnly: true,
			statusCode:     http.StatusTooManyRequests,
			requestInfo:    &RequestInfo{URL: "/v1/chat/completions", Method: http.MethodPost, Timestamp: time.Now()},
		}
		if errFinalize := wrapper.Finalize(c); errFinalize != nil {
			t.Fatalf("Finalize error: %v", errFinalize)
		}
		if len(logger.apiResponses) != 1 || !strings.Contains(string(logger.apiResponses[0]), "local cooldown") {
			t.Fatalf("logged API response = %q, want fallback local error", logger.apiResponses)
		}
	})

	t.Run("successful request neither logs nor renders deferred response", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		stub := &stubDeferredAPIResponse{
			section: []byte("=== API RESPONSE 1 ===\n\nBody:\nupstream-ok\n"),
		}
		c.Set(logging.DeferredAPIResponseContextKey, stub)

		logger := &recordingRequestLogger{enabled: false}
		wrapper := &ResponseWriterWrapper{
			ResponseWriter: c.Writer,
			logger:         logger,
			logOnErrorOnly: true,
			statusCode:     http.StatusOK,
			requestInfo:    &RequestInfo{URL: "/v1/chat/completions", Method: http.MethodPost, Timestamp: time.Now()},
		}
		if errFinalize := wrapper.Finalize(c); errFinalize != nil {
			t.Fatalf("Finalize error: %v", errFinalize)
		}
		if len(logger.loggedCalls) != 0 || stub.renders != 0 {
			t.Fatalf("loggedCalls=%d renders=%d, want 0 and 0", len(logger.loggedCalls), stub.renders)
		}
	})
}

func TestFinalizeExcludes499FromForceLog(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	logger := &recordingRequestLogger{enabled: false}
	wrapper := &ResponseWriterWrapper{
		ResponseWriter: c.Writer,
		logger:         logger,
		logOnErrorOnly: true,
		statusCode:     clienterror.StatusClientClosedRequest,
		requestInfo: &RequestInfo{
			URL:       "/v1/responses",
			Method:    "POST",
			RequestID: "req-499",
			Timestamp: time.Now(),
		},
	}

	if err := wrapper.Finalize(c); err != nil {
		t.Fatalf("Finalize error: %v", err)
	}
	if len(logger.loggedCalls) != 0 {
		t.Fatalf("expected 0 logged calls for 499 cancellation, got %d: %v", len(logger.loggedCalls), logger.loggedCalls)
	}
}

func TestFinalizeIncludes500InForceLog(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	logger := &recordingRequestLogger{enabled: false}
	wrapper := &ResponseWriterWrapper{
		ResponseWriter: c.Writer,
		logger:         logger,
		logOnErrorOnly: true,
		statusCode:     http.StatusInternalServerError,
		requestInfo: &RequestInfo{
			URL:       "/v1/responses",
			Method:    "POST",
			RequestID: "req-500",
			Timestamp: time.Now(),
		},
	}

	if err := wrapper.Finalize(c); err != nil {
		t.Fatalf("Finalize error: %v", err)
	}
	if len(logger.loggedCalls) != 1 || logger.loggedCalls[0] != http.StatusInternalServerError {
		t.Fatalf("expected 1 logged call for 500 status, got: %v", logger.loggedCalls)
	}
}

func TestFinalizeExcludesUnrouted404FromForceLog(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/files", nil)

	logger := &recordingRequestLogger{enabled: false}
	wrapper := &ResponseWriterWrapper{
		ResponseWriter: c.Writer,
		logger:         logger,
		logOnErrorOnly: true,
		statusCode:     http.StatusNotFound,
		requestInfo: &RequestInfo{
			URL:       "/v1/files",
			Method:    "POST",
			RequestID: "req-404",
			Timestamp: time.Now(),
		},
	}

	if err := wrapper.Finalize(c); err != nil {
		t.Fatalf("Finalize error: %v", err)
	}
	if len(logger.loggedCalls) != 0 {
		t.Fatalf("expected 0 logged calls for unrouted 404, got %d: %v", len(logger.loggedCalls), logger.loggedCalls)
	}
}

func TestFinalizeLogsUnrouted404WhenUpstreamEvidenceOrPanicExists(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("deferred api request recorded", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/files", nil)
		c.Set(logging.DeferredAPIRequestContextKey, []logging.DeferredAPIRequest{
			func() []byte { return []byte("=== API REQUEST 1 ===\n") },
		})

		logger := &recordingRequestLogger{enabled: false}
		wrapper := &ResponseWriterWrapper{
			ResponseWriter: c.Writer,
			logger:         logger,
			logOnErrorOnly: true,
			statusCode:     http.StatusNotFound,
			requestInfo:    &RequestInfo{URL: "/v1/files", Method: http.MethodPost, Timestamp: time.Now()},
		}
		if err := wrapper.Finalize(c); err != nil {
			t.Fatalf("Finalize error: %v", err)
		}
		if len(logger.loggedCalls) != 1 || logger.loggedCalls[0] != http.StatusNotFound {
			t.Fatalf("expected 1 logged call when deferred API request exists, got: %v", logger.loggedCalls)
		}
	})

	t.Run("deferred api response recorded", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/files", nil)
		c.Set(logging.DeferredAPIResponseContextKey, &stubDeferredAPIResponse{
			section: []byte("=== API RESPONSE 1 ===\n"),
		})

		logger := &recordingRequestLogger{enabled: false}
		wrapper := &ResponseWriterWrapper{
			ResponseWriter: c.Writer,
			logger:         logger,
			logOnErrorOnly: true,
			statusCode:     http.StatusNotFound,
			requestInfo:    &RequestInfo{URL: "/v1/files", Method: http.MethodPost, Timestamp: time.Now()},
		}
		if errFinalize := wrapper.Finalize(c); errFinalize != nil {
			t.Fatalf("Finalize error: %v", errFinalize)
		}
		if len(logger.loggedCalls) != 1 || logger.loggedCalls[0] != http.StatusNotFound {
			t.Fatalf("expected 1 logged call when deferred API response exists, got: %v", logger.loggedCalls)
		}
	})

	t.Run("file body source with payload recorded", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/files", nil)

		source, errSource := logging.NewFileBodySourceInDir(t.TempDir(), "api-request")
		if errSource != nil {
			t.Fatalf("NewFileBodySourceInDir: %v", errSource)
		}
		defer func() { _ = source.Cleanup() }()
		part, errPart := source.CreatePart("req")
		if errPart != nil {
			t.Fatalf("CreatePart: %v", errPart)
		}
		if _, errWrite := part.WriteString("upstream request payload"); errWrite != nil {
			t.Fatalf("WriteString: %v", errWrite)
		}
		if errClose := part.Close(); errClose != nil {
			t.Fatalf("Close: %v", errClose)
		}
		c.Set(logging.APIRequestSourceContextKey, source)

		logger := &recordingRequestLogger{enabled: false}
		wrapper := &ResponseWriterWrapper{
			ResponseWriter: c.Writer,
			logger:         logger,
			logOnErrorOnly: true,
			statusCode:     http.StatusNotFound,
			requestInfo:    &RequestInfo{URL: "/v1/files", Method: http.MethodPost, Timestamp: time.Now()},
		}
		if err := wrapper.Finalize(c); err != nil {
			t.Fatalf("Finalize error: %v", err)
		}
		if len(logger.loggedCalls) != 1 || logger.loggedCalls[0] != http.StatusNotFound {
			t.Fatalf("expected 1 logged call when file body source payload exists, got: %v", logger.loggedCalls)
		}
	})

	t.Run("panicked handler on 404 still logs", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/files", nil)

		logger := &recordingRequestLogger{enabled: false}
		wrapper := &ResponseWriterWrapper{
			ResponseWriter: c.Writer,
			logger:         logger,
			logOnErrorOnly: true,
			panicked:       true,
			statusCode:     http.StatusNotFound,
			requestInfo:    &RequestInfo{URL: "/v1/files", Method: http.MethodPost, Timestamp: time.Now()},
		}
		if err := wrapper.Finalize(c); err != nil {
			t.Fatalf("Finalize error: %v", err)
		}
		if len(logger.loggedCalls) != 1 || logger.loggedCalls[0] != http.StatusNotFound {
			t.Fatalf("expected 1 logged call when panicked=true, got: %v", logger.loggedCalls)
		}
	})
}
