package automation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/expr-lang/expr/vm"
	"github.com/fsnotify/fsnotify"

	"github.com/qwegnai/qwegn-agent/internal/store"
)

const (
	defaultDebounceDelay   = 750 * time.Millisecond
	postRunSuppressCooloff = 5 * time.Second
)

type watchEntry struct {
	automationID  string
	workspacePath string
	rootDir       string
	include       []string
	exclude       []string
	filterProg    *vm.Program
	debounce      time.Duration
	dirs          []string

	timer   *time.Timer
	pending map[string]string // relPath -> eventOp
}

type wsSuppression struct {
	active int
	until  time.Time
}

type fsWatchManager struct {
	watcher *fsnotify.Watcher
	budget  int
	nowFn   func() time.Time
	logger  *slog.Logger
	onFire  func(automationID string, env EventEnv)

	mu         sync.Mutex
	entries    map[string]*watchEntry
	dirRefs    map[string]int
	suppressed map[string]*wsSuppression
	closed     bool
}

func newFSWatchManager(softNofile int, nowFn func() time.Time, logger *slog.Logger, onFire func(string, EventEnv)) (*fsWatchManager, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("automation: create fsnotify watcher: %w", err)
	}
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &fsWatchManager{
		watcher:    w,
		budget:     globalWatchBudget(softNofile),
		nowFn:      nowFn,
		logger:     logger,
		onFire:     onFire,
		entries:    make(map[string]*watchEntry),
		dirRefs:    make(map[string]int),
		suppressed: make(map[string]*wsSuppression),
	}, nil
}

func (f *fsWatchManager) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-f.watcher.Events:
			if !ok {
				return
			}
			f.handleEvent(ev)
		case err, ok := <-f.watcher.Errors:
			if !ok {
				return
			}
			f.logger.Warn("automation: fsnotify error", "err", err)
		}
	}
}

func (f *fsWatchManager) close() {
	f.mu.Lock()
	f.closed = true
	for _, entry := range f.entries {
		if entry.timer != nil {
			entry.timer.Stop()
			entry.timer = nil
		}
	}
	f.mu.Unlock()
	_ = f.watcher.Close()
}

func (f *fsWatchManager) watchedDirCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.dirRefs)
}

func (f *fsWatchManager) globalBudget() int {
	return f.budget
}

// SuppressWorkspace marks workspacePath suppressed for the duration of a run and
// starts a 5s post-run cooldown once the returned release closure runs.
func (f *fsWatchManager) SuppressWorkspace(workspacePath string) func() {
	ws := filepath.Clean(strings.TrimSpace(workspacePath))
	if ws == "" {
		return func() {}
	}
	f.mu.Lock()
	s := f.suppressed[ws]
	if s == nil {
		s = &wsSuppression{}
		f.suppressed[ws] = s
	}
	s.active++
	f.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			f.mu.Lock()
			if cur := f.suppressed[ws]; cur != nil {
				if cur.active > 0 {
					cur.active--
				}
				cur.until = f.nowFn().UTC().Add(postRunSuppressCooloff)
			}
			f.mu.Unlock()
		})
	}
}

func (f *fsWatchManager) isWorkspaceSuppressedLocked(ws string, now time.Time) bool {
	s := f.suppressed[filepath.Clean(ws)]
	if s == nil {
		return false
	}
	return s.active > 0 || now.Before(s.until)
}

func (f *fsWatchManager) register(a store.Automation) error {
	if a.TriggerType != store.TriggerFSWatch {
		return nil
	}
	cfg, prog, root, debounce, err := parseFSWatchSpec(a)
	if err != nil {
		return err
	}
	dirs, _, _, err := walkFSWatchSafe(root, cfg.Include, cfg.Exclude, MaxWatchedDirsPerAutomation)
	if err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return errors.New("automation: fs watcher closed")
	}
	f.unregisterLocked(a.ID)
	added, err := f.addDirsRefCountedLocked(dirs)
	if err != nil {
		return err
	}
	f.entries[a.ID] = &watchEntry{
		automationID:  a.ID,
		workspacePath: filepath.Clean(a.WorkspacePath),
		rootDir:       root,
		include:       slices.Clone(cfg.Include),
		exclude:       slices.Clone(cfg.Exclude),
		filterProg:    prog,
		debounce:      debounce,
		dirs:          added,
		pending:       make(map[string]string),
	}
	return nil
}

func parseFSWatchSpec(a store.Automation) (FSWatchTriggerConfig, *vm.Program, string, time.Duration, error) {
	var cfg FSWatchTriggerConfig
	if err := json.Unmarshal([]byte(a.TriggerConfigJSON), &cfg); err != nil {
		return cfg, nil, "", 0, fmt.Errorf("%w: invalid fs_watch config: %w", ErrInvalidAutomation, err)
	}
	prog, err := CompileFilterExpr(cfg.FilterExpr)
	if err != nil {
		return cfg, nil, "", 0, err
	}
	root := filepath.Clean(a.WorkspacePath)
	if strings.TrimSpace(cfg.RootDir) != "" {
		root = filepath.Clean(filepath.Join(root, cfg.RootDir))
	}
	debounce := defaultDebounceDelay
	if cfg.DebounceMS >= 100 && cfg.DebounceMS <= 30000 {
		debounce = time.Duration(cfg.DebounceMS) * time.Millisecond
	}
	return cfg, prog, root, debounce, nil
}

func (f *fsWatchManager) addDirsRefCountedLocked(dirs []string) ([]string, error) {
	newDirs := 0
	for _, d := range dirs {
		if f.dirRefs[d] == 0 {
			newDirs++
		}
	}
	if len(f.dirRefs)+newDirs > f.budget {
		return nil, fmt.Errorf("%w: global fs_watch budget exceeded (%d/%d)", ErrInvalidAutomation, len(f.dirRefs)+newDirs, f.budget)
	}
	added := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if f.dirRefs[d] == 0 {
			if err := f.watcher.Add(d); err != nil {
				for _, prev := range added {
					f.decDirRefLocked(prev)
				}
				return nil, fmt.Errorf("automation: watch %s: %w", d, err)
			}
		}
		f.dirRefs[d]++
		added = append(added, d)
	}
	return added, nil
}

func (f *fsWatchManager) unregister(automationID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unregisterLocked(automationID)
}

func (f *fsWatchManager) unregisterLocked(automationID string) {
	entry, ok := f.entries[automationID]
	if !ok {
		return
	}
	delete(f.entries, automationID)
	if entry.timer != nil {
		entry.timer.Stop()
		entry.timer = nil
	}
	for _, d := range entry.dirs {
		f.decDirRefLocked(d)
	}
}

func (f *fsWatchManager) decDirRefLocked(dir string) {
	f.dirRefs[dir]--
	if f.dirRefs[dir] <= 0 {
		delete(f.dirRefs, dir)
		_ = f.watcher.Remove(dir)
	}
}

func (f *fsWatchManager) handleEvent(ev fsnotify.Event) {
	cleanPath := filepath.Clean(ev.Name)
	base := filepath.Base(cleanPath)
	if isMandatoryIgnoredName(base) {
		return
	}
	now := f.nowFn().UTC()

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return
	}
	for _, entry := range f.entries {
		f.matchAndQueueLocked(entry, ev, cleanPath, now)
	}
}

func (f *fsWatchManager) matchAndQueueLocked(entry *watchEntry, ev fsnotify.Event, cleanPath string, now time.Time) {
	rel, err := filepath.Rel(entry.rootDir, cleanPath)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return
	}
	relSlash := filepath.ToSlash(rel)
	if containsIgnoredSegment(relSlash) || matchesAnyGlob(entry.exclude, relSlash) {
		return
	}
	if f.isWorkspaceSuppressedLocked(entry.workspacePath, now) {
		return
	}
	if ev.Has(fsnotify.Create) {
		f.maybeWatchNewSubdirLocked(entry, cleanPath)
	}
	if len(entry.include) > 0 && !matchesAnyGlob(entry.include, relSlash) {
		return
	}
	entry.pending[relSlash] = strings.ToLower(ev.Op.String())
	if entry.timer == nil {
		id := entry.automationID
		entry.timer = time.AfterFunc(entry.debounce, func() {
			f.flushEntry(id)
		})
	}
}

func (f *fsWatchManager) maybeWatchNewSubdirLocked(entry *watchEntry, p string) {
	info, err := os.Lstat(p)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return
	}
	if slices.Contains(entry.dirs, p) || len(entry.dirs) >= MaxWatchedDirsPerAutomation {
		return
	}
	if f.dirRefs[p] == 0 && len(f.dirRefs) >= f.budget {
		return
	}
	if f.dirRefs[p] == 0 {
		if err := f.watcher.Add(p); err != nil {
			return
		}
	}
	f.dirRefs[p]++
	entry.dirs = append(entry.dirs, p)
}

func (f *fsWatchManager) flushEntry(automationID string) {
	f.mu.Lock()
	entry, ok := f.entries[automationID]
	if !ok || f.closed {
		f.mu.Unlock()
		return
	}
	entry.timer = nil
	if len(entry.pending) == 0 {
		f.mu.Unlock()
		return
	}
	if f.isWorkspaceSuppressedLocked(entry.workspacePath, f.nowFn().UTC()) {
		clear(entry.pending)
		f.mu.Unlock()
		return
	}
	files := make([]string, 0, len(entry.pending))
	lastOp := ""
	for rel, op := range entry.pending {
		files = append(files, rel)
		lastOp = op
	}
	clear(entry.pending)
	slices.Sort(files)
	env := EventEnv{
		Timestamp:     f.nowFn().UTC().Format(time.RFC3339),
		TriggerKind:   string(store.TriggerFSWatch),
		AutomationID:  entry.automationID,
		WorkspacePath: entry.workspacePath,
		Path:          files[0],
		ChangedFiles:  files,
		Event:         lastOp,
	}
	prog := entry.filterProg
	f.mu.Unlock()

	if matched, err := EvalFilterExpr(prog, env); err != nil || !matched {
		return
	}
	if f.onFire != nil {
		f.onFire(automationID, env)
	}
}

func containsIgnoredSegment(relSlash string) bool {
	return slices.ContainsFunc(strings.Split(relSlash, "/"), isMandatoryIgnoredName)
}
