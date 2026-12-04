package logging

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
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
	assertOnlyIncompleteLog(t, dir, "partial log")
}

func TestWriteClosedRequestLogRetainsBytesOnCloseFailure(t *testing.T) {
	dir := t.TempDir()
	_, err := writeClosedRequestLog(dir, "v1-responses-closed--2026-11-24T120000-00000000.log", func(file *os.File) error {
		if _, errWrite := file.WriteString("closed by fixture"); errWrite != nil {
			return errWrite
		}
		return file.Close()
	})
	if !errors.Is(err, os.ErrClosed) {
		t.Fatalf("publish = %v, want closed descriptor error", err)
	}
	assertOnlyIncompleteLog(t, dir, "closed by fixture")
}

func TestWriteClosedRequestLogRetainsBytesWhenFinalNameIsRejected(t *testing.T) {
	dir := t.TempDir()
	_, err := writeClosedRequestLog(dir, strings.Repeat("a", 256)+".log", func(file *os.File) error {
		_, errWrite := file.WriteString("complete bytes awaiting recovery")
		return errWrite
	})
	if err == nil {
		t.Fatal("unexpected publication to an oversized name")
	}
	assertOnlyIncompleteLog(t, dir, "complete bytes awaiting recovery")
}

func assertOnlyIncompleteLog(t *testing.T, dir, want string) {
	t.Helper()
	matches, errGlob := filepath.Glob(filepath.Join(dir, "incomplete-*.log"))
	if errGlob != nil || len(matches) != 1 {
		entries, _ := os.ReadDir(dir)
		t.Fatalf("incomplete logs = %v, %v; directory = %v", matches, errGlob, entries)
	}
	if data, errRead := os.ReadFile(matches[0]); errRead != nil || !strings.Contains(string(data), want) {
		t.Fatalf("incomplete bytes = %q, %v; want %q", data, errRead, want)
	}
	if names, _ := filepath.Glob(filepath.Join(dir, "*-closed--*.log")); len(names) != 0 {
		t.Fatalf("failed log entered the closed namespace: %v", names)
	}
}

func TestWriteClosedRequestLogRecoversInterruptedAssembly(t *testing.T) {
	if dir := os.Getenv("CPA_TEST_INTERRUPTED_REQUEST_LOG"); dir != "" {
		_, _ = writeClosedRequestLog(dir, "v1-responses-closed--2026-11-24T120000-abcdef12.log", func(file *os.File) error {
			if _, errWrite := file.WriteString("prefix before process exit"); errWrite != nil {
				return errWrite
			}
			os.Exit(17)
			return nil
		})
		return
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestWriteClosedRequestLogRecoversInterruptedAssembly$")
	cmd.Env = append(os.Environ(), "CPA_TEST_INTERRUPTED_REQUEST_LOG="+dir)
	output, errRun := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(errRun, &exit) || exit.ExitCode() != 17 {
		t.Fatalf("child failed to exit during assembly: %v, %s", errRun, output)
	}
	NewFileRequestLogger(true, dir, "", 0)
	assertOnlyIncompleteLog(t, dir, "prefix before process exit")
}

func TestClosedRequestLogFilenameLeavesRoomForErrorAndCollision(t *testing.T) {
	dir := t.TempDir()
	logger := NewFileRequestLogger(true, dir, "", 0)
	requestPath := "/v1beta/models/" + strings.Repeat("界", 90)
	filename := logger.generateErrorFilename(requestPath, "12345678")
	if len(filename)+len("_1000.gz")+archiveCollisionSuffixBytes > 255 || !utf8.ValidString(filename) {
		t.Fatalf("filename exceeds a directory component or splits a rune: %q (%d bytes)", filename, len(filename))
	}
	if incomplete := incompleteLogName(filename); len(incomplete)+len("_1000.gz")+archiveCollisionSuffixBytes > maxLogComponentBytes {
		t.Errorf("incomplete archive collision name exceeds a directory component: %q (%d bytes)", incomplete, len(incomplete)+len("_1000.gz")+archiveCollisionSuffixBytes)
	}
	if !strings.HasPrefix(filename, "error-v1beta-models-") || !strings.Contains(filename, "-closed--") || !strings.HasSuffix(filename, "-12345678.log") {
		t.Fatalf("filename lost identifiers: %q", filename)
	}
	other := logger.generateErrorFilename(requestPath+"another", "12345678")
	if filename == other {
		t.Fatal("truncated paths with different suffixes collided")
	}
	invalidUTF8 := logger.generateFilename("/"+strings.Repeat("\x80", 512), "12345678")
	if !utf8.ValidString(invalidUTF8) || len(invalidUTF8) > 255 {
		t.Fatalf("invalid UTF-8 in a request became an invalid basename: %q", invalidUTF8)
	}
	for i := 0; i < 2; i++ {
		_, err := writeClosedRequestLog(dir, filename, func(f *os.File) error {
			_, errWrite := f.WriteString("record")
			return errWrite
		})
		if err != nil {
			t.Fatalf("publish %d = %v", i, err)
		}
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

func TestClosedRequestLogStartupReplaysReadyStage(t *testing.T) {
	for _, linked := range []string{"", "base", "collision"} {
		t.Run("already-linked-"+linked, func(t *testing.T) {
			dir := t.TempDir()
			const name = "v1-responses-closed--2026-11-24T120000-12345678.log"
			stage := filepath.Join(dir, ".request-log-FIXTURERECOVERY.tmp")
			if err := os.Mkdir(stage, 0700); err != nil {
				t.Fatal(err)
			}
			for file, bytes := range map[string]string{".lock": "", "target": name, "ready": "durable fixture bytes"} {
				if err := os.WriteFile(filepath.Join(stage, file), []byte(bytes), 0600); err != nil {
					t.Fatal(err)
				}
			}
			final := filepath.Join(dir, name)
			if linked == "collision" {
				final = filepath.Join(dir, "v1-responses-closed--2026-11-24T120000_1-12345678.log")
			}
			if linked != "" {
				if err := os.Link(filepath.Join(stage, "ready"), final); err != nil {
					t.Fatal(err)
				}
			}
			NewFileRequestLogger(true, dir, "", 0)
			NewFileRequestLogger(true, dir, "", 0)
			if data, err := os.ReadFile(final); err != nil || string(data) != "durable fixture bytes" {
				t.Errorf("recovered log = %q, %v", data, err)
			}
			if _, err := os.Stat(stage); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("redundant stage remained: %v", err)
			}
			if finals, _ := filepath.Glob(filepath.Join(dir, "*-closed--*.log")); len(finals) != 1 {
				t.Errorf("recovery published duplicate logs: %v", finals)
			}
		})
	}
}

func TestClosedRequestLogStartupLeavesAnActiveStageAlone(t *testing.T) {
	dir := t.TempDir()
	filename := "v1-responses-closed--2026-11-24T120000-12345678.log"
	writing := make(chan string, 1)
	finish := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, errPublish := writeClosedRequestLog(dir, filename, func(file *os.File) error {
			_, errWrite := file.WriteString("active stage")
			writing <- file.Name()
			<-finish
			return errWrite
		})
		done <- errPublish
	}()
	defer func() {
		close(finish)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	select {
	case stage := <-writing:
		NewFileRequestLogger(true, dir, "", 0)
		if data, err := os.ReadFile(stage); err != nil || string(data) != "active stage" {
			t.Fatalf("startup touched live assembly: %q, %v", data, err)
		}
		for _, pattern := range []string{"incomplete-*.log", "*-closed--*.log"} {
			if names, _ := filepath.Glob(filepath.Join(dir, pattern)); len(names) != 0 {
				t.Fatalf("startup published a live assembly: %v", names)
			}
		}
	case err := <-done:
		done <- err
		t.Fatalf("fixture never entered its writer: %v", err)
	}
}
