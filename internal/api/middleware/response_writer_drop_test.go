package middleware

import (
	"bytes"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func TestStreamingLogLegacyWriterWarnsOnMiddlewareDrops(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, enabled := range []bool{true, false} {
		name := "publish"
		if !enabled {
			name = "disabled-close-fallback"
		}
		t.Run(name, func(t *testing.T) {
			hook := captureStreamLogWarnings(t)
			synctest.Test(t, func(t *testing.T) {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				writer := &legacyMetadataStreamingLogWriter{
					legacyStreamingLogWriter: legacyStreamingLogWriter{chunks: make(chan string, 1)},
				}
				wrapper := NewResponseWriterWrapper(c.Writer, &testRequestLogger{enabled: true}, &RequestInfo{RequestID: "legacy-drop"})
				wrapper.isStreaming = true
				wrapper.streamWriter = writer
				wrapper.chunkChannel = make(chan []byte, 1)
				wrapper.chunkChannel <- []byte("retained")
				wrapper.streamDone = make(chan struct{})
				const lost = "data: 猫\n\n"
				start := time.Now()
				if _, errWrite := wrapper.WriteString(lost); errWrite != nil {
					t.Fatal(errWrite)
				}
				if elapsed := time.Since(start); elapsed != 0 {
					t.Fatalf("client write waited %s for logging", elapsed)
				}
				wrapper.logger.(*testRequestLogger).enabled = enabled
				go processStreamingChunks(wrapper.streamDone, wrapper.chunkChannel, writer, nil)
				if errFinalize := wrapper.Finalize(c); errFinalize != nil {
					t.Fatal(errFinalize)
				}
				if errFinalize := wrapper.Finalize(c); errFinalize != nil {
					t.Fatal(errFinalize)
				}
				if elapsed := time.Since(start); elapsed != 0 {
					t.Fatalf("finalization waited %s for logging", elapsed)
				}
				if got := recorder.Body.String(); got != lost {
					t.Fatalf("client body = %q, want %q", got, lost)
				}
				if got := <-writer.chunks; got != "retained" || writer.attempts != 1 || !writer.closed {
					t.Fatalf("legacy writer got %q in %d attempts, closed = %t", got, writer.attempts, writer.closed)
				}
				if len(writer.apiRequest) != 0 || len(writer.apiResponse) != 0 ||
					len(writer.apiWebsocketTimeline) != 0 || len(writer.apiResponseErrors) != 0 {
					t.Fatal("drop reporting fabricated upstream API metadata")
				}
				entries := hook.AllEntries()
				if len(entries) != 1 {
					t.Fatalf("omission diagnostics = %d, want one per request", len(entries))
				}
				entry := entries[0]
				if entry.Level != log.WarnLevel || entry.Data["request_id"] != "legacy-drop" ||
					entry.Data["dropped_chunks"] != uint64(1) || entry.Data["dropped_bytes"] != uint64(len(lost)) {
					t.Fatalf("omission diagnostic = %v at %s", entry.Data, entry.Level)
				}
			})
		})
	}
}

func TestStreamingLogDisabledCloseFallbackReportsDropsBeforePublish(t *testing.T) {
	gin.SetMode(gin.TestMode)
	synctest.Test(t, func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		logger := &testRequestLogger{enabled: true}
		writer := &publishingDropStreamingLogWriter{}
		wrapper := NewResponseWriterWrapper(c.Writer, logger, &RequestInfo{})
		wrapper.isStreaming = true
		wrapper.streamWriter = writer
		wrapper.chunkChannel = make(chan []byte, 1)
		wrapper.chunkChannel <- []byte("data: retained")
		wrapper.streamDone = make(chan struct{})
		const lost = "data: missing\n\n"
		if _, errWrite := wrapper.WriteString(lost); errWrite != nil {
			t.Fatal(errWrite)
		}
		logger.enabled = false
		go processStreamingChunks(wrapper.streamDone, wrapper.chunkChannel, writer, nil)
		if errFinalize := wrapper.Finalize(c); errFinalize != nil {
			t.Fatal(errFinalize)
		}
		want := "data: retained" + logging.StreamLogDropMarker(1, uint64(len(lost)))
		if writer.published != want || writer.reportCalls != 1 {
			t.Fatalf("published %q after %d reporter calls, want %q after one call", writer.published, writer.reportCalls, want)
		}
	})
}

func TestStreamingLogCompleteLegacyWriterDoesNotWarn(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hook := captureStreamLogWarnings(t)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	writer := &legacyStreamingLogWriter{chunks: make(chan string, 1)}
	wrapper := NewResponseWriterWrapper(c.Writer, &testRequestLogger{enabled: true}, &RequestInfo{})
	wrapper.isStreaming = true
	wrapper.streamWriter = writer
	if errFinalize := wrapper.Finalize(c); errFinalize != nil {
		t.Fatal(errFinalize)
	}
	if len(hook.AllEntries()) != 0 || !writer.closed {
		t.Fatalf("complete legacy log closed = %t, diagnostics = %d", writer.closed, len(hook.AllEntries()))
	}
}

func TestStreamingLogDisabledDiscardDoesNotPublishOrReport(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hook := captureStreamLogWarnings(t)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	writer := &discardingDropStreamingLogWriter{}
	wrapper := NewResponseWriterWrapper(c.Writer, &testRequestLogger{enabled: false}, &RequestInfo{})
	wrapper.isStreaming = true
	wrapper.streamWriter = writer
	wrapper.streamLogDrops.Add(1, 7)
	if errFinalize := wrapper.Finalize(c); errFinalize != nil {
		t.Fatal(errFinalize)
	}
	if !writer.discarded || writer.closed || writer.reportCalls != 0 || len(hook.AllEntries()) != 0 {
		t.Fatalf("discarded = %t, closed = %t, reports = %d, diagnostics = %d", writer.discarded, writer.closed, writer.reportCalls, len(hook.AllEntries()))
	}
}

func captureStreamLogWarnings(t *testing.T) *logtest.Hook {
	t.Helper()
	logger := log.StandardLogger()
	previousHooks := logger.ReplaceHooks(make(log.LevelHooks))
	previousLevel := logger.GetLevel()
	hook := logtest.NewLocal(logger)
	logger.SetLevel(log.WarnLevel)
	t.Cleanup(func() {
		logger.ReplaceHooks(previousHooks)
		logger.SetLevel(previousLevel)
	})
	return hook
}

type publishingDropStreamingLogWriter struct {
	testStreamingLogWriter
	response    bytes.Buffer
	chunks      uint64
	byteCount   uint64
	reportCalls int
	published   string
}

type legacyMetadataStreamingLogWriter struct {
	legacyStreamingLogWriter
	apiRequest  []byte
	apiResponse []byte
}

func (w *legacyMetadataStreamingLogWriter) WriteAPIRequest(data []byte) error {
	w.apiRequest = bytes.Clone(data)
	return nil
}

func (w *legacyMetadataStreamingLogWriter) WriteAPIResponse(data []byte) error {
	w.apiResponse = bytes.Clone(data)
	return nil
}

func (w *publishingDropStreamingLogWriter) WriteChunkAsync(chunk []byte) {
	w.response.Write(chunk)
}

func (w *publishingDropStreamingLogWriter) RecordDroppedChunks(chunks, byteCount uint64) {
	w.chunks += chunks
	w.byteCount += byteCount
	w.reportCalls++
}

func (w *publishingDropStreamingLogWriter) Close() error {
	w.published = w.response.String()
	if w.chunks > 0 {
		w.published += logging.StreamLogDropMarker(w.chunks, w.byteCount)
	}
	return w.testStreamingLogWriter.Close()
}

type discardingDropStreamingLogWriter struct {
	publishingDropStreamingLogWriter
	discarded bool
}

func (w *discardingDropStreamingLogWriter) Discard() error {
	w.discarded = true
	return nil
}
