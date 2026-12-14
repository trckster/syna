package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"syna/internal/client/scanner"
	"syna/internal/client/state"
	"syna/internal/client/uploader"
	commoncrypto "syna/internal/common/crypto"
	"syna/internal/common/paths"
	"syna/internal/common/protocol"
)

func (d *Daemon) resolveFileConflict(ctx context.Context, root state.Root, item scanner.Entry, conflict *PathConflictError) error {
	return d.resolveFileConflictForIncarnation(ctx, root, item, conflict, 0)
}

func (d *Daemon) resolveFileConflictForIncarnation(ctx context.Context, root state.Root, item scanner.Entry, conflict *PathConflictError, rootCreatedSeq int64) (returnErr error) {
	stagedPath, cleanup, err := d.stageLocalFileCopy(item.AbsPath)
	if err != nil {
		return err
	}
	retainStaged := false
	defer func() {
		if !retainStaged {
			cleanup()
		}
	}()
	localPreserved := false
	defer func() {
		if returnErr == nil || localPreserved {
			return
		}
		if restoreErr := d.restoreStagedFileReplacingTarget(root, item, stagedPath); restoreErr != nil {
			retainStaged = true
			returnErr = fmt.Errorf("%v; restore staged local file: %w", returnErr, restoreErr)
		}
	}()
	var baselineHash string
	if entries, err := d.stateDB.EntriesForRoot(root.RootID); err != nil {
		return err
	} else if prior, ok := entries[item.RelPath]; ok && !prior.Deleted && prior.Kind == protocol.RootKindFile {
		baselineHash = prior.ContentSHA256
	}
	event, err := d.fetchCurrentRemoteHead(ctx, conflict.CurrentSeq)
	if err != nil {
		return err
	}
	if event.EventType == protocol.EventDirPut {
		info, err := os.Lstat(item.AbsPath)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("local conflict path is no longer a regular file")
		}
		if err := os.Remove(item.AbsPath); err != nil {
			return err
		}
	}
	if err := d.applyRemoteEvent(ctx, event); err != nil {
		return err
	}
	retryOnly, matches, err := d.remoteHeadAllowsRetry(root.RootID, item)
	if err != nil {
		return err
	}
	if retryOnly {
		if err := d.restoreStagedFileReplacingTarget(root, item, stagedPath); err != nil {
			return err
		}
		localPreserved = true
		return nil
	}
	if matches {
		localPreserved = true
		return nil
	}
	if done, err := d.restoreNewerLocalEdit(ctx, root, item, stagedPath, baselineHash, rootCreatedSeq); err != nil {
		return err
	} else if done {
		localPreserved = true
		return nil
	}
	for attempt := 0; attempt < 5; attempt++ {
		conflictTime := time.Now().UTC().Add(time.Duration(attempt) * time.Second)
		conflictRelPath, conflictAbsPath, syncable, err := d.writeConflictCopy(root, item, stagedPath, conflictTime)
		if err != nil {
			return err
		}
		if !syncable {
			localPreserved = true
			return nil
		}
		conflictPathID := commoncrypto.PathID(d.keys, root.RootID, conflictRelPath)
		baseSeq := int64(0)
		entries, err := d.stateDB.EntriesForRoot(root.RootID)
		if err != nil {
			return err
		}
		if existing, ok := entries[conflictRelPath]; ok {
			baseSeq = existing.CurrentSeq
		}
		finishUpload := d.beginActivity("uploading")
		up, err := uploader.UploadFile(ctx, d.conn, d.keys.BlobKey, d.cfg.WorkspaceID, root.RootID, conflictPathID, conflictRelPath, conflictAbsPath, item.Mode, item.MTimeNS)
		finishUpload()
		if err != nil {
			return err
		}
		resp, err := d.submitEventForIncarnation(ctx, root.RootID, conflictPathID, "", protocol.EventFilePut, &baseSeq, rootCreatedSeq, up.Payload, up.Refs)
		if err == nil {
			localPreserved = true
			return d.stateDB.UpsertEntry(state.Entry{
				RootID:        root.RootID,
				RelPath:       conflictRelPath,
				PathID:        conflictPathID,
				Kind:          protocol.RootKindFile,
				CurrentSeq:    resp.AcceptedSeq,
				ContentSHA256: up.Payload.ContentSHA256,
				SizeBytes:     up.Payload.SizeBytes,
				Mode:          up.Payload.Mode,
				MTimeNS:       up.Payload.MTimeNS,
			})
		}
		var nextConflict *PathConflictError
		if !errors.As(err, &nextConflict) {
			return err
		}
		_ = os.Remove(conflictAbsPath)
		if err := d.applyCurrentRemoteHead(ctx, nextConflict.CurrentSeq); err != nil {
			return err
		}
	}
	return fmt.Errorf("conflict copy upload retries exhausted")
}

func (d *Daemon) restoreStagedFileReplacingTarget(root state.Root, item scanner.Entry, stagedPath string) error {
	containmentRoot := root.TargetAbsPath
	if root.Kind == protocol.RootKindFile {
		containmentRoot = filepath.Dir(root.TargetAbsPath)
	}
	if err := paths.RejectSymlinkParents(containmentRoot, item.AbsPath); err != nil {
		return err
	}
	if info, err := os.Lstat(item.AbsPath); err == nil && info.IsDir() {
		if err := os.RemoveAll(item.AbsPath); err != nil {
			return err
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return d.restoreStagedFile(item, stagedPath)
}

// restoreNewerLocalEdit handles the common stale-head case: the remote head's
// content is identical to the baseline we had last synced, meaning only the
// local side changed and our recorded path-head seq was simply outdated (e.g.
// entries rebuilt from a snapshot). Instead of demoting the local edit to a
// conflict copy, restore it over the just-applied remote content and upload it
// with the corrected head seq.
func (d *Daemon) restoreNewerLocalEdit(ctx context.Context, root state.Root, item scanner.Entry, stagedPath, baselineHash string, rootCreatedSeq int64) (bool, error) {
	if baselineHash == "" || baselineHash == item.ContentSHA256 {
		return false, nil
	}
	entries, err := d.stateDB.EntriesForRoot(root.RootID)
	if err != nil {
		return false, err
	}
	current, ok := entries[item.RelPath]
	if !ok || current.Deleted || current.Kind != protocol.RootKindFile || current.ContentSHA256 != baselineHash {
		return false, nil
	}
	if err := d.restoreStagedFile(item, stagedPath); err != nil {
		return false, err
	}
	pathID := commoncrypto.PathID(d.keys, root.RootID, item.RelPath)
	finishUpload := d.beginActivity("uploading")
	up, err := uploader.UploadFile(ctx, d.conn, d.keys.BlobKey, d.cfg.WorkspaceID, root.RootID, pathID, item.RelPath, item.AbsPath, item.Mode, item.MTimeNS)
	finishUpload()
	if err != nil {
		return false, err
	}
	resp, err := d.submitEventForIncarnation(ctx, root.RootID, pathID, "", protocol.EventFilePut, &current.CurrentSeq, rootCreatedSeq, up.Payload, up.Refs)
	if err != nil {
		var conflict *PathConflictError
		if errors.As(err, &conflict) {
			// Lost another race; fall back to the conflict-copy path.
			return false, nil
		}
		return false, err
	}
	d.logger.Printf("conflict %s: kept newer local edit of %s", root.HomeRelPath, item.RelPath)
	return true, d.stateDB.UpsertEntry(state.Entry{
		RootID:        root.RootID,
		RelPath:       item.RelPath,
		PathID:        pathID,
		Kind:          protocol.RootKindFile,
		CurrentSeq:    resp.AcceptedSeq,
		ContentSHA256: up.Payload.ContentSHA256,
		SizeBytes:     up.Payload.SizeBytes,
		Mode:          up.Payload.Mode,
		MTimeNS:       up.Payload.MTimeNS,
	})
}

func (d *Daemon) restoreStagedFile(item scanner.Entry, stagedPath string) error {
	src, err := os.Open(stagedPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	tmp, err := os.CreateTemp(filepath.Dir(item.AbsPath), ".syna-restore-*")
	if err != nil {
		return err
	}
	if _, err := io.Copy(tmp, src); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), item.AbsPath); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	_ = os.Chmod(item.AbsPath, os.FileMode(item.Mode))
	_ = os.Chtimes(item.AbsPath, time.Unix(0, item.MTimeNS), time.Unix(0, item.MTimeNS))
	return nil
}

func (d *Daemon) remoteHeadAllowsRetry(rootID string, item scanner.Entry) (bool, bool, error) {
	entries, err := d.stateDB.EntriesForRoot(rootID)
	if err != nil {
		return false, false, err
	}
	current, ok := entries[item.RelPath]
	if !ok || current.Deleted {
		return true, false, nil
	}
	if current.Kind != protocol.RootKindFile {
		return false, false, nil
	}
	return false, current.ContentSHA256 == item.ContentSHA256, nil
}

func (d *Daemon) stageLocalFileCopy(sourcePath string) (string, func(), error) {
	src, err := os.Open(sourcePath)
	if err != nil {
		return "", nil, err
	}
	defer src.Close()
	tmp, err := os.CreateTemp(d.paths.StateDir, "syna-conflict-*")
	if err != nil {
		return "", nil, err
	}
	if _, err := io.Copy(tmp, src); err != nil {
		tmp.Close()
		_ = os.Remove(tmp.Name())
		return "", nil, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		_ = os.Remove(tmp.Name())
		return "", nil, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return "", nil, err
	}
	return tmp.Name(), func() { _ = os.Remove(tmp.Name()) }, nil
}

func (d *Daemon) writeConflictCopy(root state.Root, item scanner.Entry, stagedPath string, now time.Time) (string, string, bool, error) {
	relPath := conflictRelPath(item.RelPath, root.TargetAbsPath, d.cfg.DeviceName, now)
	targetDir := root.TargetAbsPath
	containmentRoot := root.TargetAbsPath
	syncable := root.Kind == protocol.RootKindDir
	if syncable {
		dirHint := filepath.ToSlash(filepath.Dir(filepath.FromSlash(relPath)))
		if dirHint == "." {
			dirHint = ""
		}
		var err error
		_, targetDir, err = paths.ResolveRemoteTarget(root.TargetAbsPath, dirHint, true)
		if err != nil {
			return "", "", false, err
		}
	} else {
		relPath = filepath.Base(relPath)
		targetDir = filepath.Dir(root.TargetAbsPath)
		containmentRoot = targetDir
	}
	if err := paths.EnsureSafeDir(containmentRoot, targetDir, 0o755); err != nil {
		return "", "", false, err
	}
	finalPath := filepath.Join(targetDir, filepath.Base(filepath.FromSlash(relPath)))
	src, err := os.Open(stagedPath)
	if err != nil {
		return "", "", false, err
	}
	defer src.Close()
	tmp, err := os.CreateTemp(targetDir, ".syna-conflict-*")
	if err != nil {
		return "", "", false, err
	}
	if _, err := io.Copy(tmp, src); err != nil {
		tmp.Close()
		_ = os.Remove(tmp.Name())
		return "", "", false, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		_ = os.Remove(tmp.Name())
		return "", "", false, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return "", "", false, err
	}
	if err := paths.RejectSymlinkParents(containmentRoot, finalPath); err != nil {
		_ = os.Remove(tmp.Name())
		return "", "", false, err
	}
	if err := os.Rename(tmp.Name(), finalPath); err != nil {
		_ = os.Remove(tmp.Name())
		return "", "", false, err
	}
	if err := paths.RejectSymlinkParents(containmentRoot, finalPath); err != nil {
		return "", "", false, err
	}
	_ = os.Chmod(finalPath, os.FileMode(item.Mode))
	if err := paths.RejectSymlinkParents(containmentRoot, finalPath); err != nil {
		return "", "", false, err
	}
	_ = os.Chtimes(finalPath, time.Unix(0, item.MTimeNS), time.Unix(0, item.MTimeNS))
	if syncable {
		if err := d.stateDB.SetIgnore(root.RootID, relPath, time.Now().UTC().Add(2*time.Second), state.Entry{
			RootID:        root.RootID,
			RelPath:       relPath,
			Kind:          protocol.RootKindFile,
			ContentSHA256: item.ContentSHA256,
			Mode:          item.Mode,
			MTimeNS:       item.MTimeNS,
		}); err != nil {
			return "", "", false, err
		}
	}
	return filepath.ToSlash(relPath), finalPath, syncable, nil
}

func conflictRelPath(relPath, rootTargetAbsPath, deviceName string, now time.Time) string {
	basePath := relPath
	if basePath == "" {
		basePath = filepath.Base(rootTargetAbsPath)
	}
	dir := filepath.Dir(basePath)
	name := filepath.Base(basePath)
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	conflictName := fmt.Sprintf("%s.syna-conflict-%s-%s%s", stem, deviceShort(deviceName), now.UTC().Format("20060102T150405Z"), ext)
	if dir == "." || dir == "" {
		return conflictName
	}
	return filepath.ToSlash(filepath.Join(dir, conflictName))
}

func deviceShort(deviceName string) string {
	slug := strings.ToLower(deviceName)
	re := regexp.MustCompile(`[^a-z0-9]+`)
	slug = re.ReplaceAllString(slug, "-")
	slug = strings.Trim(slug, "-")
	if slug == "" {
		slug = "device"
	}
	if len(slug) > 16 {
		slug = slug[:16]
	}
	return slug
}
