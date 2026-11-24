package logging

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestWriteClosedRequestLogPublishesOnlyAfterSuccessfulClose(t *testing.T) {
	dir := t.TempDir()
	const filename = "error-v1-responses-closed--2026-11-24T120000-00000000.log"
	var writer *os.File
	published, err := writeClosedRequestLog(dir, filename, func(file *os.File) error {
		writer = file
		entries, errRead := os.ReadDir(dir)
		if errRead != nil {
			return errRead
		}
		if len(entries) != 1 || !strings.HasSuffix(entries[0].Name(), ".tmp") {
			return fmt.Errorf("unexpected entries while writing: %v", entries)
		}
		_, errWrite := file.WriteString("complete log")
		return errWrite
	})
	if err != nil || filepath.Base(published) != filename {
		t.Fatalf("publish = %q, %v, want %q", published, err, filename)
	}
	if _, errWrite := writer.WriteString("late append"); !errors.Is(errWrite, os.ErrClosed) {
		t.Fatalf("late append = %v, want closed file", errWrite)
	}
	if data, errRead := os.ReadFile(published); errRead != nil || string(data) != "complete log" {
		t.Fatalf("published content = %q, %v", data, errRead)
	}
	if entries, errRead := os.ReadDir(dir); errRead != nil || len(entries) != 1 {
		t.Fatalf("entries after publish = %v, %v", entries, errRead)
	}
}

func TestWriteClosedRequestLogKeepsFailedWriteOutOfFinishedLogs(t *testing.T) {
	dir := t.TempDir()
	failure := errors.New("fixture write failure")
	_, err := writeClosedRequestLog(dir, "v1-responses-closed--2026-11-24T120000-00000000.log", func(file *os.File) error {
		if _, errWrite := file.WriteString("partial log"); errWrite != nil {
			return errWrite
		}
		return failure
	})
	if !errors.Is(err, failure) {
		t.Fatalf("publish = %v, want the injected failure", err)
	}
	if entries, errRead := os.ReadDir(dir); errRead != nil || len(entries) != 0 {
		t.Fatalf("entries after failed write = %v, %v", entries, errRead)
	}
}

func TestWriteClosedRequestLogConcurrentCollisions(t *testing.T) {
	dir := t.TempDir()
	const workers = 20
	const filename = "v1_chat_completions-closed--2026-09-23T120000-00000000.log"

	var wg sync.WaitGroup
	paths := make(chan string, workers)
	errs := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		workerID := i
		go func() {
			defer wg.Done()
			path, err := writeClosedRequestLog(dir, filename, func(file *os.File) error {
				_, errWrite := fmt.Fprintf(file, "worker-%d-content\n", workerID)
				return errWrite
			})
			if err != nil {
				errs <- err
				return
			}
			paths <- path
		}()
	}

	wg.Wait()
	close(paths)
	close(errs)

	for err := range errs {
		t.Fatalf("writeClosedRequestLog error: %v", err)
	}

	seenPaths := make(map[string]bool, workers)
	seenContents := make(map[string]bool, workers)

	for path := range paths {
		if seenPaths[path] {
			t.Fatalf("duplicate path returned by createUniqueLogFile: %q", path)
		}
		seenPaths[path] = true

		if !strings.HasPrefix(filepath.Base(path), "v1_chat_completions-closed--") || !strings.HasSuffix(path, "-00000000.log") {
			t.Fatalf("path %q does not have expected suffix -00000000.log", path)
		}

		data, errRead := os.ReadFile(path)
		if errRead != nil {
			t.Fatalf("ReadFile(%q): %v", path, errRead)
		}
		content := string(data)
		if seenContents[content] {
			t.Fatalf("duplicate or overwritten file content: %q in %s", content, path)
		}
		seenContents[content] = true
	}

	if len(seenPaths) != workers {
		t.Fatalf("expected %d distinct files, got %d", workers, len(seenPaths))
	}
}

func TestFileRequestLogger_DeterministicPreExistingCollision(t *testing.T) {
	logsDir := t.TempDir()
	const targetFilename = "v1_chat_completions-closed--2026-09-23T120000-00000000.log"

	writeContent := func(content string) func(*os.File) error {
		return func(file *os.File) error {
			_, errWrite := file.WriteString(content)
			return errWrite
		}
	}
	path1, err1 := writeClosedRequestLog(logsDir, targetFilename, writeContent("first-log-content"))
	if err1 != nil {
		t.Fatalf("first publish: %v", err1)
	}
	path2, err2 := writeClosedRequestLog(logsDir, targetFilename, writeContent("second-log-content"))
	if err2 != nil {
		t.Fatalf("second publish: %v", err2)
	}

	// Verify path2 received the _1 collision sequence
	expectedSecondName := "v1_chat_completions-closed--2026-09-23T120000_1-00000000.log"
	if filepath.Base(path2) != expectedSecondName {
		t.Fatalf("path2 basename = %q, want %q", filepath.Base(path2), expectedSecondName)
	}

	// Verify path1 was NOT overwritten
	content1, errRead1 := os.ReadFile(path1)
	if errRead1 != nil {
		t.Fatalf("read path1: %v", errRead1)
	}
	if string(content1) != "first-log-content" {
		t.Fatalf("path1 content = %q, want first-log-content", string(content1))
	}

	// Verify path2 has second content
	content2, errRead2 := os.ReadFile(path2)
	if errRead2 != nil {
		t.Fatalf("read path2: %v", errRead2)
	}
	if string(content2) != "second-log-content" {
		t.Fatalf("path2 content = %q, want second-log-content", string(content2))
	}
}
