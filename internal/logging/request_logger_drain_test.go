package logging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestFileStreamingLogDrainBoundsWaitAndMarksTailDrops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		body, errCreate := os.CreateTemp(dir, "response-body-*.tmp")
		if errCreate != nil {
			t.Fatal(errCreate)
		}
		t.Cleanup(func() { _ = body.Close() })
		writer := &FileStreamingLogWriter{
			logsDir:          dir,
			logFilename:      "stream-closed--2026-11-24T120000-12345678.log",
			responseBodyPath: body.Name(),
			responseBodyFile: body,
			chunkChan:        make(chan []byte, 1),
			closeChan:        make(chan struct{}),
			errorChan:        make(chan error, 1),
		}
		writer.WriteChunkAsync([]byte("data: retained"))
		drain := make(chan struct{})
		close(drain)
		tail := []string{"data: finish_reason\n\n", "data: usage\n\n", "data: [DONE]\n\n"}
		var tailBytes uint64
		start := time.Now()
		for _, chunk := range tail {
			writer.WriteChunkAsyncUntil([]byte(chunk), drain)
			tailBytes += uint64(len(chunk))
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("draining a full sink queue waited %s", elapsed)
		}
		go writer.asyncWriter()
		if errClose := writer.Close(); errClose != nil {
			t.Fatal(errClose)
		}
		assertOnlyIncompleteLog(t, dir, "data: retained")
		files, errGlob := filepath.Glob(filepath.Join(dir, "incomplete-*.log"))
		if errGlob != nil || len(files) != 1 {
			t.Fatalf("incomplete logs = %v, %v", files, errGlob)
		}
		raw, errRead := os.ReadFile(files[0])
		if errRead != nil {
			t.Fatal(errRead)
		}
		marker := strings.TrimSpace(StreamLogDropMarker(uint64(len(tail)), tailBytes))
		assertStreamLogDropMarker(t, string(raw), "data: retained", marker)
		t.Logf("full sink queue drained without waiting; published incomplete log with %d tail chunks and %d bytes marked as dropped", len(tail), tailBytes)
	})
}
