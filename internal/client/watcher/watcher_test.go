package watcher

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestManagerReportsCommonFileEvents(t *testing.T) {
	root := t.TempDir()
	changes := make(chan Change, 32)
	m, err := New(func(change Change) {
		changes <- change
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer m.Close()
	if err := m.AddRoot("root-1", root); err != nil {
		t.Fatalf("AddRoot: %v", err)
	}

	mustWriteWatcherFile(t, filepath.Join(root, "created.txt"), "created")
	waitForChange(t, changes, "created.txt")

	mustWriteWatcherFile(t, filepath.Join(root, "created.txt"), "edited")
	waitForChange(t, changes, "created.txt")

	if err := os.Remove(filepath.Join(root, "created.txt")); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	waitForChange(t, changes, "created.txt")

	if err := os.Mkdir(filepath.Join(root, "nested"), 0o755); err != nil {
		t.Fatalf("Mkdir(nested): %v", err)
	}
	waitForChange(t, changes, "nested")

	mustWriteWatcherFile(t, filepath.Join(root, "nested", "rename-source.txt"), "rename")
	waitForChange(t, changes, "nested/rename-source.txt")
	if err := os.Rename(filepath.Join(root, "nested", "rename-source.txt"), filepath.Join(root, "nested", "rename-target.txt")); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	waitForAnyChange(t, changes, map[string]bool{
		"nested/rename-source.txt": true,
		"nested/rename-target.txt": true,
		"nested":                   true,
	})

	if err := os.Chmod(filepath.Join(root, "nested", "rename-target.txt"), 0o600); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	waitForChange(t, changes, "nested/rename-target.txt")

	mustWriteWatcherFile(t, filepath.Join(root, ".atomic.tmp"), "atomic")
	waitForChange(t, changes, ".atomic.tmp")
	if err := os.Rename(filepath.Join(root, ".atomic.tmp"), filepath.Join(root, "atomic.txt")); err != nil {
		t.Fatalf("Rename(atomic): %v", err)
	}
	waitForAnyChange(t, changes, map[string]bool{
		".atomic.tmp": true,
		"atomic.txt":  true,
	})
}

func TestManagerSupportsFileRootsSharingParent(t *testing.T) {
	parent := t.TempDir()
	first := filepath.Join(parent, "first.txt")
	second := filepath.Join(parent, "second.txt")
	mustWriteWatcherFile(t, first, "first")
	mustWriteWatcherFile(t, second, "second")

	changes := make(chan Change, 32)
	m, err := New(func(change Change) {
		changes <- change
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer m.Close()
	if err := m.AddRoot("root-first", first); err != nil {
		t.Fatalf("AddRoot(first): %v", err)
	}
	if err := m.AddRoot("root-second", second); err != nil {
		t.Fatalf("AddRoot(second): %v", err)
	}

	mustWriteWatcherFile(t, first, "first updated")
	waitForRootChange(t, changes, "root-first", "")

	m.RemoveRoot("root-first")
	mustWriteWatcherFile(t, second, "second updated")
	waitForRootChange(t, changes, "root-second", "")
	checkDirIndex(t, m)
	m.RemoveRoot("root-second")
	checkDirIndex(t, m)
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.dirChildren) != 0 {
		t.Fatalf("dirChildren after removing every root = %v", m.dirChildren)
	}
}

func TestManagerIgnoresInternalStagingFilesButReportsRenameTarget(t *testing.T) {
	root := t.TempDir()
	changes := make(chan Change, 32)
	m, err := New(func(change Change) {
		changes <- change
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	if err := m.AddRoot("root-1", root); err != nil {
		t.Fatalf("AddRoot: %v", err)
	}

	staging := filepath.Join(root, ".syna-download-1")
	mustWriteWatcherFile(t, staging, "remote content")
	assertNoWatcherChange(t, changes, 250*time.Millisecond)

	if err := os.Rename(staging, filepath.Join(root, "final.txt")); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	waitForChange(t, changes, "final.txt")
}

func TestManagerReportsChangesForPrefixedFileRoot(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, ".syna-user-file")
	mustWriteWatcherFile(t, root, "initial")
	changes := make(chan Change, 8)
	m, err := New(func(change Change) { changes <- change })
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if err := m.AddRoot("root-prefixed", root); err != nil {
		t.Fatalf("AddRoot: %v", err)
	}

	mustWriteWatcherFile(t, root, "updated")
	waitForRootChange(t, changes, "root-prefixed", "")
}

func mustWriteWatcherFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

func waitForChange(t *testing.T, changes <-chan Change, wantHint string) {
	t.Helper()
	waitForAnyChange(t, changes, map[string]bool{wantHint: true})
}

func waitForRootChange(t *testing.T, changes <-chan Change, wantRootID, wantHint string) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case change := <-changes:
			if change.RootID == wantRootID && change.RelPathHint == wantHint {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for root %q hint %q", wantRootID, wantHint)
		}
	}
}

func waitForStall(t *testing.T, stalled <-chan struct{}) {
	t.Helper()
	select {
	case <-stalled:
	case <-time.After(3 * time.Second):
		t.Fatal("watcher loop never reported a change")
	}
}

func waitForRootChangeWithin(t *testing.T, changes <-chan Change, wantRootID, wantHint string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case change := <-changes:
			if change.RootID == wantRootID && change.RelPathHint == wantHint {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for root %q hint %q", wantRootID, wantHint)
		}
	}
}

func waitForRootChanges(t *testing.T, changes <-chan Change, want map[string]string) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for len(want) > 0 {
		select {
		case change := <-changes:
			if hint, ok := want[change.RootID]; ok && change.RelPathHint == hint {
				delete(want, change.RootID)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for root changes %v", want)
		}
	}
}

func waitForAnyChange(t *testing.T, changes <-chan Change, wantHints map[string]bool) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case change := <-changes:
			if change.RootID == "root-1" && wantHints[change.RelPathHint] {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for any of %v", wantHints)
		}
	}
}

func assertNoWatcherChange(t *testing.T, changes <-chan Change, duration time.Duration) {
	t.Helper()
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case change := <-changes:
		t.Fatalf("unexpected watcher change %+v", change)
	case <-timer.C:
	}
}

func TestManagerWatchErrorTriggersFullRescanOfAllRoots(t *testing.T) {
	rootA := t.TempDir()
	rootB := t.TempDir()
	changes := make(chan Change, 32)
	m, err := New(func(change Change) {
		changes <- change
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer m.Close()
	if err := m.AddRoot("root-a", rootA); err != nil {
		t.Fatalf("AddRoot(a): %v", err)
	}
	if err := m.AddRoot("root-b", rootB); err != nil {
		t.Fatalf("AddRoot(b): %v", err)
	}

	// Simulate an inotify failure (e.g. event queue overflow); every root
	// must receive a full-rescan change with no path hint.
	m.watcher.Errors <- errors.New("simulated overflow")

	waitForRootChanges(t, changes, map[string]string{
		"root-a": "",
		"root-b": "",
	})
}

func TestManagerKeepsWatchingRenamedDirectory(t *testing.T) {
	root := t.TempDir()
	mustWriteWatcherFile(t, filepath.Join(root, "old", "file.txt"), "file")
	mustWriteWatcherFile(t, filepath.Join(root, "old", "nested", "deep.txt"), "deep")
	changes := make(chan Change, 64)
	m := newTestManager(t, changes)
	if err := m.AddRoot("root-1", root); err != nil {
		t.Fatalf("AddRoot: %v", err)
	}

	if err := os.Rename(filepath.Join(root, "old"), filepath.Join(root, "new")); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	waitForChange(t, changes, "new")
	waitForWatchedDirs(t, m, root, []string{".", "new", "new/nested"})

	mustWriteWatcherFile(t, filepath.Join(root, "new", "file.txt"), "edited")
	waitForChange(t, changes, "new/file.txt")
	mustWriteWatcherFile(t, filepath.Join(root, "new", "created.txt"), "created")
	waitForChange(t, changes, "new/created.txt")
	mustWriteWatcherFile(t, filepath.Join(root, "new", "nested", "deep.txt"), "edited")
	waitForChange(t, changes, "new/nested/deep.txt")
	checkDirIndex(t, m)
}

func TestManagerWatchesDirectoryRecreatedAtSamePath(t *testing.T) {
	root := t.TempDir()
	mustWriteWatcherFile(t, filepath.Join(root, "dir", "nested", "file.txt"), "file")
	changes := make(chan Change, 64)
	m := newTestManager(t, changes)
	if err := m.AddRoot("root-1", root); err != nil {
		t.Fatalf("AddRoot: %v", err)
	}

	if err := os.RemoveAll(filepath.Join(root, "dir")); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	waitForChange(t, changes, "dir")
	waitForWatchedDirs(t, m, root, []string{"."})
	checkDirIndex(t, m)
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	waitForChange(t, changes, "dir")
	waitForWatchedDirs(t, m, root, []string{".", "dir"})

	mustWriteWatcherFile(t, filepath.Join(root, "dir", "file.txt"), "created")
	waitForChange(t, changes, "dir/file.txt")
	checkDirIndex(t, m)
}

func TestManagerKeepsWatchingSwappedDirectories(t *testing.T) {
	root := t.TempDir()
	mustWriteWatcherFile(t, filepath.Join(root, "a", "sub", "a.txt"), "a")
	mustWriteWatcherFile(t, filepath.Join(root, "b", "sub", "b.txt"), "b")
	changes := make(chan Change, 64)
	m := newTestManager(t, changes)
	if err := m.AddRoot("root-1", root); err != nil {
		t.Fatalf("AddRoot: %v", err)
	}

	// Swap faster than the watcher drains its queue, so events for the old
	// paths are handled after the directories already sit at their new ones.
	for _, step := range [][2]string{{"a", "tmp"}, {"b", "a"}, {"tmp", "b"}} {
		if err := os.Rename(filepath.Join(root, step[0]), filepath.Join(root, step[1])); err != nil {
			t.Fatalf("Rename(%s -> %s): %v", step[0], step[1], err)
		}
	}
	waitForWatchedDirs(t, m, root, []string{".", "a", "a/sub", "b", "b/sub"})

	mustWriteWatcherFile(t, filepath.Join(root, "a", "sub", "b.txt"), "edited")
	waitForChange(t, changes, "a/sub/b.txt")
	mustWriteWatcherFile(t, filepath.Join(root, "b", "sub", "a.txt"), "edited")
	waitForChange(t, changes, "b/sub/a.txt")
	checkDirIndex(t, m)
}

func TestManagerWatchesRootMovedIntoAnotherRoot(t *testing.T) {
	parent := t.TempDir()
	inner := filepath.Join(parent, "inner")
	outer := filepath.Join(parent, "outer")
	mustWriteWatcherFile(t, filepath.Join(inner, "sub", "file.txt"), "file")
	if err := os.Mkdir(outer, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	changes := make(chan Change, 64)
	m := newTestManager(t, changes)
	if err := m.AddRoot("root-inner", inner); err != nil {
		t.Fatalf("AddRoot(inner): %v", err)
	}
	if err := m.AddRoot("root-outer", outer); err != nil {
		t.Fatalf("AddRoot(outer): %v", err)
	}

	// The inner root's parent is not watched, so only the outer root reports
	// the move; inotify still holds the inner root's watch on that inode.
	if err := os.Rename(inner, filepath.Join(outer, "inner")); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	waitForRootChanges(t, changes, map[string]string{
		"root-outer": "inner",
		"root-inner": "",
	})
	waitForWatchedDirs(t, m, outer, []string{".", "inner", "inner/sub"})

	mustWriteWatcherFile(t, filepath.Join(outer, "inner", "sub", "file.txt"), "edited")
	waitForRootChange(t, changes, "root-outer", "inner/sub/file.txt")
	checkDirIndex(t, m)
}

func TestManagerRescansRootsInsideSwappedAncestor(t *testing.T) {
	parent := t.TempDir()
	file := filepath.Join(parent, "file.txt")
	notes := filepath.Join(parent, "Docs", "Notes")
	mustWriteWatcherFile(t, file, "file")
	mustWriteWatcherFile(t, filepath.Join(notes, "old.txt"), "old")
	mustWriteWatcherFile(t, filepath.Join(parent, "Docs.new", "Notes", "new.txt"), "new")
	changes := make(chan Change, 64)
	m := newTestManager(t, changes)
	// The file root watches parent, so it reports Docs being swapped, while
	// no root contains Docs itself.
	if err := m.AddRoot("root-file", file); err != nil {
		t.Fatalf("AddRoot(file): %v", err)
	}
	if err := m.AddRoot("root-notes", notes); err != nil {
		t.Fatalf("AddRoot(notes): %v", err)
	}

	for _, step := range [][2]string{{"Docs", "Docs.old"}, {"Docs.new", "Docs"}} {
		if err := os.Rename(filepath.Join(parent, step[0]), filepath.Join(parent, step[1])); err != nil {
			t.Fatalf("Rename(%s -> %s): %v", step[0], step[1], err)
		}
	}
	waitForRootChange(t, changes, "root-notes", "")
	waitForWatchedDirs(t, m, notes, []string{"."})

	mustWriteWatcherFile(t, filepath.Join(notes, "new.txt"), "edited")
	waitForRootChange(t, changes, "root-notes", "new.txt")
	checkDirIndex(t, m)
}

func TestManagerWatchesFileRootInRecreatedDirectory(t *testing.T) {
	base := t.TempDir()
	config := filepath.Join(base, "app", "config.toml")
	mustWriteWatcherFile(t, filepath.Join(base, "top.txt"), "top")
	mustWriteWatcherFile(t, config, "config")
	changes := make(chan Change, 64)
	m := newTestManager(t, changes)
	// The top file root watches base, which reports app being recreated.
	if err := m.AddRoot("root-top", filepath.Join(base, "top.txt")); err != nil {
		t.Fatalf("AddRoot(top): %v", err)
	}
	if err := m.AddRoot("root-config", config); err != nil {
		t.Fatalf("AddRoot(config): %v", err)
	}

	if err := os.RemoveAll(filepath.Join(base, "app")); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	waitForRootChange(t, changes, "root-config", "")
	if err := os.Mkdir(filepath.Join(base, "app"), 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	// The file only comes back once the recreated directory is handled.
	waitForTrackedDir(t, m, filepath.Join(base, "app"))
	for len(changes) > 0 {
		<-changes
	}
	mustWriteWatcherFile(t, config, "restored")
	waitForRootChange(t, changes, "root-config", "")
	checkDirIndex(t, m)
}

func TestManagerKeepsWatchesConsistentWithConcurrentAddRoot(t *testing.T) {
	root := t.TempDir()
	away := t.TempDir()
	const subdirs = 200
	want := []string{".", "tree"}
	for i := 0; i < subdirs; i++ {
		want = append(want, fmt.Sprintf("tree/d%03d", i))
	}
	makeTree := func() {
		for _, rel := range want[2:] {
			if err := os.MkdirAll(filepath.Join(root, rel), 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
		}
	}
	makeTree()
	changes := make(chan Change, 1<<14)
	m, err := New(func(change Change) {
		select {
		case changes <- change:
		default:
		}
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if err := m.AddRoot("root-1", root); err != nil {
		t.Fatalf("AddRoot: %v", err)
	}

	// The daemon re-adds a root after every rescan, on its own goroutine,
	// while the loop drops and adds watches for the tree being replaced.
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				_ = m.AddRoot("root-1", root)
			}
		}
	}()
	for i := 0; i < 100; i++ {
		if err := os.Rename(filepath.Join(root, "tree"), filepath.Join(away, fmt.Sprintf("tree%d", i))); err != nil {
			t.Fatalf("Rename: %v", err)
		}
		makeTree()
		time.Sleep(5 * time.Millisecond)
	}
	close(stop)
	<-done
	if err := m.AddRoot("root-1", root); err != nil {
		t.Fatalf("AddRoot: %v", err)
	}

	waitForWatchedDirs(t, m, root, want)
	// The churn can fill the channel, which drops changes; empty it first.
	for quiet := time.After(200 * time.Millisecond); ; {
		select {
		case <-changes:
			quiet = time.After(200 * time.Millisecond)
			continue
		case <-quiet:
		}
		break
	}
	mustWriteWatcherFile(t, filepath.Join(root, "tree", "d123", "probe.txt"), "probe")
	waitForChange(t, changes, "tree/d123/probe.txt")
	checkDirIndex(t, m)
}

func TestManagerLeavesDirectoryReachedThroughTwoPathsAlone(t *testing.T) {
	base := t.TempDir()
	realDocs := filepath.Join(base, "real", "docs")
	mustWriteWatcherFile(t, filepath.Join(realDocs, "sub", "file.txt"), "file")
	if err := os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "link")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	alias := filepath.Join(base, "link", "docs")
	changes := make(chan Change, 64)
	m := newTestManager(t, changes)

	// Both roots lead to the same directories, which inotify watches once.
	// The daemon re-adds roots after every rescan; that must not look like
	// the directories moving back and forth between the two paths.
	for i := 0; i < 3; i++ {
		if err := m.AddRoot("root-real", realDocs); err != nil {
			t.Fatalf("AddRoot(realDocs): %v", err)
		}
		if err := m.AddRoot("root-alias", alias); err != nil {
			t.Fatalf("AddRoot(alias): %v", err)
		}
	}
	assertNoWatcherChange(t, changes, 250*time.Millisecond)

	mustWriteWatcherFile(t, filepath.Join(realDocs, "sub", "file.txt"), "edited")
	waitForRootChange(t, changes, "root-real", "sub/file.txt")
}

func TestManagerKeepsSiblingFileRootsWhenParentIsReplaced(t *testing.T) {
	base := t.TempDir()
	parent := filepath.Join(base, "p")
	first := filepath.Join(parent, "x")
	second := filepath.Join(parent, "y")
	mustWriteWatcherFile(t, first, "x")
	mustWriteWatcherFile(t, second, "y")
	changes := make(chan Change, 1<<14)
	// The loop stalls on its first change until release is closed.
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseLoop := func() { releaseOnce.Do(func() { close(release) }) }
	stalled := make(chan struct{})
	var once atomic.Bool
	m, err := New(func(change Change) {
		// Only the loop's first change waits; AddRoot reports changes too,
		// so the test waits for the loop to stall before calling it.
		if once.CompareAndSwap(false, true) {
			close(stalled)
			<-release
		}
		select {
		case changes <- change:
		default:
		}
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		releaseLoop()
		_ = m.Close()
	})
	if err := m.AddRoot("root-x", first); err != nil {
		t.Fatalf("AddRoot(x): %v", err)
	}
	if err := m.AddRoot("root-y", second); err != nil {
		t.Fatalf("AddRoot(y): %v", err)
	}

	// Stall the loop behind more events than the buffer holds, so the old
	// watch's IN_MOVE_SELF is still unread when the daemon re-adds root-x
	// for the replaced parent.
	mustWriteWatcherFile(t, first, "x edited")
	waitForStall(t, stalled)
	for i := 0; i < 2*eventBuffer; i++ {
		mustWriteWatcherFile(t, filepath.Join(parent, fmt.Sprintf("f%04d", i)), "")
	}
	if err := os.Rename(parent, filepath.Join(base, "p.old")); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	mustWriteWatcherFile(t, first, "x")
	mustWriteWatcherFile(t, second, "y")
	if err := m.AddRoot("root-x", first); err != nil {
		t.Fatalf("AddRoot(x) again: %v", err)
	}
	releaseLoop()

	// The replacement itself must reach root-y, whose file changed with it.
	waitForRootChangeWithin(t, changes, "root-y", "", 10*time.Second)
	mustWriteWatcherFile(t, second, "y edited")
	waitForRootChangeWithin(t, changes, "root-y", "", 10*time.Second)
}

func TestManagerDropsOldTreeWhenRootIsReplaced(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "r")
	mustWriteWatcherFile(t, filepath.Join(root, "oldsub", "a.txt"), "a")
	changes := make(chan Change, 1<<14)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseLoop := func() { releaseOnce.Do(func() { close(release) }) }
	stalled := make(chan struct{})
	var first atomic.Bool
	m, err := New(func(change Change) {
		// Only the loop's first change waits; AddRoot reports changes too,
		// so the test waits for the loop to stall before calling it.
		if first.CompareAndSwap(false, true) {
			close(stalled)
			<-release
		}
		select {
		case changes <- change:
		default:
		}
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		releaseLoop()
		_ = m.Close()
	})
	if err := m.AddRoot("root-1", root); err != nil {
		t.Fatalf("AddRoot: %v", err)
	}

	// As in the sibling test, the old root's IN_MOVE_SELF is still unread
	// when the daemon re-adds the root that was swapped in place.
	for i := 0; i < 2*eventBuffer; i++ {
		mustWriteWatcherFile(t, filepath.Join(root, fmt.Sprintf("f%04d", i)), "")
		if i == 0 {
			waitForStall(t, stalled)
		}
	}
	if err := os.Rename(root, filepath.Join(base, "r.old")); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	mustWriteWatcherFile(t, filepath.Join(root, "newsub", "b.txt"), "b")
	if err := m.AddRoot("root-1", root); err != nil {
		t.Fatalf("AddRoot again: %v", err)
	}
	releaseLoop()

	waitForRootChangeWithin(t, changes, "root-1", "", 10*time.Second)
	waitForWatchedDirs(t, m, root, []string{".", "newsub"})
	checkDirIndex(t, m)
}

func TestManagerIgnoresFailedRemovalOfVanishedWatch(t *testing.T) {
	root := t.TempDir()
	changes := make(chan Change, 64)
	m := newTestManager(t, changes)
	if err := m.AddRoot("root-1", root); err != nil {
		t.Fatalf("AddRoot: %v", err)
	}

	// fsnotify reports EINVAL when removing the watch of a directory that
	// moved and was deleted before it read the move. Nothing was lost.
	m.watcher.Errors <- syscall.EINVAL
	assertNoWatcherChange(t, changes, 250*time.Millisecond)
}

func TestManagerReportsRenameOverEmptyDirectoryWithHints(t *testing.T) {
	root := t.TempDir()
	mustWriteWatcherFile(t, filepath.Join(root, "src", "file.txt"), "file")
	if err := os.Mkdir(filepath.Join(root, "dst"), 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	changes := make(chan Change, 64)
	m := newTestManager(t, changes)
	if err := m.AddRoot("root-1", root); err != nil {
		t.Fatalf("AddRoot: %v", err)
	}

	// The parent reports both paths, so the root needs no full rescan.
	// os.Rename refuses to replace a directory; rename(2) replaces an empty one.
	if err := syscall.Rename(filepath.Join(root, "src"), filepath.Join(root, "dst")); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	waitForWatchedDirs(t, m, root, []string{".", "dst"})
	timeout := time.After(250 * time.Millisecond)
	for {
		select {
		case change := <-changes:
			if change.RelPathHint == "" {
				t.Fatalf("unexpected full rescan %+v", change)
			}
		case <-timeout:
			mustWriteWatcherFile(t, filepath.Join(root, "dst", "file.txt"), "edited")
			waitForChange(t, changes, "dst/file.txt")
			return
		}
	}
}

func TestManagerWatchErrorRestoresLostWatches(t *testing.T) {
	root := t.TempDir()
	mustWriteWatcherFile(t, filepath.Join(root, "dir", "file.txt"), "file")
	changes := make(chan Change, 64)
	m := newTestManager(t, changes)
	if err := m.AddRoot("root-1", root); err != nil {
		t.Fatalf("AddRoot: %v", err)
	}

	// Drop the kernel watch behind the manager's back, as lost events can.
	if err := m.watcher.Remove(filepath.Join(root, "dir")); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	m.watcher.Errors <- errors.New("simulated overflow")
	waitForRootChange(t, changes, "root-1", "")

	mustWriteWatcherFile(t, filepath.Join(root, "dir", "file.txt"), "edited")
	waitForChange(t, changes, "dir/file.txt")
}

func TestManagerWatchErrorSkipsDirectoriesItCannotWatch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can watch unreadable directories")
	}
	root := t.TempDir()
	locked := filepath.Join(root, "a-locked")
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	mustWriteWatcherFile(t, filepath.Join(root, "z", "stable", "file.txt"), "file")
	changes := make(chan Change, 64)
	m := newTestManager(t, changes)
	if err := m.AddRoot("root-1", root); err != nil {
		t.Fatalf("AddRoot: %v", err)
	}

	// The rebuild walks a-locked first and cannot watch it; the directories
	// after it must still get their watches, including one that was lost.
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if err := m.watcher.Remove(filepath.Join(root, "z", "stable")); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	m.watcher.Errors <- errors.New("simulated overflow")
	waitForRootChange(t, changes, "root-1", "")
	waitForWatchedDirs(t, m, root, []string{".", "z", "z/stable"})

	mustWriteWatcherFile(t, filepath.Join(root, "z", "stable", "file.txt"), "edited")
	waitForChange(t, changes, "z/stable/file.txt")
}

func TestManagerWatchErrorKeepsWatchingMissingFileRoot(t *testing.T) {
	parent := t.TempDir()
	file := filepath.Join(parent, "file.txt")
	mustWriteWatcherFile(t, file, "file")
	changes := make(chan Change, 64)
	m := newTestManager(t, changes)
	if err := m.AddRoot("root-1", file); err != nil {
		t.Fatalf("AddRoot: %v", err)
	}

	if err := os.Remove(file); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	waitForRootChange(t, changes, "root-1", "")
	m.watcher.Errors <- errors.New("simulated overflow")
	waitForRootChange(t, changes, "root-1", "")
	waitForWatchedDirs(t, m, parent, []string{"."})
	for len(changes) > 0 {
		<-changes
	}

	mustWriteWatcherFile(t, file, "recreated")
	waitForRootChange(t, changes, "root-1", "")
}

func TestManagerMovingLargeTreeDoesNotOverflowEventQueue(t *testing.T) {
	if testing.Short() {
		t.Skip("creates a directory tree larger than the inotify queue")
	}
	queued := readInotifyLimit(t, "max_queued_events")
	dirs := queued + 1024
	if dirs > 100_000 || readInotifyLimit(t, "max_user_watches") < 2*dirs {
		t.Skipf("inotify limits do not fit a %d-directory tree", dirs)
	}
	root := t.TempDir()
	other := t.TempDir()
	for i := 0; i < dirs; i++ {
		dir := filepath.Join(root, "big", fmt.Sprintf("d%03d", i/256), fmt.Sprintf("e%03d", i%256))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
	}
	changes := make(chan Change, 1024)
	m := newTestManager(t, changes)
	if err := m.AddRoot("root-1", root); err != nil {
		t.Fatalf("AddRoot: %v", err)
	}
	if err := m.AddRoot("root-other", other); err != nil {
		t.Fatalf("AddRoot(other): %v", err)
	}

	// Moving the tree drops a watch per directory, and each removal queues
	// an IN_IGNORED event. An overflow would show up as a full rescan of
	// every root, including the untouched one.
	if err := os.Rename(filepath.Join(root, "big"), filepath.Join(root, "moved")); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	probe := filepath.Join(root, "moved", "d000", "e000", "probe.txt")
	deadline := time.After(10 * time.Second)
	for wrote := false; ; {
		if !wrote {
			if trackedDir(m, filepath.Dir(probe)) {
				mustWriteWatcherFile(t, probe, "probe")
				wrote = true
			}
		}
		select {
		case change := <-changes:
			if change.RootID == "root-other" {
				t.Fatalf("untouched root got %+v; the event queue overflowed", change)
			}
			if wrote && change.RelPathHint == "moved/d000/e000/probe.txt" {
				return
			}
		case <-time.After(10 * time.Millisecond):
		case <-deadline:
			t.Fatalf("timed out waiting for the probe write (wrote=%v)", wrote)
		}
	}
}

func readInotifyLimit(t *testing.T, name string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("/proc/sys/fs/inotify", name))
	if err != nil {
		t.Skipf("inotify limit %s: %v", name, err)
	}
	value, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return value
}

func trackedDir(m *Manager, dir string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dirRoots[dir] != nil
}

func TestManagerSurvivesWatchedDirectoryRenamedThenDeleted(t *testing.T) {
	root := t.TempDir()
	// Large enough for every change the loop below causes, so the probe's
	// change is not dropped; a full channel must not block a stalled loop.
	changes := make(chan Change, 1<<14)
	m, err := New(func(change Change) {
		select {
		case changes <- change:
		default:
		}
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// A stalled watcher also blocks Close, so only close it after a pass.
	t.Cleanup(func() {
		if !t.Failed() {
			_ = m.Close()
		}
	})
	if err := m.AddRoot("root-1", root); err != nil {
		t.Fatalf("AddRoot: %v", err)
	}

	// fsnotify reports the failed removal of a watch whose directory is
	// already gone while holding the lock that Remove needs.
	for i := 0; i < 300; i++ {
		if err := os.MkdirAll(filepath.Join(root, "a", "sub"), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		waitForTrackedDir(t, m, filepath.Join(root, "a", "sub"))
		if err := os.Rename(filepath.Join(root, "a"), filepath.Join(root, "b")); err != nil {
			t.Fatalf("Rename: %v", err)
		}
		if err := os.RemoveAll(filepath.Join(root, "b")); err != nil {
			t.Fatalf("RemoveAll: %v", err)
		}
	}
	mustWriteWatcherFile(t, filepath.Join(root, "probe.txt"), "probe")
	waitForChange(t, changes, "probe.txt")
}

func waitForTrackedDir(t *testing.T, m *Manager, dir string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !trackedDir(m, dir) {
		if time.Now().After(deadline) {
			t.Fatalf("%s never got a watch", dir)
		}
		time.Sleep(time.Millisecond)
	}
}

func newTestManager(t *testing.T, changes chan Change) *Manager {
	t.Helper()
	m, err := New(func(change Change) {
		changes <- change
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return m
}

// waitForWatchedDirs waits until the directories under root that the manager
// tracks, and that fsnotify watches, are exactly want (relative to root), and
// each tracked path was added for the directory now at that path.
func waitForWatchedDirs(t *testing.T, m *Manager, root string, want []string) {
	t.Helper()
	wantSet := make(map[string]bool, len(want))
	for _, rel := range want {
		wantSet[filepath.Clean(filepath.Join(root, rel))] = true
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		tracked, watched := watchedDirsUnder(m, root)
		if sameStringSet(tracked, wantSet) && sameStringSet(watched, wantSet) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("watched dirs under %s: tracked %v, fsnotify %v, want %v", root, tracked, watched, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// watchedDirsUnder reports the tracked directories under root, leaving out
// any whose recorded identity no longer matches the directory at that path,
// and the paths fsnotify watches under root.
func watchedDirsUnder(m *Manager, root string) (tracked, watched map[string]bool) {
	tracked = map[string]bool{}
	m.mu.Lock()
	for dir := range m.dirRoots {
		if !withinPath(root, dir) {
			continue
		}
		info, err := os.Stat(dir)
		if err != nil {
			continue
		}
		if m.dirIDs[dir] != fileIDOf(info) {
			continue
		}
		tracked[dir] = true
	}
	m.mu.Unlock()
	watched = map[string]bool{}
	for _, dir := range m.watcher.WatchList() {
		if withinPath(root, dir) {
			watched[dir] = true
		}
	}
	return tracked, watched
}

// checkDirIndex fails the test if dirChildren disagrees with dirRoots: every
// watched directory must be linked from its parent, and every linked path
// must be watched or have something watched below it.
func checkDirIndex(t *testing.T, m *Manager) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	for dir := range m.dirRoots {
		if _, ok := m.dirChildren[filepath.Dir(dir)][dir]; !ok {
			t.Errorf("watched dir %s is not linked from its parent", dir)
		}
	}
	for parent, children := range m.dirChildren {
		if len(children) == 0 {
			t.Errorf("dirChildren keeps an empty set for %s", parent)
		}
		for child := range children {
			if m.dirRoots[child] == nil && len(m.dirChildren[child]) == 0 {
				t.Errorf("dirChildren links %s with nothing watched at or below it", child)
			}
		}
	}
}

func sameStringSet(got, want map[string]bool) bool {
	if len(got) != len(want) {
		return false
	}
	for key := range want {
		if !got[key] {
			return false
		}
	}
	return true
}
