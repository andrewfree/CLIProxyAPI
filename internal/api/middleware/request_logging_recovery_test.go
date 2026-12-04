package middleware

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

type embeddedFileRequestLogger struct{ *logging.FileRequestLogger }

func TestForcedErrorLogPreservesBodyWhenCaptureSpoolWriteFails(t *testing.T) {
	for _, name := range []string{"file logger", "embedded file logger"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			fileLogger := logging.NewFileRequestLogger(false, dir, "", 0)
			var logger interface {
				logging.RequestLogger
				NewFileBodySource(string) (*logging.FileBodySource, error)
			} = fileLogger
			if name == "embedded file logger" {
				logger = &embeddedFileRequestLogger{fileLogger}
			}
			testCaptureSpoolWriteFailure(t, dir, logger)
		})
	}
}

func testCaptureSpoolWriteFailure(t *testing.T, dir string, logger interface {
	logging.RequestLogger
	NewFileBodySource(string) (*logging.FileBodySource, error)
}) {
	t.Helper()
	engine := gin.New()
	engine.Use(RequestLoggingMiddleware(logger))
	const retained = "captured before the spool failed"
	var partPath string
	engine.POST("/body-capture-fixture", func(c *gin.Context) {
		capture := c.Request.Body.(*deferredRequestBodyCapture)
		source, err := logger.NewFileBodySource("request-body")
		if err != nil {
			t.Fatal(err)
		}
		part, err := source.CreatePart("fixture")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = part.WriteString(retained); err != nil {
			t.Fatal(err)
		}
		partPath = part.Name()
		if err = part.Close(); err != nil {
			t.Fatal(err)
		}
		capture.source, capture.file = source, part
		capture.bytesCaptured = int64(len(retained))
		if _, err = io.ReadAll(c.Request.Body); err != nil {
			t.Fatal(err)
		}
		c.String(http.StatusBadGateway, "fixture upstream failed")
	})
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/body-capture-fixture", strings.NewReader("causes the spool write to fail")))
	if response.Code != http.StatusBadGateway || response.Body.String() != "fixture upstream failed" {
		t.Fatalf("HTTP response = %d %q", response.Code, response.Body.String())
	}
	if data, err := os.ReadFile(partPath); err != nil || string(data) != retained {
		t.Errorf("retained body part = %q, %v", data, err)
	}
	logs, err := filepath.Glob(filepath.Join(dir, "*.log"))
	if err != nil || len(logs) != 1 || !strings.HasPrefix(filepath.Base(logs[0]), "incomplete-") {
		t.Fatalf("expected one incomplete error log, got %v (%v)", logs, err)
	}
	data, err := os.ReadFile(logs[0])
	if err != nil || !strings.Contains(string(data), retained) || !strings.Contains(string(data), "[REQUEST BODY CAPTURE FAILED]") {
		t.Fatalf("incomplete log lost the available body or marker: %q, %v", data, err)
	}
}

type failingRequestBody struct{ prefix string }

func (b *failingRequestBody) Read(payload []byte) (int, error) {
	n := copy(payload, b.prefix)
	b.prefix = b.prefix[n:]
	if len(b.prefix) != 0 {
		return n, nil
	}
	return n, io.ErrUnexpectedEOF
}

func TestRequestReadFailurePublishesIncompleteLog(t *testing.T) {
	for _, tc := range []struct {
		name           string
		fullLogging    bool
		explicitHeader bool
		streamFirst    bool
	}{
		{name: "implicit response content type"},
		{name: "explicit response content type", explicitHeader: true},
		{name: "eager authenticated capture", fullLogging: true},
		{name: "stream initialized before read error", fullLogging: true, streamFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			engine := gin.New()
			engine.Use(RequestLoggingMiddleware(logging.NewFileRequestLogger(tc.fullLogging, dir, "", 0)))
			const prefix = "captured prefix before transport failure"
			engine.POST("/body", func(c *gin.Context) {
				if tc.streamFirst {
					c.Header("Content-Type", "text/event-stream")
					c.Status(http.StatusBadRequest)
				}
				if tc.fullLogging && !tc.streamFirst {
					CaptureAuthenticatedRequestBody(c)
				} else {
					body, errRead := io.ReadAll(c.Request.Body)
					if !errors.Is(errRead, io.ErrUnexpectedEOF) || string(body) != prefix {
						t.Fatalf("handler read %q, %v", body, errRead)
					}
				}
				if tc.explicitHeader {
					c.Header("Content-Type", "text/plain")
				}
				c.String(http.StatusBadRequest, "fixture rejected the request")
			})
			request := httptest.NewRequest(http.MethodPost, "/body", &failingRequestBody{prefix: prefix})
			request.ContentLength = int64(len(prefix) + 8)
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || response.Body.String() != "fixture rejected the request" {
				t.Fatalf("HTTP response = %d %q", response.Code, response.Body.String())
			}
			logs, err := filepath.Glob(filepath.Join(dir, "*.log"))
			if err != nil || len(logs) != 1 {
				t.Fatalf("expected one error log, got %v (%v)", logs, err)
			}
			data, err := os.ReadFile(logs[0])
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(filepath.Base(logs[0]), "incomplete-") {
				t.Errorf("error log claims a complete capture: %s", filepath.Base(logs[0]))
			}
			if !strings.Contains(string(data), prefix) || !strings.Contains(string(data), "[REQUEST BODY READ FAILED]") {
				t.Errorf("partial log lost the captured bytes or read failure marker: %q", data)
			}
		})
	}
}

func TestRequestLoggingRecognizesWebsocketTokenAcrossUpgradeFields(t *testing.T) {
	for _, route := range []string{"/v1/responses", "/backend-api/codex/responses"} {
		request := httptest.NewRequest(http.MethodGet, route, nil)
		request.Header.Add("Upgrade", "h2c")
		request.Header.Add("Upgrade", "other, WebSocket")
		request.Header.Set("Connection", "upgrade")
		if shouldSkipMethodForRequestLogging(request) {
			t.Errorf("skipped logging a Responses WebSocket upgrade on %s", route)
		}
	}
}
