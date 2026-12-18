package watcher

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
)

const (
	// eventBuffer lets fsnotify's reader keep draining the kernel queue
	// while the loop is busy, for example removing a moved tree's watches.
	eventBuffer = 1024
	// removeBatch bounds the IN_IGNORED events, one per removed watch, that
	// can pile up in the kernel queue before the loop pauses so the reader
	// can drain them. Bulk removals would otherwise overflow the queue.
	removeBatch = 1024
)

type Change struct {
	RootID      string
	RelPathHint string
}

type Manager struct {
	watcher  *fsnotify.Watcher
	onChange func(Change)
	// watchMu serializes changes to the watches. Each change checks the
	// tracking below, adds or removes watches and updates the tracking, and
	// two interleaved changes could leave a path tracked whose watch the
	// other removed. The loop holds it while handling an event and while
	// resyncing, AddRoot for each directory it adds, and RemoveRoot. The
	// helpers they call expect it to be held.
	watchMu  sync.Mutex
	mu       sync.Mutex
	rootDirs map[string]string
	// fileRoots holds the roots that are files, watched through their parent.
	fileRoots map[string]bool
	dirRoots  map[string]map[string]struct{}
	// inotify keys watches by inode, and fsnotify keeps reporting a watch
	// under the path it was first added with. Tracking which directory each
	// watched path was added for lets addDir notice when a directory moved
	// or was replaced, and drop the stale watch before adding the new path.
	dirIDs map[string]fileID
	idDirs map[fileID]string
	// dirChildren links each watched directory to its parent path, through
	// any unwatched ancestors, so a subtree can be forgotten without
	// scanning every watched directory.
	dirChildren map[string]map[string]struct{}
	watchErrs   chan struct{}
}

type fileID struct {
	dev uint64
	ino uint64
}

func fileIDOf(info os.FileInfo) fileID {
	st := info.Sys().(*syscall.Stat_t)
	return fileID{dev: uint64(st.Dev), ino: st.Ino}
}

// New starts watching. onChange is called from the event loop and from
// AddRoot, and must not block.
func New(onChange func(Change)) (*Manager, error) {
	w, err := fsnotify.NewBufferedWatcher(eventBuffer)
	if err != nil {
		return nil, err
	}
	m := &Manager{
		watcher:     w,
		onChange:    onChange,
		rootDirs:    make(map[string]string),
		fileRoots:   make(map[string]bool),
		dirRoots:    make(map[string]map[string]struct{}),
		dirIDs:      make(map[string]fileID),
		idDirs:      make(map[fileID]string),
		dirChildren: make(map[string]map[string]struct{}),
		watchErrs:   make(chan struct{}, 1),
	}
	go m.drainErrors()
	go m.loop()
	return m, nil
}

func (m *Manager) Close() error {
	return m.watcher.Close()
}

func (m *Manager) AddRoot(rootID, absPath string) error {
	absPath = filepath.Clean(absPath)
	info, err := os.Stat(absPath)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.rootDirs[rootID] = absPath
	m.fileRoots[rootID] = !info.IsDir()
	m.mu.Unlock()
	if !info.IsDir() {
		m.watchMu.Lock()
		err = m.addDir(rootID, filepath.Dir(absPath), false)
		m.watchMu.Unlock()
	} else {
		err = m.addDirTree(rootID, absPath)
	}
	if err != nil {
		m.RemoveRoot(rootID)
		return err
	}
	return nil
}

// addDirTree takes watchMu for each directory rather than for the whole
// walk, which on a large root would hold up the event loop. Each addDir is
// consistent on its own, and unlike a resync the walk never drops a path
// because it did not see it.
func (m *Manager) addDirTree(rootID, absPath string) error {
	return filepath.WalkDir(absPath, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		m.watchMu.Lock()
		defer m.watchMu.Unlock()
		return m.addDir(rootID, path, false)
	})
}

// rewatchRoot adds watches for a root like AddRoot, but skips directories
// that vanish or cannot be watched instead of giving up on the rest of the
// tree. It records each watched directory in seen when seen is not nil.
func (m *Manager) rewatchRoot(rootID, rootPath string, seen map[string]bool, refresh bool) {
	m.mu.Lock()
	fileRoot := m.fileRoots[rootID]
	m.mu.Unlock()
	if !fileRoot {
		m.rewatchTree(rootID, rootPath, seen, refresh)
		return
	}
	// The parent must be watched even while the file is missing, to report
	// the file coming back.
	parent := filepath.Dir(rootPath)
	if m.addDir(rootID, parent, refresh) == nil && seen != nil {
		seen[parent] = true
	}
}

// rewatchTree is the lenient counterpart of addDirTree; see rewatchRoot.
func (m *Manager) rewatchTree(rootID, absPath string, seen map[string]bool, refresh bool) {
	_ = filepath.WalkDir(absPath, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			// A failed directory read is reported after the directory
			// itself was handled; carry on with its siblings.
			return nil
		}
		if err := m.addDir(rootID, path, refresh); err != nil {
			return filepath.SkipDir
		}
		if seen != nil {
			seen[path] = true
		}
		return nil
	})
}

// addDir watches dir for rootID. With refresh set, it re-adds the watch even
// when dir is already tracked, in case the watch was lost without notice;
// re-adding an existing inotify watch is a no-op.
func (m *Manager) addDir(rootID, dir string, refresh bool) error {
	dir = filepath.Clean(dir)
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	id := fileIDOf(info)
	m.mu.Lock()
	if roots := m.dirRoots[dir]; roots != nil && m.dirIDs[dir] == id {
		roots[rootID] = struct{}{}
		m.mu.Unlock()
		if refresh {
			return m.addWatch(dir)
		}
		return nil
	}
	// Either dir now holds a different directory, or this directory is still
	// watched under the path it was moved from. Adding dir would then reuse
	// the stale inotify watch, which fsnotify drops once it handles the move.
	//
	// Removing the stale watches also suppresses fsnotify's Rename for the
	// old directory if it has not been read yet. Nothing else reports it
	// when the directory is a root or a file root's parent, whose parent is
	// not watched, so tell the affected roots instead.
	var stale, notify []string
	// Roots watch a path, whichever directory it holds.
	keptRoots := m.dirRoots[dir]
	if keptRoots != nil {
		stale = append(stale, m.forgetDirTreeLocked(dir)...)
		notify = append(notify, m.rootsWithinLocked(dir)...)
	}
	aliased := false
	if prev, ok := m.idDirs[id]; ok && prev != dir {
		if prevInfo, err := os.Stat(prev); err == nil && fileIDOf(prevInfo) == id {
			// prev still leads to this directory too, through a symlinked
			// ancestor or a bind mount, so it did not move. inotify watches
			// it once, and fsnotify keeps reporting it under prev.
			aliased = true
		} else {
			stale = append(stale, m.forgetDirTreeLocked(prev)...)
			notify = append(notify, m.rootsWithinLocked(prev)...)
		}
	}
	m.mu.Unlock()
	m.removeWatches(stale)
	slices.Sort(notify)
	for _, rootID := range slices.Compact(notify) {
		m.onChange(Change{RootID: rootID})
	}
	if err := m.addWatch(dir); err != nil {
		return err
	}
	m.mu.Lock()
	if m.dirRoots[dir] == nil {
		if keptRoots == nil {
			keptRoots = make(map[string]struct{})
		}
		m.dirRoots[dir] = keptRoots
		m.linkDirLocked(dir)
	}
	m.dirRoots[dir][rootID] = struct{}{}
	m.dirIDs[dir] = id
	if !aliased {
		m.idDirs[id] = dir
	}
	m.mu.Unlock()
	return nil
}

func (m *Manager) rootsWithinLocked(path string) []string {
	var roots []string
	for rootID, rootPath := range m.rootDirs {
		if withinPath(path, rootPath) {
			roots = append(roots, rootID)
		}
	}
	return roots
}

func (m *Manager) addWatch(dir string) error {
	if err := m.watcher.Add(dir); err != nil && !errors.Is(err, fsnotify.ErrNonExistentWatch) {
		if !isAlreadyWatched(err) {
			return err
		}
	}
	return nil
}

// forgetDirLocked returns dir for the caller to remove its watch.
func (m *Manager) forgetDirLocked(dir string) string {
	delete(m.dirRoots, dir)
	if id, ok := m.dirIDs[dir]; ok {
		delete(m.dirIDs, dir)
		if m.idDirs[id] == dir {
			delete(m.idDirs, id)
		}
	}
	m.unlinkDirLocked(dir)
	return dir
}

func (m *Manager) linkDirLocked(dir string) {
	for {
		parent := filepath.Dir(dir)
		if parent == dir {
			return
		}
		children := m.dirChildren[parent]
		if children == nil {
			children = make(map[string]struct{})
			m.dirChildren[parent] = children
		}
		if _, ok := children[dir]; ok {
			return
		}
		children[dir] = struct{}{}
		dir = parent
	}
}

func (m *Manager) unlinkDirLocked(dir string) {
	for len(m.dirChildren[dir]) == 0 && m.dirRoots[dir] == nil {
		delete(m.dirChildren, dir)
		parent := filepath.Dir(dir)
		if parent == dir {
			return
		}
		children := m.dirChildren[parent]
		delete(children, dir)
		if len(children) == 0 {
			delete(m.dirChildren, parent)
		}
		dir = parent
	}
}

func (m *Manager) forgetDirTreeLocked(path string) []string {
	var subtree []string
	pending := []string{path}
	for len(pending) > 0 {
		dir := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		subtree = append(subtree, dir)
		for child := range m.dirChildren[dir] {
			pending = append(pending, child)
		}
	}
	var stale []string
	for _, dir := range subtree {
		if m.dirRoots[dir] != nil {
			stale = append(stale, m.forgetDirLocked(dir))
		}
	}
	return stale
}

// forgetDirTree drops the watches for path and every watched directory below
// it, after the directory that was there has been removed or moved away. The
// kernel keeps watching a moved directory, so without this its watches would
// linger under paths that no longer exist.
func (m *Manager) forgetDirTree(path string) {
	m.mu.Lock()
	stale := m.forgetDirTreeLocked(filepath.Clean(path))
	m.mu.Unlock()
	m.removeWatches(stale)
}

func (m *Manager) removeWatches(dirs []string) {
	for i, dir := range dirs {
		if i > 0 && i%removeBatch == 0 {
			time.Sleep(time.Millisecond)
		}
		// The watch may already be gone: fsnotify drops it on IN_MOVE_SELF
		// and the kernel drops it when the directory is deleted.
		_ = m.watcher.Remove(dir)
	}
}

// watchDir watches path and its subdirectories if path is now a directory,
// for the roots containing it (rootIDs) and the roots inside it (inside).
func (m *Manager) watchDir(path string, rootIDs []string, inside map[string]string) {
	if len(rootIDs) == 0 && len(inside) == 0 {
		return
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return
	}
	for _, rootID := range rootIDs {
		m.rewatchTree(rootID, path, nil, false)
	}
	for rootID, rootPath := range inside {
		m.rewatchRoot(rootID, rootPath, nil, false)
	}
}

func (m *Manager) rootsInside(path string, skip []string) map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	roots := make(map[string]string)
	for rootID, rootPath := range m.rootDirs {
		if withinPath(path, rootPath) && !slices.Contains(skip, rootID) {
			roots[rootID] = rootPath
		}
	}
	return roots
}

func (m *Manager) RemoveRoot(rootID string) {
	m.watchMu.Lock()
	defer m.watchMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rootDirs, rootID)
	delete(m.fileRoots, rootID)
	for dir, roots := range m.dirRoots {
		if _, ok := roots[rootID]; ok {
			delete(roots, rootID)
			if len(roots) == 0 {
				_ = m.watcher.Remove(m.forgetDirLocked(dir))
			}
		}
	}
}

// resyncWatches brings the watches back in line with the roots' current
// contents after lost events, which can hide new, moved or removed
// directories. It re-adds every directory's watch and then drops the tracked
// paths it did not find, rather than removing all watches up front: each
// removal queues an IN_IGNORED event, and mass removals on a large tree would
// overflow the inotify queue again.
func (m *Manager) resyncWatches() {
	m.watchMu.Lock()
	defer m.watchMu.Unlock()
	m.mu.Lock()
	roots := maps.Clone(m.rootDirs)
	tracked := slices.Collect(maps.Keys(m.dirRoots))
	m.mu.Unlock()
	seen := make(map[string]bool)
	for rootID, rootPath := range roots {
		m.rewatchRoot(rootID, rootPath, seen, true)
	}
	var stale []string
	m.mu.Lock()
	for _, dir := range tracked {
		if !seen[dir] && m.dirRoots[dir] != nil {
			stale = append(stale, m.forgetDirLocked(dir))
		}
	}
	m.mu.Unlock()
	m.removeWatches(stale)
}

func (m *Manager) loop() {
	for {
		select {
		case ev, ok := <-m.watcher.Events:
			if !ok {
				return
			}
			// Atomic remote applies use hidden .syna-* staging paths. Watching
			// those paths feeds the daemon's own writes back into the scanner and
			// can publish transient files before they are renamed into place.
			if isInternalStagingPath(ev.Name) && !m.isExactRoot(ev.Name) {
				continue
			}
			m.watchMu.Lock()
			rootIDs := m.rootsForEvent(ev.Name)
			// Roots inside a directory that appears, disappears or moves go
			// with it, though nothing inside them reports the change.
			var inside map[string]string
			if ev.Op&(fsnotify.Create|fsnotify.Remove|fsnotify.Rename) != 0 {
				inside = m.rootsInside(ev.Name, rootIDs)
			}
			if ev.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
				m.forgetDirTree(ev.Name)
			}
			if ev.Op&(fsnotify.Create|fsnotify.Remove|fsnotify.Rename|fsnotify.Write) != 0 {
				// A directory now at this path needs watches. That also
				// restores a watch fsnotify dropped on IN_MOVE_SELF when the
				// path was refilled, such as a root replaced in place.
				m.watchDir(ev.Name, rootIDs, inside)
			}
			m.watchMu.Unlock()
			var changes []Change
			for _, rootID := range rootIDs {
				changes = append(changes, Change{RootID: rootID, RelPathHint: m.relHint(rootID, ev.Name)})
			}
			if len(changes) == 0 && ev.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
				changes = m.changesForMissingPath(ev.Name)
			}
			for rootID := range inside {
				changes = append(changes, Change{RootID: rootID})
			}
			for _, change := range changes {
				m.onChange(change)
			}
		case <-m.watchErrs:
			// Watch errors (notably inotify queue overflow) mean events may
			// have been lost; rebuild the watches and trigger a full rescan
			// of every tracked root.
			m.resyncWatches()
			m.notifyAllRoots()
		}
	}
}

// drainErrors receives watch errors and passes them to loop, folding errors
// that arrive while loop is busy into one. fsnotify sends some errors while
// holding the lock that Add and Remove take, so loop, which calls those, must
// not be the one receiving them.
func (m *Manager) drainErrors() {
	for err := range m.watcher.Errors {
		// fsnotify reports EINVAL when it removes the watch of a directory
		// that moved and was then deleted; the kernel had already dropped
		// the watch, and no events were lost.
		if errors.Is(err, syscall.EINVAL) {
			continue
		}
		select {
		case m.watchErrs <- struct{}{}:
		default:
		}
	}
}

func (m *Manager) isExactRoot(path string) bool {
	path = filepath.Clean(path)
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, root := range m.rootDirs {
		if root == path {
			return true
		}
	}
	return false
}

func isInternalStagingPath(path string) bool {
	return strings.HasPrefix(filepath.Base(path), ".syna-")
}

func (m *Manager) notifyAllRoots() {
	m.mu.Lock()
	rootIDs := make([]string, 0, len(m.rootDirs))
	for rootID := range m.rootDirs {
		rootIDs = append(rootIDs, rootID)
	}
	m.mu.Unlock()
	for _, rootID := range rootIDs {
		m.onChange(Change{RootID: rootID})
	}
}

func (m *Manager) rootsForEvent(path string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rootsForEventLocked(path)
}

func (m *Manager) rootsForEventLocked(path string) []string {
	path = filepath.Clean(path)
	current := path
	for {
		if candidates := m.dirRoots[current]; len(candidates) > 0 {
			var roots []string
			for rootID := range candidates {
				if m.pathMatchesRootLocked(rootID, path) {
					roots = append(roots, rootID)
				}
			}
			return roots
		}
		next := filepath.Dir(current)
		if next == current {
			return nil
		}
		current = next
	}
}

func (m *Manager) changesForMissingPath(path string) []Change {
	current := filepath.Dir(path)
	for {
		if current == "." || current == "/" || current == "" {
			return m.changesForExistingAncestor(filepath.Dir(path), path)
		}
		if _, err := os.Stat(current); err == nil {
			return m.changesForExistingAncestor(current, path)
		}
		next := filepath.Dir(current)
		if next == current {
			return nil
		}
		current = next
	}
}

func (m *Manager) changesForExistingAncestor(ancestor, path string) []Change {
	rootIDs := m.rootsForEvent(ancestor)
	changes := make([]Change, 0, len(rootIDs))
	for _, rootID := range rootIDs {
		changes = append(changes, Change{RootID: rootID, RelPathHint: m.nearestExistingAncestorHint(rootID, path)})
	}
	return changes
}

func (m *Manager) relHint(rootID, path string) string {
	m.mu.Lock()
	rootPath := m.rootDirs[rootID]
	m.mu.Unlock()
	if rootPath == "" {
		return ""
	}
	return relHint(rootPath, path)
}

func (m *Manager) nearestExistingAncestorHint(rootID, path string) string {
	m.mu.Lock()
	rootPath := m.rootDirs[rootID]
	m.mu.Unlock()
	if rootPath == "" {
		return ""
	}
	current := path
	for {
		if samePath(current, rootPath) {
			return ""
		}
		if _, err := os.Stat(current); err == nil {
			return relHint(rootPath, current)
		}
		next := filepath.Dir(current)
		if next == current {
			return ""
		}
		current = next
	}
}

func (m *Manager) pathMatchesRootLocked(rootID, path string) bool {
	rootPath := m.rootDirs[rootID]
	if rootPath == "" {
		return false
	}
	if samePath(path, rootPath) {
		return true
	}
	rootInfo, err := os.Stat(rootPath)
	if err != nil {
		return false
	}
	if rootInfo.IsDir() {
		return withinPath(rootPath, path)
	}
	return samePath(path, rootPath)
}

func relHint(rootPath, path string) string {
	if samePath(path, rootPath) {
		return ""
	}
	rootInfo, err := os.Stat(rootPath)
	if err == nil && !rootInfo.IsDir() {
		return ""
	}
	rel, err := filepath.Rel(rootPath, path)
	if err != nil {
		return ""
	}
	rel = filepath.Clean(rel)
	if rel == "." {
		return ""
	}
	return filepath.ToSlash(rel)
}

func samePath(a, b string) bool {
	return filepath.Clean(a) == filepath.Clean(b)
}

func withinPath(root, path string) bool {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if root == path {
		return true
	}
	prefix := root + string(os.PathSeparator)
	return strings.HasPrefix(path, prefix)
}

func isAlreadyWatched(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, os.ErrExist) || err.Error() == "file already exists"
}
