package middleware

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func readSingleRequestLog(t *testing.T, dir string) (string, []byte) {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(dir, "*.log"))
	if err != nil || len(names) != 1 {
		t.Fatalf("logs=%v err=%v", names, err)
	}
	data, err := os.ReadFile(names[0])
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Base(names[0]), data
}

type contractOnlyStreamLogger struct{ *logging.FileRequestLogger }

func (l contractOnlyStreamLogger) LogStreamingRequest(url, method string, headers map[string][]string, body []byte, id string) (logging.StreamingLogWriter, error) {
	w, err := l.FileRequestLogger.LogStreamingRequest(url, method, headers, body, id)
	if err != nil {
		return nil, err
	}
	return struct{ logging.StreamingLogWriter }{w}, nil
}

func TestLateRequestBodyHandoffPreservesPrefix(t *testing.T) {
	for _, mode := range []string{"eager-after-first-read", "contract-only-stream-writer"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			fileLogger := logging.NewFileRequestLogger(true, dir, "", 0)
			var logger logging.RequestLogger = fileLogger
			if mode == "contract-only-stream-writer" {
				logger = contractOnlyStreamLogger{fileLogger}
			}
			var failures atomic.Uint64
			engine := gin.New()
			engine.Use(RequestLoggingMiddlewareWithFailureCount(logger, &failures))
			prefix := "REVIEW-FIRST-SEGMENT-" + strings.Repeat("P", 1<<20)
			suffix := "REVIEW-LAST-SEGMENT"
			var sourceFile string
			engine.POST("/probe", func(c *gin.Context) {
				cap := c.Request.Body.(*deferredRequestBodyCapture)
				if _, err := io.CopyN(io.Discard, c.Request.Body, int64(len(prefix))); err != nil {
					t.Fatal(err)
				}
				sourceFile = cap.file.Name()
				if mode == "eager-after-first-read" {
					CaptureAuthenticatedRequestBody(c)
				} else {
					c.Header("Content-Type", "text/event-stream")
					c.Status(http.StatusBadRequest)
					_, _ = io.Copy(io.Discard, c.Request.Body)
				}
				c.String(http.StatusBadRequest, "handled")
			})
			req := httptest.NewRequest(http.MethodPost, "/probe", &failingRequestBody{prefix: prefix + suffix})
			req.ContentLength = -1
			engine.ServeHTTP(httptest.NewRecorder(), req)
			name, data := readSingleRequestLog(t, dir)
			spool, err := os.ReadFile(sourceFile)
			inLog, inSpool := bytes.Contains(data, []byte(prefix)), bytes.Contains(spool, []byte(prefix))
			if mode == "eager-after-first-read" {
				if !strings.HasPrefix(name, "incomplete-") || bytes.Count(data, []byte(prefix+suffix)) != 1 ||
					bytes.Count(data, []byte(suffix)) != 1 || failures.Load() != 0 {
					t.Errorf("eager capture did not publish the two segments once: name=%s prefix=%t failures=%d", name, inLog, failures.Load())
				}
			} else if !inSpool || err != nil || failures.Load() != 1 ||
				!bytes.Contains(spool, []byte(prefix+suffix)) {
				t.Errorf("unsupported late handoff lost bytes or missed failure: prefix=%t spool error=%v failures=%d", inSpool, err, failures.Load())
			}
		})
	}
}

func TestTruncatedAndPartialRequestCapturesUseIncompleteName(t *testing.T) {
	for _, mode := range []string{"stream-limit", "nonstream-early-return"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			engine := gin.New()
			var failures atomic.Uint64
			engine.Use(RequestLoggingMiddlewareWithFailureCount(logging.NewFileRequestLogger(true, dir, "", 0), &failures))
			payload := "captured unread"
			marker := "REQUEST BODY CAPTURE INCOMPLETE"
			if mode == "stream-limit" {
				payload = strings.Repeat("x", int(maxDeferredErrorRequestBodyBytes)+1)
				marker = "REQUEST BODY TRUNCATED"
			}
			engine.POST("/probe", func(c *gin.Context) {
				if mode == "stream-limit" {
					c.Header("Content-Type", "text/event-stream")
					c.Status(http.StatusOK)
					if _, err := io.Copy(io.Discard, c.Request.Body); err != nil {
						t.Fatal(err)
					}
				} else {
					if _, err := io.CopyN(io.Discard, c.Request.Body, 8); err != nil {
						t.Fatal(err)
					}
					c.Status(http.StatusBadRequest)
				}
				_, _ = fmt.Fprint(c.Writer, "handled")
			})
			req := httptest.NewRequest(http.MethodPost, "/probe", io.NopCloser(strings.NewReader(payload)))
			req.ContentLength = -1
			engine.ServeHTTP(httptest.NewRecorder(), req)
			name, data := readSingleRequestLog(t, dir)
			t.Logf("file=%s markerPresent=%t failures=%d", name, bytes.Contains(data, []byte(marker)), failures.Load())
			if !strings.HasPrefix(name, "incomplete-") || !bytes.Contains(data, []byte(marker)) || failures.Load() != 0 {
				t.Error("partial capture requires incomplete name and body marker")
			}
		})
	}
}

func TestEagerReadFailureDoesNotHideSpoolFailure(t *testing.T) {
	dir := t.TempDir()
	engine := gin.New()
	var failures atomic.Uint64
	engine.Use(RequestLoggingMiddlewareWithFailureCount(logging.NewFileRequestLogger(true, dir, "", 0), &failures))
	prefix := strings.Repeat("q", (1<<20)+1)
	var spoolName string
	engine.POST("/probe", func(c *gin.Context) {
		capture := c.Request.Body.(*deferredRequestBodyCapture)
		if _, err := io.CopyN(io.Discard, c.Request.Body, int64(len(prefix))); err != nil {
			t.Fatal(err)
		}
		spoolName = capture.file.Name()
		if err := capture.file.Close(); err != nil {
			t.Fatal(err)
		}
		CaptureAuthenticatedRequestBody(c)
		if capture.captureErr == nil || capture.readErr == nil {
			t.Fatal("fixture did not trigger simultaneous errors")
		}
		c.String(http.StatusBadRequest, "handled")
	})
	req := httptest.NewRequest(http.MethodPost, "/probe", &failingRequestBody{prefix: prefix + "remainder"})
	req.ContentLength = -1
	engine.ServeHTTP(httptest.NewRecorder(), req)
	name, data := readSingleRequestLog(t, dir)
	_, err := os.Stat(spoolName)
	t.Logf("name=%s captureFailedMarker=%t sourcePreserved=%t failures=%d", name, bytes.Contains(data, []byte("[REQUEST BODY CAPTURE FAILED]")), err == nil, failures.Load())
	if failures.Load() != 1 || err != nil || !bytes.Contains(data, []byte(prefix+"remainder")) ||
		!bytes.Contains(data, []byte("[REQUEST BODY CAPTURE FAILED]")) {
		t.Error("genuine capture fault must count, retain the spool, and publish all available request bytes")
	}
}

func TestHomeRequestLogUnavailablePreservesSpool(t *testing.T) {
	for _, mode := range []string{"stream", "nonstream"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			logger := logging.NewFileRequestLogger(true, dir, "", 0)
			logger.SetHomeEnabled(true)
			engine := gin.New()
			var failures atomic.Uint64
			engine.Use(RequestLoggingMiddlewareWithFailureCount(logger, &failures))
			prefix := strings.Repeat("r", (1<<20)+1)
			var sourceFile string
			engine.POST("/probe", func(c *gin.Context) {
				capture := c.Request.Body.(*deferredRequestBodyCapture)
				if _, err := io.CopyN(io.Discard, c.Request.Body, int64(len(prefix))); err != nil {
					t.Fatal(err)
				}
				sourceFile = capture.file.Name()
				if mode == "stream" {
					c.Header("Content-Type", "text/event-stream")
				} else {
					c.Header("Content-Type", "text/plain")
				}
				c.Status(http.StatusBadRequest)
				if _, err := io.Copy(io.Discard, c.Request.Body); err == nil {
					t.Fatal("missing transport error")
				}
				_, _ = fmt.Fprint(c.Writer, "handled")
			})
			req := httptest.NewRequest(http.MethodPost, "/probe", &failingRequestBody{prefix: prefix + "tail"})
			req.ContentLength = -1
			engine.ServeHTTP(httptest.NewRecorder(), req)
			data, err := os.ReadFile(sourceFile)
			logs, errLogs := filepath.Glob(filepath.Join(dir, "*.log"))
			if errLogs != nil {
				t.Fatal(errLogs)
			}
			t.Logf("availableBodyInSpool=%t spoolExists=%t localLogs=%d failures=%d", bytes.Contains(data, []byte(prefix)), err == nil, len(logs), failures.Load())
			if err != nil || !bytes.Contains(data, []byte(prefix+"tail")) || failures.Load() != 1 || len(logs) != 0 {
				t.Error("failed Home delivery must count and preserve its spooled request bytes")
			}
		})
	}
}

func TestStreamingCaptureRereadFailureKeepsStagedRequestBody(t *testing.T) {
	logDir, savedDir := t.TempDir(), t.TempDir()
	var failures atomic.Uint64
	engine := gin.New()
	engine.Use(RequestLoggingMiddlewareWithFailureCount(logging.NewFileRequestLogger(true, logDir, "", 0), &failures))
	const prefix = "already staged request bytes"
	const suffix = "beyond the deferred capture limit"
	payload := prefix + strings.Repeat("x", int(maxDeferredErrorRequestBodyBytes)-len(prefix)) + suffix
	engine.POST("/stream", func(c *gin.Context) {
		if n, err := io.Copy(io.Discard, c.Request.Body); n != int64(len(payload)) || err != nil {
			t.Fatalf("handler read %d bytes, error %v", n, err)
		}
		capture := c.Request.Body.(*deferredRequestBodyCapture)
		if !capture.truncated {
			t.Fatal("fixture did not reach the deferred body capture limit")
		}
		c.Header("Content-Type", "text/event-stream")
		c.Status(http.StatusOK)
		staged, err := filepath.Glob(filepath.Join(logDir, "request-body-*.tmp"))
		if err != nil || len(staged) != 1 {
			t.Fatalf("want one staged request snapshot, got %v, err %v", staged, err)
		}
		snapshot, err := os.Open(staged[0])
		if err != nil {
			t.Fatal(err)
		}
		first := make([]byte, len(prefix))
		_, readErr := io.ReadFull(snapshot, first)
		closeErr := snapshot.Close()
		if readErr != nil || closeErr != nil || string(first) != prefix {
			t.Fatalf("staged snapshot lacked prefix, read error %v, close error %v", readErr, closeErr)
		}
		parts := capture.source.Paths()
		if len(parts) != 1 {
			t.Fatalf("want one deferred capture part, got %d", len(parts))
		}
		if err := os.Rename(parts[0], filepath.Join(savedDir, "fixture-capture")); err != nil {
			t.Fatal(err)
		}
		_, _ = c.Writer.WriteString("data: done\n\n")
	})

	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/stream", io.NopCloser(strings.NewReader(payload)))
	request.ContentLength = -1
	engine.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Body.String() != "data: done\n\n" {
		t.Fatalf("unexpected SSE response: %d %q", response.Code, response.Body.String())
	}
	paths, err := filepath.Glob(filepath.Join(logDir, "*.log"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("want one published log, got %v, err %v", paths, err)
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	remainingSnapshots, err := filepath.Glob(filepath.Join(logDir, "request-body-*.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("published bytes=%d, prefix=%t, capture failure marker=%t, failures=%d, remaining snapshots=%d",
		len(data), strings.Contains(string(data), prefix), strings.Contains(string(data), "[REQUEST BODY CAPTURE FAILED]"),
		failures.Load(), len(remainingSnapshots))
	if !bytes.Contains(data, []byte(prefix)) || !bytes.Contains(data, []byte("[REQUEST BODY CAPTURE FAILED]")) ||
		!strings.HasPrefix(filepath.Base(paths[0]), "incomplete-") || failures.Load() != 1 {
		t.Error("published log must keep the staged prefix and mark and report the capture failure")
	}
}
