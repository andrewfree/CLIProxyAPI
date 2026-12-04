package logging

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/ojson"
)

func TestStreamLogQueueWaitsForRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queue := make(chan []byte, 1)
		queue <- []byte("first")
		go func() {
			time.Sleep(time.Millisecond)
			<-queue
		}()

		var drops StreamLogDrops
		drops.enqueueUntil(queue, []byte("second"), nil)
		if chunks, byteCount := drops.Counts(); len(queue) != 1 || chunks != 0 || byteCount != 0 {
			t.Fatalf("queue length = %d, dropped %d chunks and %d bytes, want one queued chunk and no drops", len(queue), chunks, byteCount)
		}
		if got := string(<-queue); got != "second" {
			t.Fatalf("queued chunk = %q, want second", got)
		}
	})
}

func TestStreamLogQueueEnqueueDoesNotWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queue := make(chan []byte, 1)
		queue <- []byte("first")

		var drops StreamLogDrops
		start := time.Now()
		drops.Enqueue(queue, []byte("missing"))
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("wait = %s, want no wait", elapsed)
		}
		if chunks, byteCount := drops.Counts(); chunks != 1 || byteCount != 7 {
			t.Fatalf("dropped %d chunks and %d bytes, want 1 chunk and 7 bytes", chunks, byteCount)
		}
		if got := string(<-queue); got != "first" {
			t.Fatalf("queued chunk = %q, want first", got)
		}
	})
}

func TestStreamLogQueueCountsDropsAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queue := make(chan []byte, 1)
		queue <- []byte("first")

		var drops StreamLogDrops
		start := time.Now()
		drops.enqueueUntil(queue, []byte("missing"), nil)
		if elapsed := time.Since(start); elapsed != streamLogQueueWait {
			t.Fatalf("wait = %s, want %s", elapsed, streamLogQueueWait)
		}
		if chunks, byteCount := drops.Counts(); chunks != 1 || byteCount != 7 {
			t.Fatalf("dropped %d chunks and %d bytes, want 1 chunk and 7 bytes", chunks, byteCount)
		}
	})
}

func TestStreamLogQueueWaitsOncePerStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queue := make(chan []byte, 1)
		queue <- []byte("first")
		var drops StreamLogDrops
		const writes = 100
		for stall := range 2 {
			start := time.Now()
			for range writes {
				drops.enqueueUntil(queue, []byte("missed"), nil)
			}
			if elapsed := time.Since(start); elapsed != streamLogQueueWait {
				t.Errorf("stall %d: %d writes took %s, want %s", stall+1, writes, elapsed, streamLogQueueWait)
			}
			<-queue
			drops.enqueueUntil(queue, []byte("recovered"), nil)
		}
		if chunks, byteCount := drops.Counts(); chunks != 2*writes || byteCount != 2*writes*6 {
			t.Fatalf("dropped %d chunks and %d bytes, want %d chunks and %d bytes", chunks, byteCount, 2*writes, 2*writes*6)
		}
	})
}

func TestStreamLogQueueDrainCancelsPendingWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queue := make(chan []byte, 1)
		queue <- []byte("retained")
		stopWaiting := make(chan struct{})
		var drops StreamLogDrops
		const writes = 100
		start := time.Now()
		go func() {
			for range writes {
				drops.enqueueUntil(queue, []byte("missed"), stopWaiting)
			}
		}()
		synctest.Wait()
		if chunks, _ := drops.Counts(); chunks != 0 {
			t.Errorf("dropped %d chunks before drain started, want 0", chunks)
		}
		close(stopWaiting)
		synctest.Wait()
		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("draining %d writes advanced time by %s", writes, elapsed)
		}
		if chunks, byteCount := drops.Counts(); chunks != writes || byteCount != writes*6 {
			t.Errorf("dropped %d chunks and %d bytes, want %d chunks and %d bytes", chunks, byteCount, writes, writes*6)
		}
		<-queue
		drops.enqueueUntil(queue, []byte("fits"), stopWaiting)
		select {
		case chunk := <-queue:
			if string(chunk) != "fits" {
				t.Fatalf("queued chunk = %q, want fits", chunk)
			}
		default:
			t.Fatal("draining dropped a chunk that fit in the queue")
		}
	})
}

func TestFileStreamingLogMarksSpoolQueueDrops(t *testing.T) {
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

	// Keep the spooler paused while the queue fills and subsequent writes drop.
	writer.WriteChunkAsync([]byte("data: retained"))
	writer.WriteChunkAsync([]byte("missing"))
	writer.WriteChunkAsync([]byte("gone"))
	writer.RecordDroppedChunks(1, 2)
	go writer.asyncWriter()
	if errClose := writer.Close(); errClose != nil {
		t.Fatal(errClose)
	}

	assertOnlyIncompleteLog(t, dir, "data: retained")
	files, _ := filepath.Glob(filepath.Join(dir, "incomplete-*.log"))
	raw, errRead := os.ReadFile(files[0])
	if errRead != nil {
		t.Fatal(errRead)
	}
	assertStreamLogDropMarker(t, string(raw), "data: retained", "[RESPONSE STREAM CHUNKS DROPPED FROM LOG: 3 chunks, 13 bytes]")
}

func TestHomeStreamingLogMarksQueueDrops(t *testing.T) {
	original := currentHomeRequestLogClient
	t.Cleanup(func() { currentHomeRequestLogClient = original })
	stub := &stubHomeRequestLogClient{heartbeatOK: true}
	currentHomeRequestLogClient = func() homeRequestLogClient { return stub }
	writer := &homeStreamingLogWriter{
		method:    http.MethodPost,
		chunkChan: make(chan []byte, 1),
		doneChan:  make(chan struct{}),
	}

	writer.WriteChunkAsync([]byte("data: retained"))
	writer.WriteChunkAsync([]byte("missing"))
	writer.RecordDroppedChunks(1, 2)
	go writer.asyncWriter()
	if errClose := writer.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	if len(stub.pushed) != 1 {
		t.Fatalf("home pushed %d logs, want one", len(stub.pushed))
	}
	logBody := ojson.GetBytes(stub.pushed[0], "request_log").String()
	assertStreamLogDropMarker(t, logBody, "data: retained", "[RESPONSE STREAM CHUNKS DROPPED FROM LOG: 2 chunks, 9 bytes]")
}

func assertStreamLogDropMarker(t *testing.T, logBody, retained, marker string) {
	t.Helper()
	_, response, found := strings.Cut(logBody, "=== RESPONSE ===\n")
	if !found || !strings.HasSuffix(response, retained+"\n"+marker+"\n") || strings.Count(logBody, marker) != 1 {
		t.Fatalf("request log missing a single response trailer %q: %q", marker, logBody)
	}
}

func TestStreamingPublishFailureKeepsRequestAndResponseSpools(t *testing.T) {
	dir := t.TempDir()
	logger := NewFileRequestLogger(true, dir, "", 0)
	stream, err := logger.LogStreamingRequest("/v1/responses", "POST", nil, []byte("request spool fixture"), "12345678")
	if err != nil {
		t.Fatal(err)
	}
	writer := stream.(*FileStreamingLogWriter)
	requestPath, responsePath := writer.requestBodyPath, writer.responseBodyPath
	source, err := logger.NewFileBodySource("fixture")
	if err != nil {
		t.Fatal(err)
	}
	if err = source.AppendPart([]byte("upstream spool fixture")); err != nil {
		t.Fatal(err)
	}
	if err = writer.WriteAPIRequestSource(source); err != nil {
		t.Fatal(err)
	}
	if err = writer.WriteStatus(200, nil); err != nil {
		t.Fatal(err)
	}
	writer.WriteChunkAsync([]byte("response spool fixture"))
	if err = os.Rename(source.Paths()[0], source.Paths()[0]+".moved"); err != nil {
		t.Fatal(err)
	}
	errClose := writer.Close()
	for name, expected := range map[string]string{
		requestPath: "request spool fixture", responsePath: "response spool fixture",
	} {
		if data, errRead := os.ReadFile(name); errRead != nil || string(data) != expected {
			t.Errorf("spool %s = %q, %v; want %q", name, data, errRead, expected)
		}
	}
	if errClose == nil {
		t.Fatal("missing registered upstream part did not fail finalization")
	}
	assertOnlyIncompleteLog(t, dir, "request spool fixture")
}

func TestStreamingSpoolWriteFailureKeepsCapturedBytes(t *testing.T) {
	dir := t.TempDir()
	body, err := os.CreateTemp(dir, "response-body-*.tmp")
	if err != nil {
		t.Fatal(err)
	}
	bodyPath := body.Name()
	if _, err = body.WriteString("spooled before write failure"); err != nil {
		t.Fatal(err)
	}
	if err = body.Close(); err != nil {
		t.Fatal(err)
	}
	writer := &FileStreamingLogWriter{
		logsDir: dir, logFilename: "v1-responses-closed--2026-11-24T120000-12345678.log",
		responseBodyPath: bodyPath, responseBodyFile: body,
		chunkChan: make(chan []byte, 1), closeChan: make(chan struct{}), errorChan: make(chan error, 1),
	}
	writer.WriteChunkAsync([]byte("write to closed descriptor"))
	go writer.asyncWriter()
	if err = writer.Close(); err == nil {
		t.Fatal("close did not report spool failure")
	}
	if data, errRead := os.ReadFile(bodyPath); errRead != nil || string(data) != "spooled before write failure" {
		t.Fatalf("spool = %q, %v", data, errRead)
	}
	assertOnlyIncompleteLog(t, dir, "spooled before write failure")
}

func TestStreamingErrorLogCompletesUnderTheMarkedName(t *testing.T) {
	dir := t.TempDir()
	logger := NewFileRequestLogger(true, dir, "", 0)
	writer, err := logger.LogStreamingRequest("/v1/responses", "POST", nil, []byte("started"), "12345678")
	if err != nil {
		t.Fatal(err)
	}
	if err = writer.WriteStatus(503, nil); err != nil {
		t.Fatal(err)
	}
	writer.WriteChunkAsync([]byte("data: unavailable"))
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 ||
		!strings.HasPrefix(entries[0].Name(), "error-v1-responses-closed--") ||
		!strings.HasSuffix(entries[0].Name(), "-12345678.log") {
		t.Fatalf("finished entries = %v, %v", entries, err)
	}
}
