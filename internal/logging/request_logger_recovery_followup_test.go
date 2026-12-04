package logging

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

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

func TestRequestLogRecoveryReclaimsMetadataOnlyStages(t *testing.T) {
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
			if err := os.WriteFile(filepath.Join(stage, ".lock"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if target {
				if err := writeRequestLogTarget(stage, "v1-responses-closed--2026-12-03T120000-12345678.log"); err != nil {
					t.Fatal(err)
				}
			}
			for attempt := 0; attempt < 2; attempt++ {
				if spools, stages := recoverRequestLogStages(dir); spools != 0 || stages != 0 {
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
		if spools, stages := recoverRequestLogStages(dir); spools != 0 || stages != 1 {
			t.Errorf("initialization recovery counts = (%d, %d), want (0, 1)", spools, stages)
		}
		if _, errStat := os.Stat(filepath.Join(stage, ".lock")); !errors.Is(errStat, os.ErrNotExist) {
			t.Errorf("recovery lock was published before writer ownership: %v", errStat)
		}
		return lockRequestLogStage(file)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Close() }()
	// The published lock still belongs to the writer while no data exists yet.
	if spools, stages := recoverRequestLogStages(dir); spools != 0 || stages != 1 {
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
	if spools, stages := recoverRequestLogStages(dir); spools != 0 || stages != 0 {
		t.Errorf("completed recovery counts = (%d, %d), want (0, 0)", spools, stages)
	}
	assertOnlyIncompleteLog(t, dir, string(payload))
	if _, err := os.Stat(stage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("completed recovery left stage metadata: %v", err)
	}
}

func TestRequestLogRecoveryPreservesUnrecognizedStageContents(t *testing.T) {
	dir := t.TempDir()
	stage := filepath.Join(dir, ".request-log-UNRECOGNIZED.tmp")
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	for file, content := range map[string]string{".lock": "", "target": "recovered.log", "unknown-part": "captured bytes"} {
		if err := os.WriteFile(filepath.Join(stage, file), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if spools, stages := recoverRequestLogStages(dir); spools != 0 || stages != 1 {
		t.Errorf("unrecognized stage counts = (%d, %d), want (0, 1)", spools, stages)
	}
	if data, err := os.ReadFile(filepath.Join(stage, "unknown-part")); err != nil || string(data) != "captured bytes" {
		t.Fatalf("unrecognized bytes were modified: %q, %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(stage, "target")); err != nil || string(data) != "recovered.log" {
		t.Fatalf("unrecognized stage lost recovery metadata: %q, %v", data, err)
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
	if spools, stages := recoverRequestLogStages(dir); spools != 3 || stages != 1 {
		t.Errorf("retained counts = (%d, %d), want (3, 1)", spools, stages)
	}
	for _, name := range names {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(data) != "retained bytes" {
			t.Errorf("retained %s = %q, %v", name, data, err)
		}
	}
}
