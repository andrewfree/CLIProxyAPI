package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestHealthzReportsRetainedRequestLogRecoveryArtifacts(t *testing.T) {
	dir := t.TempDir()
	fixtures := []string{"request-body-fixture.tmp", ".request-log-older-format.tmp", "complete.log"}
	for _, name := range fixtures {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("retained"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	server := NewServer(&config.Config{}, nil, nil, "", WithRequestLoggerFactory(func(*config.Config, string) logging.RequestLogger {
		return logging.NewFileRequestLogger(true, dir, "", 0)
	}))
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("health status = %d", response.Code)
	}
	recovery := ojson.GetBytesNoCopy(response.Body.Bytes(), "request_log_recovery")
	if recovery.Get("retained_spools_at_startup").Int() != 1 || recovery.Get("unresolved_stages_at_startup").Int() != 1 {
		t.Fatalf("recovery status = %s", recovery.String())
	}
	if strings.Contains(response.Body.String(), "fixture.tmp") || strings.Contains(response.Body.String(), dir) {
		t.Fatalf("public health leaked local artifact paths: %s", response.Body.String())
	}
	for _, name := range fixtures {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(data) != "retained" {
			t.Errorf("artifact %s = %q, %v", name, data, err)
		}
	}
}

func TestHealthzDistinguishesFailedRequestLogRecoveryScan(t *testing.T) {
	dir := t.TempDir()
	blocked := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(blocked, []byte("private filesystem fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		dir  string
		fail bool
	}{
		{name: "empty", dir: dir},
		{name: "missing", dir: filepath.Join(dir, "missing")},
		{name: "scan-failed", dir: blocked, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := NewServer(&config.Config{}, nil, nil, "", WithRequestLoggerFactory(func(*config.Config, string) logging.RequestLogger {
				return logging.NewFileRequestLogger(true, tc.dir, "", 0)
			}))
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/healthz", nil))
			if response.Code != http.StatusOK {
				t.Fatalf("health status = %d", response.Code)
			}
			recovery := ojson.GetBytesNoCopy(response.Body.Bytes(), "request_log_recovery")
			if tc.fail {
				if !recovery.Get("scan_failed_at_startup").Bool() {
					t.Fatalf("failed scan is indistinguishable from a clean scan: %s", response.Body.String())
				}
			} else if strings.Contains(response.Body.String(), "request_log_recovery") {
				t.Fatalf("clean scan should keep compact health response: %s", response.Body.String())
			}
			if strings.Contains(response.Body.String(), dir) || strings.Contains(response.Body.String(), "not-a-directory") {
				t.Fatalf("public health leaked local scan error paths: %s", response.Body.String())
			}
		})
	}
}
