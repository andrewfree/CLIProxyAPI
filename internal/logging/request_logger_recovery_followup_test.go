package logging

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func TestRequestLogRecoveryPreservesPreviousWriterBeforeFlock(t *testing.T) {
	dir := t.TempDir()
	const filename = "v1-responses-closed--2026-12-03T120000-12345678.log"
	const payload = "old writer response held in memory\x00\xff"
	paused := make(chan string, 1)
	resume := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		// Follow #60 (a4dbacdb): create .lock, then pause exactly before flock.
		stage, err := os.MkdirTemp(dir, requestLogStagePrefix+"*.tmp")
		if err != nil {
			done <- err
			return
		}
		owner, err := os.OpenFile(filepath.Join(stage, ".lock"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			done <- err
			return
		}
		defer func() { _ = owner.Close() }()
		paused <- stage
		<-resume
		if err = lockRequestLogStage(owner); err == nil {
			err = writeRequestLogTarget(stage, filename)
		}
		writing := filepath.Join(stage, "writing")
		if err == nil {
			err = os.WriteFile(writing, []byte(payload), 0600)
		}
		ready := filepath.Join(stage, "ready")
		if err == nil {
			err = os.Rename(writing, ready)
		}
		if err == nil {
			_, err = publishReadyRequestLog(dir, ready, filename, false)
		}
		if err == nil {
			cleanRequestLogStage(owner, stage)
		}
		done <- err
	}()
	select {
	case stage := <-paused:
		status := NewFileRequestLogger(true, dir, "", 0).RequestLogRecoveryStatus()
		if status.UnresolvedStagesAtStartup != 1 {
			t.Errorf("paused previous writer unresolved stages = %d, want 1", status.UnresolvedStagesAtStartup)
		}
		if _, err := os.Stat(stage); err != nil {
			t.Errorf("recovery removed the previous writer's stage before flock: %v", err)
		}
		close(resume)
		if err := <-done; err != nil {
			t.Fatalf("previous writer could not finish after recovery: %v", err)
		}
	case err := <-done:
		t.Fatalf("previous writer did not reach flock: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, filename)); err != nil || string(data) != payload {
		t.Fatalf("previous writer log = %q, %v; want all captured bytes", data, err)
	}
}

func TestRequestLogRecoveryDoesNotOpenLegacyLockWithoutPayload(t *testing.T) {
	dir := t.TempDir()
	stage := filepath.Join(dir, ".request-log-LEGACY.tmp")
	// A directory makes any attempted open for writing fail observably.
	if err := os.MkdirAll(filepath.Join(stage, ".lock"), 0700); err != nil {
		t.Fatal(err)
	}
	logger := log.StandardLogger()
	previousHooks := logger.ReplaceHooks(make(log.LevelHooks))
	previousLevel := logger.GetLevel()
	hook := logtest.NewLocal(logger)
	logger.SetLevel(log.WarnLevel)
	t.Cleanup(func() { logger.ReplaceHooks(previousHooks); logger.SetLevel(previousLevel) })
	if status := recoverRequestLogStages(dir); status.UnresolvedStagesAtStartup != 1 {
		t.Fatalf("unresolved legacy stage count = %d, want 1", status.UnresolvedStagesAtStartup)
	}
	for _, entry := range hook.AllEntries() {
		if entry.Message == "could not open request log stage for recovery" {
			t.Fatal("recovery tried to open a legacy lock before its writer created a payload")
		}
	}
}

func TestRequestLogRecoveryWarnsForUnidentifiedStages(t *testing.T) {
	for _, contents := range []string{"empty", ".lock-initializing", "unknown-part"} {
		t.Run(contents, func(t *testing.T) {
			dir := t.TempDir()
			stage := filepath.Join(dir, ".request-log-UNIDENTIFIED.tmp")
			if err := os.Mkdir(stage, 0700); err != nil {
				t.Fatal(err)
			}
			if contents != "empty" {
				if err := os.WriteFile(filepath.Join(stage, contents), []byte("preserve"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			logger := log.StandardLogger()
			previousHooks := logger.ReplaceHooks(make(log.LevelHooks))
			previousLevel := logger.GetLevel()
			hook := logtest.NewLocal(logger)
			logger.SetLevel(log.WarnLevel)
			t.Cleanup(func() { logger.ReplaceHooks(previousHooks); logger.SetLevel(previousLevel) })
			status := NewFileRequestLogger(true, dir, "", 0).RequestLogRecoveryStatus()
			if status.UnresolvedStagesAtStartup != 1 {
				t.Errorf("unidentified unresolved stages = %d, want 1", status.UnresolvedStagesAtStartup)
			}
			warned := false
			for _, entry := range hook.AllEntries() {
				warned = warned || entry.Level == log.WarnLevel && entry.Data["stage"] == stage
			}
			if !warned {
				t.Error("unresolved stage has no local warning identifying its path")
			}
			if contents != "empty" {
				if data, err := os.ReadFile(filepath.Join(stage, contents)); err != nil || string(data) != "preserve" {
					t.Errorf("unidentified stage contents changed: %q, %v", data, err)
				}
			}
		})
	}
}

func TestRequestLogStageInitializationFailureRemovesOnlyOwnedMetadata(t *testing.T) {
	for _, retainBytes := range []bool{false, true} {
		name := "empty-stage"
		if retainBytes {
			name = "unknown-bytes"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			stage, err := os.MkdirTemp(dir, requestLogStagePrefix+"*.tmp")
			if err != nil {
				t.Fatal(err)
			}
			failure := errors.New("injected lock failure")
			_, err = createRequestLogStageLock(stage, func(*os.File) error {
				if retainBytes {
					if err := os.WriteFile(filepath.Join(stage, "unknown-part"), []byte("captured bytes"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				return failure
			})
			if !errors.Is(err, failure) {
				t.Fatalf("initialization error = %v, want injected failure", err)
			}
			if _, err := os.Stat(filepath.Join(stage, ".lock-initializing")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("failed initializer remains: %v", err)
			}
			if retainBytes {
				if data, err := os.ReadFile(filepath.Join(stage, "unknown-part")); err != nil || string(data) != "captured bytes" {
					t.Fatalf("initialization cleanup lost unknown bytes: %q, %v", data, err)
				}
			} else if _, err := os.Stat(stage); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("failed initialization left an empty stage: %v", err)
			}
		})
	}
}

func TestRequestLogStageInitializationRenameFailurePreservesOtherEntries(t *testing.T) {
	dir := t.TempDir()
	stage, err := os.MkdirTemp(dir, requestLogStagePrefix+"*.tmp")
	if err != nil {
		t.Fatal(err)
	}
	_, err = createRequestLogStageLock(stage, func(owner *os.File) error {
		// A directory blocks publication without replacing or deleting it.
		if err := os.Mkdir(filepath.Join(stage, requestLogStageOwnedLock), 0700); err != nil {
			t.Fatal(err)
		}
		return lockRequestLogStage(owner)
	})
	if err == nil {
		t.Fatal("initialization unexpectedly replaced a directory with its lock")
	}
	if _, err := os.Stat(filepath.Join(stage, ".lock-initializing")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("failed initializer remains: %v", err)
	}
	if info, err := os.Stat(filepath.Join(stage, requestLogStageOwnedLock)); err != nil || !info.IsDir() {
		t.Errorf("initialization cleanup removed an unrelated entry: %v, %v", info, err)
	}
}

func TestRequestLogRecoveryPreservesLegacyMetadataOnlyStages(t *testing.T) {
	for _, target := range []bool{false, true} {
		name := "lock-only"
		if target {
			name = "target-and-lock"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			stage, err := os.MkdirTemp(dir, requestLogStagePrefix+"*.tmp")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(stage, ".lock"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if target {
				if err := writeRequestLogTarget(stage, "legacy.log"); err != nil {
					t.Fatal(err)
				}
			}
			for attempt := 0; attempt < 2; attempt++ {
				status := recoverRequestLogStages(dir)
				if status.UnresolvedStagesAtStartup != 1 {
					t.Errorf("legacy metadata stage count = %d, want 1", status.UnresolvedStagesAtStartup)
				}
			}
			if _, err := os.Stat(filepath.Join(stage, ".lock")); err != nil {
				t.Errorf("legacy lock was removed: %v", err)
			}
			if target {
				if data, err := os.ReadFile(filepath.Join(stage, "target")); err != nil || string(data) != "legacy.log" {
					t.Errorf("legacy target was modified: %q, %v", data, err)
				}
			}
		})
	}
}

func TestIncompleteRequestLogArchiveCollisionNameFits(t *testing.T) {
	dir := t.TempDir()
	logger := NewFileRequestLogger(true, dir, "", 0)
	filename := incompleteLogName(logger.generateErrorFilename("/v1beta/models/"+strings.Repeat("x", 400), "ffff0000"))
	archiveName := strings.TrimSuffix(filename, "-ffff0000.log") + "_1000-ffff0000.log.gz.sha256-" + strings.Repeat("a", 64)
	if len(archiveName) > maxLogComponentBytes {
		t.Fatalf("incomplete archive collision name = %d bytes, want <= %d: %q", len(archiveName), maxLogComponentBytes, archiveName)
	}
	if err := os.WriteFile(filepath.Join(dir, archiveName), []byte("archived bytes"), 0600); err != nil {
		t.Fatalf("full archive collision name is not usable: %v", err)
	}
}

func TestIncompleteLongRequestLogRetainsTimestampAndID(t *testing.T) {
	for _, recovery := range []bool{false, true} {
		name := "write-failure"
		if recovery {
			name = "interrupted-stage"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			logger := NewFileRequestLogger(true, dir, "", 0)
			filename := logger.generateErrorFilename("/v1beta/models/"+strings.Repeat("界", 240), "ffff0000")
			suffix := strings.Replace(filename[strings.Index(filename, closedLogMarker):], closedLogMarker, "-capture--", 1)
			payload := []byte("captured prefix\x00\xff\nwith all bytes retained")
			if recovery {
				stage := filepath.Join(dir, ".request-log-LONGNAME.tmp")
				if err := os.Mkdir(stage, 0700); err != nil {
					t.Fatal(err)
				}
				for file, content := range map[string][]byte{".lock": nil, "target": []byte(filename), "writing": payload} {
					if err := os.WriteFile(filepath.Join(stage, file), content, 0600); err != nil {
						t.Fatal(err)
					}
				}
				recoverRequestLogStages(dir)
			} else {
				failure := errors.New("injected write failure")
				_, err := writeClosedRequestLog(dir, filename, func(file *os.File) error {
					if _, errWrite := file.Write(payload); errWrite != nil {
						return errWrite
					}
					return failure
				})
				if !errors.Is(err, failure) {
					t.Fatalf("write failure = %v, want injected error", err)
				}
			}
			paths, err := filepath.Glob(filepath.Join(dir, "incomplete-*.log"))
			if err != nil || len(paths) != 1 {
				t.Fatalf("incomplete logs = %v, %v", paths, err)
			}
			retained := filepath.Base(paths[0])
			if !strings.HasSuffix(retained, suffix) {
				t.Errorf("incomplete log lost timestamp or request ID: %q, want suffix %q", retained, suffix)
			}
			if !utf8.ValidString(retained) || len(retained)+len(".gz")+archiveCollisionSuffixBytes > maxLogComponentBytes {
				t.Errorf("incomplete archive name exceeds component budget or splits a rune: %q", retained)
			}
			if data, err := os.ReadFile(paths[0]); err != nil || !bytes.Equal(data, payload) {
				t.Fatalf("retained bytes = %q, %v; want %q", data, err, payload)
			}
		})
	}
}

func TestRequestLogRecoveryReclaimsOwnedMetadataOnlyStages(t *testing.T) {
	for _, target := range []bool{false, true} {
		name := "lock-only"
		if target {
			name = "target-and-lock"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			stage := filepath.Join(dir, ".request-log-METADATA.tmp")
			if err := os.Mkdir(stage, 0700); err != nil {
				t.Fatal(err)
			}
			owner, err := createRequestLogStageLock(stage, lockRequestLogStage)
			if err != nil {
				t.Fatal(err)
			}
			if err := owner.Close(); err != nil {
				t.Fatal(err)
			}
			if target {
				if err := writeRequestLogTarget(stage, "v1-responses-closed--2026-12-03T120000-12345678.log"); err != nil {
					t.Fatal(err)
				}
			}
			for attempt := 0; attempt < 2; attempt++ {
				if status := recoverRequestLogStages(dir); status.RetainedSpoolsAtStartup != 0 || status.UnresolvedStagesAtStartup != 0 {
					spools, stages := status.RetainedSpoolsAtStartup, status.UnresolvedStagesAtStartup
					t.Errorf("recovery %d counts = (%d, %d), want (0, 0)", attempt, spools, stages)
				}
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
				t.Fatalf("metadata-only stage was not reclaimed: %v, %v", entries, err)
			}
		})
	}
}

func TestRequestLogRecoveryCannotClaimInitializingWriter(t *testing.T) {
	dir := t.TempDir()
	stage := filepath.Join(dir, ".request-log-INITIALIZING.tmp")
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	owner, err := createRequestLogStageLock(stage, func(file *os.File) error {
		// Pause at the exact create-before-flock window from the finding.
		if status := recoverRequestLogStages(dir); status.RetainedSpoolsAtStartup != 0 || status.UnresolvedStagesAtStartup != 1 {
			spools, stages := status.RetainedSpoolsAtStartup, status.UnresolvedStagesAtStartup
			t.Errorf("initialization recovery counts = (%d, %d), want (0, 1)", spools, stages)
		}
		if _, errStat := os.Stat(filepath.Join(stage, requestLogStageOwnedLock)); !errors.Is(errStat, os.ErrNotExist) {
			t.Errorf("recovery lock was published before writer ownership: %v", errStat)
		}
		return lockRequestLogStage(file)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Close() }()
	// The published lock still belongs to the writer while no data exists yet.
	if status := recoverRequestLogStages(dir); status.RetainedSpoolsAtStartup != 0 || status.UnresolvedStagesAtStartup != 1 {
		spools, stages := status.RetainedSpoolsAtStartup, status.UnresolvedStagesAtStartup
		t.Errorf("active recovery counts = (%d, %d), want (0, 1)", spools, stages)
	}
	if _, err := os.Stat(stage); err != nil {
		t.Fatalf("recovery removed an owned metadata-only stage: %v", err)
	}
	const filename = "v1-responses-closed--2026-12-03T120000-12345678.log"
	if err := writeRequestLogTarget(stage, filename); err != nil {
		t.Fatal(err)
	}
	payload := []byte("all bytes after initial lock contention\x00\xff")
	if err := os.WriteFile(filepath.Join(stage, "writing"), payload, 0600); err != nil {
		t.Fatal(err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	if status := recoverRequestLogStages(dir); status.RetainedSpoolsAtStartup != 0 || status.UnresolvedStagesAtStartup != 0 {
		spools, stages := status.RetainedSpoolsAtStartup, status.UnresolvedStagesAtStartup
		t.Errorf("completed recovery counts = (%d, %d), want (0, 0)", spools, stages)
	}
	assertOnlyIncompleteLog(t, dir, string(payload))
	if _, err := os.Stat(stage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("completed recovery left stage metadata: %v", err)
	}
}

func TestRequestLogRecoveryPreservesUnrecognizedStageContents(t *testing.T) {
	for _, lockName := range []string{".lock", requestLogStageOwnedLock} {
		t.Run(lockName, func(t *testing.T) {
			dir := t.TempDir()
			stage := filepath.Join(dir, ".request-log-UNRECOGNIZED.tmp")
			if err := os.Mkdir(stage, 0700); err != nil {
				t.Fatal(err)
			}
			for file, content := range map[string]string{lockName: "", "target": "recovered.log", "unknown-part": "captured bytes"} {
				if err := os.WriteFile(filepath.Join(stage, file), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if status := recoverRequestLogStages(dir); status.RetainedSpoolsAtStartup != 0 || status.UnresolvedStagesAtStartup != 1 {
				t.Errorf("unrecognized stage status = %+v, want one unresolved stage", status)
			}
			if data, err := os.ReadFile(filepath.Join(stage, "unknown-part")); err != nil || string(data) != "captured bytes" {
				t.Fatalf("unrecognized bytes were modified: %q, %v", data, err)
			}
			if data, err := os.ReadFile(filepath.Join(stage, "target")); err != nil || string(data) != "recovered.log" {
				t.Fatalf("unrecognized stage lost recovery metadata: %q, %v", data, err)
			}
		})
	}
}

func TestRequestLogRecoveryCountsRetainedSpoolsAndLegacyStage(t *testing.T) {
	dir := t.TempDir()
	names := []string{"request-body-FIXTURE.tmp", "response-body-FIXTURE.tmp", "request-log-parts-FIXTURE", ".request-log-LEGACY.tmp"}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("retained bytes"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if status := recoverRequestLogStages(dir); status.RetainedSpoolsAtStartup != 3 || status.UnresolvedStagesAtStartup != 1 {
		spools, stages := status.RetainedSpoolsAtStartup, status.UnresolvedStagesAtStartup
		t.Errorf("retained counts = (%d, %d), want (3, 1)", spools, stages)
	}
	for _, name := range names {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(data) != "retained bytes" {
			t.Errorf("retained %s = %q, %v", name, data, err)
		}
	}
}
