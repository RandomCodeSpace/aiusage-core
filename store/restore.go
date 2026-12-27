package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// PreparedRestore holds a verified staging copy. Cleanup removes only that copy.
type PreparedRestore struct {
	SourcePath   string       `json:"source_path"`
	StagePath    string       `json:"stage_path"`
	SnapshotTime time.Time    `json:"snapshot_time"`
	Verification Verification `json:"verification"`
}

// Cleanup removes the staging database and any transient sidecars.
func (p *PreparedRestore) Cleanup() {
	if p != nil && p.StagePath != "" {
		removeBackupPartial(p.StagePath)
	}
}

// RestoreResult reports the result of applying a prepared full snapshot.
type RestoreResult struct {
	SourcePath            string       `json:"source_path"`
	TargetPath            string       `json:"target_path"`
	SafetyBackupPath      string       `json:"safety_backup_path,omitempty"`
	CorruptQuarantinePath string       `json:"corrupt_quarantine_path,omitempty"`
	SnapshotTime          time.Time    `json:"snapshot_time"`
	Verification          Verification `json:"verification"`
	TargetUsable          bool         `json:"target_usable"`
	RolledBack            bool         `json:"rolled_back"`
	EventsMayBeAbsent     bool         `json:"events_may_be_absent"`
}

// PrepareRestore migrates and repairs a staging copy without changing the backup or target.
func PrepareRestore(ctx context.Context, backupPath, targetPath string) (*PreparedRestore, error) {
	backupAbsolute, targetAbsolute, info, err := transferPaths(backupPath, targetPath, true)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(targetAbsolute), 0o700); err != nil {
		return nil, fmt.Errorf("store: create restore target directory %s: %w", filepath.Dir(targetAbsolute), err)
	}

	stage, err := tempPath(filepath.Dir(targetAbsolute), ".restore-stage-*.db")
	if err != nil {
		return nil, err
	}
	plan := &PreparedRestore{
		SourcePath:   backupAbsolute,
		StagePath:    stage,
		SnapshotTime: info.ModTime().UTC(),
	}
	failed := true
	defer func() {
		if failed {
			plan.Cleanup()
		}
	}()

	copied, err := Backup(ctx, backupAbsolute, stage)
	if err != nil {
		return nil, fmt.Errorf("store: stage restore input %s: %w", backupAbsolute, err)
	}
	if copied.SchemaVersion > SchemaVersion {
		return nil, fmt.Errorf("%w: restore input %s records schema v%d, this binary's is v%d",
			ErrSchemaNewer, backupAbsolute, copied.SchemaVersion, SchemaVersion)
	}
	if copied.SchemaVersion < 1 {
		return nil, fmt.Errorf("store: restore input %s has no recognized aiusage schema", backupAbsolute)
	}
	// Backup has already verified the staged file. Recheck it after any repair.
	if copied.State == VerificationOK {
		plan.Verification = copied.Verification
		failed = false
		return plan, nil
	}
	if err := makePreparedStageCurrent(ctx, plan, copied.SchemaVersion); err != nil {
		return nil, err
	}
	verification, err := Verify(ctx, stage)
	if err != nil {
		return nil, fmt.Errorf("store: verify prepared restore %s: %w", stage, err)
	}
	if verification.State != VerificationOK {
		return nil, fmt.Errorf("store: prepared restore is %s: %s", verification.State, verification.Reason)
	}
	plan.Verification = verification
	failed = false
	return plan, nil
}

func makePreparedStageCurrent(ctx context.Context, plan *PreparedRestore, version int) error {
	db, err := openRecovery(ctx, plan.StagePath, "rw")
	if err != nil {
		return err
	}
	if err := ensureSchema(ctx, db, plan.StagePath); err != nil {
		if version < SchemaVersion {
			err = migrationFailure(ctx, db, plan.StagePath, plan.SourcePath, err)
		}
		db.Close()
		return err
	}
	ledger := &Ledger{Reader: &Reader{db: db, path: plan.StagePath}}
	if _, err := ledger.EnsureRollup(ctx); err != nil {
		ledger.Close()
		return fmt.Errorf("store: repair staged restore rollup: %w", err)
	}
	if err := ledger.Close(); err != nil {
		return fmt.Errorf("store: close prepared restore %s: %w", plan.StagePath, err)
	}
	return nil
}

// ApplyRestore replaces the target through SQLite's Online Backup API. The
// caller must stop collection and hold the collection lock for the whole call.
func ApplyRestore(ctx context.Context, plan *PreparedRestore, targetPath string, replace bool) (RestoreResult, error) {
	return applyRestore(ctx, plan, targetPath, replace, restoreHooks{})
}

type restoreHooks struct {
	transfer   func(context.Context, string, string) error
	postVerify func(context.Context, string) (Verification, error)
}

func applyRestore(ctx context.Context, plan *PreparedRestore, targetPath string, replace bool, hooks restoreHooks) (RestoreResult, error) {
	result := RestoreResult{EventsMayBeAbsent: true}
	if plan == nil || plan.StagePath == "" {
		return result, fmt.Errorf("store: restore plan is missing")
	}
	targetAbsolute, err := filepath.Abs(targetPath)
	if err != nil {
		return result, fmt.Errorf("store: resolve restore target %s: %w", targetPath, err)
	}
	result.SourcePath = plan.SourcePath
	result.TargetPath = targetAbsolute
	result.SnapshotTime = plan.SnapshotTime

	stageVerification, err := Verify(ctx, plan.StagePath)
	if err != nil {
		return result, fmt.Errorf("store: reverify restore staging database: %w", err)
	}
	if stageVerification.State != VerificationOK || stageVerification.SchemaVersion != SchemaVersion {
		return result, fmt.Errorf("store: restore staging database changed after preparation: %s", stageVerification.Reason)
	}

	targetInfo, statErr := os.Stat(targetAbsolute)
	targetExists := statErr == nil
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return result, fmt.Errorf("store: inspect restore target %s: %w", targetAbsolute, statErr)
	}
	if targetExists && !targetInfo.Mode().IsRegular() {
		return result, fmt.Errorf("store: restore target is not a regular file: %s", targetAbsolute)
	}
	if targetExists && !replace {
		return result, fmt.Errorf("store: restore target exists; pass --replace to replace %s", targetAbsolute)
	}

	if targetExists {
		liveVerification, verifyErr := Verify(ctx, targetAbsolute)
		if verifyErr != nil {
			return result, fmt.Errorf("store: verify live target before restore: %w", verifyErr)
		}
		if liveVerification.State == VerificationCorrupt {
			quarantined, quarantineErr := Quarantine(ctx, targetAbsolute)
			if quarantineErr != nil {
				return result, fmt.Errorf("store: quarantine corrupt target before restore: %w", quarantineErr)
			}
			result.CorruptQuarantinePath = quarantined.QuarantinePath
		} else {
			safetyPath, pathErr := nextSafetyBackupPath(targetAbsolute, liveVerification.SchemaVersion, time.Now().UTC())
			if pathErr != nil {
				result.TargetUsable = liveVerification.Compatible
				return result, fmt.Errorf("store: inspect safety backup path: %w", pathErr)
			}
			safety, backupErr := Backup(ctx, targetAbsolute, safetyPath)
			if backupErr != nil {
				result.TargetUsable = liveVerification.Compatible
				return result, fmt.Errorf("store: pre-restore safety backup failed; live target was not changed: %w", backupErr)
			}
			result.SafetyBackupPath = safety.Path
		}
	}

	if hooks.transfer == nil {
		hooks.transfer = restoreOnline
	}
	if hooks.postVerify == nil {
		hooks.postVerify = Verify
	}
	var v Verification
	if err = hooks.transfer(ctx, plan.StagePath, targetAbsolute); err != nil {
		err = fmt.Errorf("store: copy prepared restore into target: %w", err)
	} else if err = makeBackupStandalone(ctx, targetAbsolute); err == nil {
		if v, err = hooks.postVerify(ctx, targetAbsolute); err != nil {
			err = fmt.Errorf("store: post-restore verification failed: %w", err)
		} else if v.State != VerificationOK {
			err = fmt.Errorf("store: post-restore verification is %s: %s", v.State, v.Reason)
		} else {
			err = representativeRestoreReads(ctx, targetAbsolute)
		}
	}
	if err != nil {
		return failAppliedRestore(ctx, result, targetAbsolute, targetExists, result.CorruptQuarantinePath, err)
	}
	result.Verification, result.TargetUsable = v, true
	return result, nil
}

func nextSafetyBackupPath(target string, version int, now time.Time) (string, error) {

	label := "unknown"
	if version > 0 {
		label = fmt.Sprint(version)
	}
	return uniquePath(target, "backups", "pre-restore-v"+label, ".db", now)
}

func representativeRestoreReads(ctx context.Context, path string) error {
	reader, err := OpenReadOnly(path)
	if err != nil {
		return fmt.Errorf("store: reopen restored target: %w", err)
	}
	defer reader.Close()
	if _, err := reader.SummarizeRollup(ctx, Filter{}); err != nil {
		return fmt.Errorf("store: read restored summary: %w", err)
	}
	if _, err := reader.ListEvents(ctx, Filter{}, WithKeyset(0, 1)); err != nil {
		return fmt.Errorf("store: read restored export projection: %w", err)
	}
	return nil
}

func assessFailedRestore(ctx context.Context, result RestoreResult, target string, targetExisted bool, cause error) (RestoreResult, error) {
	if !targetExisted {
		removeBackupPartial(target)
		return result, cause
	}
	verification, err := Verify(ctx, target)
	if err == nil && verification.Compatible && (verification.State == VerificationOK || verification.State == VerificationRepairable) {
		result.TargetUsable = true
		result.Verification = verification
	}
	return result, cause
}

func failAppliedRestore(ctx context.Context, result RestoreResult, target string, targetExisted bool, corruptQuarantine string, cause error) (RestoreResult, error) {
	if corruptQuarantine == "" {
		return rollbackFailedRestore(ctx, result, target, targetExisted, cause)
	}
	if err := restoreQuarantinedBundle(target, corruptQuarantine); err != nil {
		return result, fmt.Errorf("%v; restoring the original corrupt SQLite bundle from %s also failed: %w", cause, corruptQuarantine, err)
	}
	result.CorruptQuarantinePath = ""
	return result, fmt.Errorf("%v; restored the original corrupt SQLite bundle and left collection stopped", cause)
}

func restoreQuarantinedBundle(target, quarantinePath string) error {
	originals, err := bundlePaths(target, quarantinePath)
	if err != nil {
		return err
	}
	if len(originals) == 0 {
		return fmt.Errorf("quarantine %s contains no SQLite bundle", quarantinePath)
	}
	removeBackupPartial(target)
	if err := rollbackQuarantineMoves(originals, quarantinePath, os.Rename); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(target))
}

func rollbackFailedRestore(ctx context.Context, result RestoreResult, target string, targetExisted bool, cause error) (RestoreResult, error) {
	if result.SafetyBackupPath == "" {
		return assessFailedRestore(ctx, result, target, targetExisted, cause)
	}
	if err := restoreOnline(ctx, result.SafetyBackupPath, target); err != nil {
		return result, fmt.Errorf("%v; rollback from safety backup %s also failed: %w", cause, result.SafetyBackupPath, err)
	}
	if err := makeBackupStandalone(ctx, target); err != nil {
		return result, fmt.Errorf("%v; safety backup was copied back but could not be finalized: %w", cause, err)
	}
	verification, err := Verify(ctx, target)
	if err != nil || !verification.Compatible || (verification.State != VerificationOK && verification.State != VerificationRepairable) {
		if err == nil {
			err = verification.StateError()
		}
		return result, fmt.Errorf("%v; rollback from safety backup did not produce a usable target: %w", cause, err)
	}
	result.TargetUsable = true
	result.RolledBack = true
	result.Verification = verification
	return result, fmt.Errorf("%v; restored the verified safety backup %s", cause, result.SafetyBackupPath)
}

// QuarantineResult identifies the preserved bundle and its verified replacement.
type QuarantineResult struct {
	TargetPath                    string       `json:"target_path"`
	QuarantinePath                string       `json:"quarantine_path"`
	Verification                  Verification `json:"verification"`
	TargetUsable                  bool         `json:"target_usable"`
	HistoricalCompletenessUnknown bool         `json:"historical_completeness_unknown"`
}

// Quarantine moves the database, WAL, and SHM as one recoverable bundle, then
// creates a fresh current database. The caller must stop collection and hold
// the collection lock.
func Quarantine(ctx context.Context, targetPath string) (QuarantineResult, error) {
	return quarantine(ctx, targetPath, quarantineHooks{})
}

type quarantineHooks struct {
	rename func(string, string) error
}

func quarantine(ctx context.Context, targetPath string, hooks quarantineHooks) (QuarantineResult, error) {
	result := QuarantineResult{HistoricalCompletenessUnknown: true}

	target, _, err := regularFile(targetPath)
	result.TargetPath = target
	if err != nil {
		return result, err
	}
	quarantinePath, err := nextQuarantinePath(target, time.Now().UTC())
	if err != nil {
		return result, err
	}
	if err := os.MkdirAll(quarantinePath, 0o700); err != nil {
		return result, fmt.Errorf("store: create quarantine directory %s: %w", quarantinePath, err)
	}
	result.QuarantinePath = quarantinePath
	if hooks.rename == nil {
		hooks.rename = os.Rename
	}

	bundle, err := bundlePaths(target, filepath.Dir(target))
	if err != nil {
		os.Remove(quarantinePath)
		return result, err
	}
	rollback := func(moved []string, cause error) (QuarantineResult, error) {
		if err := rollbackQuarantineMoves(moved, quarantinePath, hooks.rename); err != nil {
			return result, fmt.Errorf("%v. Bundle rollback failed: %w", cause, err)
		}
		return result, cause
	}
	for i, source := range bundle {
		if err := hooks.rename(source, filepath.Join(quarantinePath, filepath.Base(source))); err != nil {
			return rollback(bundle[:i], fmt.Errorf("store: preserve quarantine bundle member %s: %w", source, err))
		}
	}
	if err := syncDirectory(quarantinePath); err != nil {
		return rollback(bundle, fmt.Errorf("store: sync quarantine bundle: %w", err))
	}
	ledger, err := Open(target)
	if err == nil {
		err = ledger.Close()
	}
	if err == nil {
		result.Verification, err = Verify(ctx, target)
		if err == nil && result.Verification.State != VerificationOK {
			err = result.Verification.StateError()
		}
	}
	if err != nil {
		removeBackupPartial(target)

		return rollback(bundle, fmt.Errorf("store: create fresh database after quarantine: %w", err))
	}
	if err := syncDirectory(filepath.Dir(target)); err != nil {
		return result, fmt.Errorf("store: sync database directory after quarantine: %w", err)
	}
	result.TargetUsable = true
	return result, nil
}

func nextQuarantinePath(target string, now time.Time) (string, error) {

	return uniquePath(target, "quarantine", strings.TrimSuffix(filepath.Base(target), filepath.Ext(target)), "", now)
}

func rollbackQuarantineMoves(originals []string, quarantinePath string, rename func(string, string) error) error {
	var rollbackErrors []string
	for i := len(originals) - 1; i >= 0; i-- {
		original := originals[i]
		moved := filepath.Join(quarantinePath, filepath.Base(original))
		if _, err := os.Lstat(moved); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := rename(moved, original); err != nil {
			rollbackErrors = append(rollbackErrors, err.Error())
		}
	}
	if len(rollbackErrors) == 0 {
		_ = os.Remove(quarantinePath)
		return nil
	}
	return errors.New(strings.Join(rollbackErrors, "; "))
}

func bundlePaths(target, dir string) ([]string, error) {
	var paths []string
	for _, p := range []string{target, target + "-wal", target + "-shm"} {
		if _, err := os.Lstat(filepath.Join(dir, filepath.Base(p))); err == nil {
			paths = append(paths, p)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return paths, nil
}
