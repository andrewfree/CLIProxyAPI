package middleware

import (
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

func TestForcedErrorLogPreservesBodyWhenCaptureSpoolWriteFails(t *testing.T) {
	dir := t.TempDir()
	logger := logging.NewFileRequestLogger(false, dir, "", 0)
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
