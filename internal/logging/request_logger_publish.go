package logging

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	log "github.com/sirupsen/logrus"
)

const (
	maxLogComponentBytes        = 255
	archiveCollisionSuffixBytes = len(".sha256-") + 64
	requestLogStagePrefix       = ".request-log-"
	requestLogStageOwnedLock    = ".lock-v2"
	closedLogMarker             = "-closed--"
	captureLogMarker            = "-capture--"
)

func validRequestLogName(name string) bool {
	return strings.HasSuffix(name, ".log") && filepath.Base(name) == name &&
		!strings.ContainsAny(name, "/\\\x00") && !strings.Contains(name, "..")
}

func incompleteLogName(name string) string {
	return "incomplete-" + strings.Replace(name, closedLogMarker, captureLogMarker, 1)
}

// writeClosedRequestLog writes in a private staging directory. A durable ready
// file means assembly finished and its data was synced before publication.
func writeClosedRequestLog(dir, filename string, writeLog func(*os.File) error) (string, error) {
	if !validRequestLogName(filename) {
		return "", fmt.Errorf("invalid log filename: %q", filename)
	}

	stageDir, errStage := os.MkdirTemp(dir, requestLogStagePrefix+"*.tmp")
	if errStage != nil {
		return "", fmt.Errorf("failed to stage request log: %w", errStage)
	}
	owner, errOwner := createRequestLogStageLock(stageDir, lockRequestLogStage)
	if errOwner != nil {
		return "", errOwner
	}
	defer func() { _ = owner.Close() }()

	writing := filepath.Join(stageDir, "writing")
	if errTarget := writeRequestLogTarget(stageDir, filename); errTarget != nil {
		return "", fmt.Errorf("failed to record request log target: %w", errTarget)
	}
	file, errOpen := os.OpenFile(writing, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if errOpen != nil {
		return "", fmt.Errorf("failed to open staged request log: %w", errOpen)
	}
	defer func() { _ = file.Close() }()
	stageSyncErr := errors.Join(syncRequestLogDirectory(stageDir), syncRequestLogDirectory(dir))
	writeErr := writeLog(file)
	syncErr := file.Sync()
	closeErr := file.Close()
	if errCapture := errors.Join(stageSyncErr, writeErr, syncErr, closeErr); errCapture != nil {
		errCapture = fmt.Errorf("failed to write, sync or close request log: %w", errCapture)
		return "", retainIncompleteRequestLog(owner, dir, stageDir, writing, filename, errCapture)
	}

	ready := filepath.Join(stageDir, "ready")
	if errRename := os.Rename(writing, ready); errRename != nil {
		return "", retainIncompleteRequestLog(owner, dir, stageDir, writing, filename, errRename)
	}
	if errSync := syncRequestLogDirectory(stageDir); errSync != nil {
		return "", fmt.Errorf("failed to sync ready request log stage %s: %w", stageDir, errSync)
	}

	published, errPublish := publishReadyRequestLog(dir, ready, filename, false)
	if errPublish != nil {
		if published == "" {
			return "", retainIncompleteRequestLog(owner, dir, stageDir, ready, filename, errPublish)
		}
		return "", fmt.Errorf("publication of %s was not confirmed; keeping %s: %w", published, ready, errPublish)
	}
	cleanRequestLogStage(owner, stageDir)
	return published, nil
}

func createRequestLogStageLock(stage string, acquireLock func(*os.File) error) (*os.File, error) {
	initializing := filepath.Join(stage, ".lock-initializing")
	owner, errOpen := openRequestLogStageLock(initializing)
	if errOpen != nil {
		return nil, fmt.Errorf("failed to create request log stage lock: %w", errOpen)
	}
	if errLock := acquireLock(owner); errLock != nil {
		_ = owner.Close()
		removeInitializingRequestLogStage(stage, initializing)
		return nil, fmt.Errorf("failed to lock request log stage: %w", errLock)
	}
	// Recovery may inspect the stage as soon as MkdirTemp returns. Publish its
	// versioned lock only after ownership is secured. Older writers publish .lock
	// before flock, so its presence alone cannot authorize metadata-only cleanup.
	if errRename := os.Rename(initializing, filepath.Join(stage, requestLogStageOwnedLock)); errRename != nil {
		_ = owner.Close()
		removeInitializingRequestLogStage(stage, initializing)
		return nil, fmt.Errorf("failed to publish request log stage lock: %w", errRename)
	}
	return owner, nil
}

func removeInitializingRequestLogStage(stage, initializing string) {
	// Remove only this writer's initializer and an empty directory, never bytes
	// another process may have left alongside it.
	if errRemove := os.Remove(initializing); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
		log.WithError(errRemove).WithField("stage", stage).Warn("failed to remove request log stage initializer")
	}
	if errRemove := os.Remove(stage); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
		log.WithError(errRemove).WithField("stage", stage).Warn("failed to remove empty request log stage")
	}
}

func writeRequestLogTarget(dir, target string) error {
	file, errOpen := os.OpenFile(filepath.Join(dir, "target"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errOpen != nil {
		return errOpen
	}
	_, errWrite := file.WriteString(target)
	return errors.Join(errWrite, file.Sync(), file.Close())
}

func publishReadyRequestLog(dir, ready, filename string, recovering bool) (string, error) {
	base := strings.TrimSuffix(filename, ".log")
	idIndex := strings.LastIndex(base, "-")
	candidate := func(seq int) string {
		name := filename
		if seq > 0 && idIndex > 0 {
			name = fmt.Sprintf("%s_%d%s.log", base[:idIndex], seq, base[idIndex:])
		} else if seq > 0 {
			name = fmt.Sprintf("%s_%d.log", base, seq)
		}
		return filepath.Join(dir, name)
	}
	if recovering {
		// A previous publish may have used a collision suffix whose earlier
		// candidates no longer exist. Find its inode before taking a new name.
		info, errStat := os.Stat(ready)
		if errStat != nil {
			return "", errStat
		}
		for seq := 0; seq <= 1000; seq++ {
			path := candidate(seq)
			if existing, errLookup := os.Lstat(path); errLookup == nil && os.SameFile(info, existing) {
				return confirmRequestLogLink(dir, ready, path)
			} else if errLookup != nil && !errors.Is(errLookup, os.ErrNotExist) {
				return "", fmt.Errorf("failed to inspect request log candidate: %w", errLookup)
			}
		}
	}

	for seq := 0; seq <= 1000; seq++ {
		path := candidate(seq)
		if errLink := os.Link(ready, path); errLink == nil {
			return confirmRequestLogLink(dir, ready, path)
		} else if !errors.Is(errLink, os.ErrExist) {
			return "", fmt.Errorf("failed to publish request log: %w", errLink)
		}
	}
	return "", fmt.Errorf("too many conflicting log files for %s", filename)
}

func confirmRequestLogLink(dir, ready, final string) (string, error) {
	if errSync := syncRequestLogDirectory(dir); errSync != nil {
		return final, fmt.Errorf("failed to sync published link: %w", errSync)
	}
	if errRemove := os.Remove(ready); errRemove != nil {
		return final, fmt.Errorf("failed to release durable request log stage: %w", errRemove)
	}
	return final, nil
}

func retainIncompleteRequestLog(owner *os.File, dir, stage, source, filename string, failure error) error {
	token := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(stage), requestLogStagePrefix), ".tmp")
	stem := filepath.Base(strings.TrimSuffix(incompleteLogName(filename), ".log"))
	stem = strings.TrimPrefix(stem, "incomplete-")
	prefix := "incomplete-" + shortenLogComponent(token, 32) + "-"
	limit := maxLogComponentBytes - len(prefix) - len(".log.gz") - archiveCollisionSuffixBytes
	suffix := ""
	if route, metadata, found := strings.Cut(stem, captureLogMarker); found && len(captureLogMarker)+len(metadata)+1+2*shortLogHashBytes <= limit {
		// Keep the timestamp and request ID available for metadata parsing and
		// lookup. Only the route can be shortened without losing those fields.
		suffix = captureLogMarker + metadata
		stem = route
	}
	name := prefix + shortenLogComponent(stem, limit-len(suffix)) + suffix + ".log"
	retained := filepath.Join(dir, name)
	if _, errStat := os.Lstat(retained); !errors.Is(errStat, os.ErrNotExist) {
		return fmt.Errorf("%w; kept request log stage %s because %s is unavailable", failure, source, retained)
	}
	// Each stage owns this random name, including during recovery under its lock.
	if errRename := os.Rename(source, retained); errRename != nil {
		return fmt.Errorf("%w; left request log stage %s: %w", failure, source, errRename)
	}
	errSync := errors.Join(syncRequestLogDirectory(dir), syncRequestLogDirectory(stage))
	if errSync != nil {
		return fmt.Errorf("%w; incomplete request log at %s was not synced: %w", failure, retained, errSync)
	}
	cleanRequestLogStage(owner, stage)
	return fmt.Errorf("%w; retained incomplete request log at %s", failure, retained)
}

func cleanRequestLogStage(owner *os.File, stage string) {
	for _, name := range []string{"target", ".lock", requestLogStageOwnedLock, ""} {
		if name == ".lock" {
			_ = owner.Close()
		}
		if errRemove := os.Remove(filepath.Join(stage, name)); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
			log.WithError(errRemove).WithField("stage", stage).Warn("failed to remove empty request log stage")
		}
	}
}

func recoverRequestLogStages(dir string) RequestLogRecoveryStatus {
	var status RequestLogRecoveryStatus
	entries, errRead := os.ReadDir(dir)
	if errRead != nil {
		if !errors.Is(errRead, os.ErrNotExist) {
			status.ScanFailedAtStartup = true
			log.WithError(errRead).WithField("directory", dir).Warn("failed to inspect request log stages")
		}
		return status
	}
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case strings.HasPrefix(name, requestLogStagePrefix) && strings.HasSuffix(name, ".tmp"):
			stage := filepath.Join(dir, name)
			if entry.IsDir() {
				recoverRequestLogStage(dir, stage)
			} else if entry.Type().IsRegular() {
				log.WithField("stage", stage).Warn("unidentified request log stage from an older writer; preserving it for inspection")
			}
			if _, errStat := os.Lstat(stage); !errors.Is(errStat, os.ErrNotExist) {
				status.UnresolvedStagesAtStartup++
				log.WithField("stage", stage).Warn("unresolved request log stage at startup; preserving it for inspection")
			}
		case strings.HasPrefix(name, "request-log-parts-"),
			strings.HasPrefix(name, "request-body-") && strings.HasSuffix(name, ".tmp"),
			strings.HasPrefix(name, "response-body-") && strings.HasSuffix(name, ".tmp"):
			status.RetainedSpoolsAtStartup++
		}
	}
	if status.RetainedSpoolsAtStartup > 0 {
		log.WithFields(log.Fields{"directory": dir, "count": status.RetainedSpoolsAtStartup}).Warn("request log body spools found at startup; preserving them for inspection")
	}
	return status
}

func recoverRequestLogStage(dir, stage string) {
	ready := filepath.Join(stage, "ready")
	writing := filepath.Join(stage, "writing")
	lockName := requestLogStageOwnedLock
	owner, errOpen := os.OpenFile(filepath.Join(stage, lockName), os.O_RDWR, 0600)
	if errors.Is(errOpen, os.ErrNotExist) {
		// A #60 writer can be about to take its nonblocking flock. Wait
		// for evidence it has acquired ownership before trying its lock.
		if !isRegularRequestLogStageFile(ready) && !isRegularRequestLogStageFile(writing) {
			return
		}
		lockName = ".lock"
		owner, errOpen = os.OpenFile(filepath.Join(stage, lockName), os.O_RDWR, 0600)
	}
	if errOpen != nil {
		if !errors.Is(errOpen, os.ErrNotExist) {
			log.WithError(errOpen).WithField("stage", stage).Warn("could not open request log stage for recovery")
		}
		return
	}
	defer func() { _ = owner.Close() }()
	if errLock := lockRequestLogStage(owner); errLock != nil {
		return
	}
	target, errTarget := os.ReadFile(filepath.Join(stage, "target"))
	filename := string(target)
	if !validRequestLogName(filename) {
		filename = "recovered.log"
	}
	if info, errStat := os.Lstat(ready); errStat == nil && info.Mode().IsRegular() {
		if errTarget == nil && validRequestLogName(string(target)) {
			if errSync := syncRequestLogDirectory(stage); errSync != nil {
				log.WithError(errSync).WithField("stage", stage).Warn("failed to sync a ready request log stage")
				return
			}
			path, errPublish := publishReadyRequestLog(dir, ready, filename, true)
			if errPublish == nil {
				cleanRequestLogStage(owner, stage)
				log.WithField("path", path).Warn("recovered a ready request log at startup")
			} else if path == "" {
				log.WithError(retainIncompleteRequestLog(owner, dir, stage, ready, filename, errPublish)).
					Warn("could not publish recovered request log")
			} else {
				log.WithError(errPublish).WithField("stage", stage).Warn("failed to sync recovered request log")
			}
			return
		}
		writing = ready
	}
	if info, errStat := os.Lstat(writing); errStat == nil && info.Mode().IsRegular() {
		log.WithError(retainIncompleteRequestLog(owner, dir, stage, writing, filename, errors.New("interrupted request log assembly"))).
			Warn("found an incomplete request log at startup")
		return
	}
	if lockName != requestLogStageOwnedLock {
		// Only the v2 handshake authorizes metadata-only cleanup.
		return
	}
	entries, errRead := os.ReadDir(stage)
	if errRead != nil {
		log.WithError(errRead).WithField("stage", stage).Warn("could not inspect request log stage metadata")
		return
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || entry.Name() != requestLogStageOwnedLock && entry.Name() != "target" {
			return
		}
	}
	cleanRequestLogStage(owner, stage)
}

func isRegularRequestLogStageFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}
