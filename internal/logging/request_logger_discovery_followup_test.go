package logging_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestGeneratedLongRequestLogLookupPreservesMetadata(t *testing.T) {
	for _, incomplete := range []bool{false, true} {
		name := "closed"
		if incomplete {
			name = "incomplete"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			logger := logging.NewFileRequestLogger(true, dir, "", 0)
			var source *logging.FileBodySource
			if incomplete {
				var err error
				source, err = logging.NewFileBodySourceInDir(t.TempDir(), "lookup")
				if err != nil {
					t.Fatal(err)
				}
				part, err := source.CreatePart("missing")
				if err != nil {
					t.Fatal(err)
				}
				if err := part.Close(); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(part.Name()); err != nil {
					t.Fatal(err)
				}
			}
			const requestID = "ffff0000"
			now := time.Now()
			err := logger.LogRequestWithOptionsAndAllSources(
				"/v1beta/models/"+strings.Repeat("界", 240), "POST", nil, []byte("request payload"), http.StatusInternalServerError, nil,
				[]byte("response payload"), nil, nil,
				nil, nil, nil, source, nil, nil,
				nil, false, requestID, now, now,
			)
			if (err != nil) != incomplete {
				t.Fatalf("logging error = %v, want incomplete=%t", err, incomplete)
			}
			paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
			if err != nil || len(paths) != 1 {
				t.Fatalf("generated logs = %v, %v", paths, err)
			}
			generated := filepath.Base(paths[0])
			if strings.HasPrefix(generated, "incomplete-") != incomplete {
				t.Fatalf("generated log has wrong completion marker: %q", generated)
			}
			t.Logf("request-log-name: %s", generated)
			want, err := os.ReadFile(paths[0])
			if err != nil {
				t.Fatal(err)
			}
			// With equal mtimes, the embedded timestamp must beat an older name
			// whose route sorts later. This exercises the real metadata parser.
			timestamp := regexp.MustCompile(`[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{6}`)
			older := filepath.Join(dir, "zzzz-"+timestamp.ReplaceAllString(generated, "2000-01-01T000000"))
			if err := os.WriteFile(older, []byte("older request log"), 0600); err != nil {
				t.Fatal(err)
			}
			for _, logPath := range []string{older, paths[0]} {
				if err := os.Chtimes(logPath, now, now); err != nil {
					t.Fatal(err)
				}
			}
			handler := management.NewHandlerWithoutConfigFilePath(&config.Config{LoggingToFile: true}, nil)
			handler.SetLogDirectory(dir)
			response := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(response)
			ctx.Params = gin.Params{{Key: "id", Value: requestID}}
			ctx.Request = httptest.NewRequest(http.MethodGet, "/logs/request/"+requestID, nil)
			handler.GetRequestLogByID(ctx)
			if response.Code != http.StatusOK || response.Body.String() != string(want) {
				t.Fatalf("lookup returned status=%d body=%q, want generated log %q", response.Code, response.Body.String(), generated)
			}
		})
	}
}
