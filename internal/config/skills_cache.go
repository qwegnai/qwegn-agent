package config

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const defaultSkillCatalogTTL = 2 * time.Second

// SkillReloadSummary reports the refreshed skill catalog and changes since the previous snapshot.
type SkillReloadSummary struct {
	Skills   []SkillEntry `json:"skills"`
	Added    []string     `json:"added"`
	Updated  []string     `json:"updated"`
	Removed  []string     `json:"removed"`
	Total    int          `json:"total"`
	Revision uint64       `json:"revision"`
}

// SkillCatalogOption configures a SkillCatalog instance.
type SkillCatalogOption func(*SkillCatalog)

// WithSkillCatalogTTL overrides the cache TTL used by Get.
func WithSkillCatalogTTL(d time.Duration) SkillCatalogOption {
	return func(c *SkillCatalog) {
		if d > 0 {
			c.ttl = d
		}
	}
}

// WithSkillCatalogClock overrides the clock used for TTL checks.
func WithSkillCatalogClock(fn func() time.Time) SkillCatalogOption {
	return func(c *SkillCatalog) {
		if fn != nil {
			c.nowFn = fn
		}
	}
}

// WithBuiltinSkills enables embedded built-in skills (such as builtin://automation/SKILL.md).
func WithBuiltinSkills() SkillCatalogOption {
	return func(c *SkillCatalog) {
		c.includeBuiltins = true
	}
}

type cachedSkillScope struct {
	skills   []SkillEntry
	loadedAt time.Time
	revision uint64
}

// SkillCatalog caches discovered SKILL.md metadata per (workspace, home) scope
// while supporting explicit Reload diffing and fresh ReadBody disk reads.
type SkillCatalog struct {
	mu              sync.RWMutex
	ttl             time.Duration
	nowFn           func() time.Time
	includeBuiltins bool
	byScope         map[string]cachedSkillScope
}

// NewSkillCatalog constructs a thread-safe SkillCatalog with optional TTL/clock overrides.
func NewSkillCatalog(opts ...SkillCatalogOption) *SkillCatalog {
	c := &SkillCatalog{
		ttl:     defaultSkillCatalogTTL,
		nowFn:   time.Now,
		byScope: make(map[string]cachedSkillScope),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// Get returns cached skill entries for (workspacePath, homeDir) when fresh within TTL,
// otherwise rescans disk and updates the cached snapshot.
func (c *SkillCatalog) Get(workspacePath, homeDir string) ([]SkillEntry, uint64) {
	key := skillScopeKey(workspacePath, homeDir)
	now := c.nowFn()

	c.mu.RLock()
	if snap, ok := c.byScope[key]; ok && now.Sub(snap.loadedAt) < c.ttl {
		out := slices.Clone(snap.skills)
		rev := snap.revision
		c.mu.RUnlock()
		return out, rev
	}
	c.mu.RUnlock()

	fresh := discoverSkills(workspacePath, homeDir, c.includeBuiltins)
	if fresh == nil {
		fresh = []SkillEntry{}
	}

	c.mu.Lock()
	prev, hadPrev := c.byScope[key]
	rev := nextSkillRevision(prev, hadPrev, fresh)
	c.byScope[key] = cachedSkillScope{
		skills:   slices.Clone(fresh),
		loadedAt: c.nowFn(),
		revision: rev,
	}
	c.mu.Unlock()
	return slices.Clone(fresh), rev
}

// Reload forces an immediate disk rescan and returns the diff against the previous cached snapshot.
func (c *SkillCatalog) Reload(workspacePath, homeDir string) SkillReloadSummary {
	key := skillScopeKey(workspacePath, homeDir)
	fresh := discoverSkills(workspacePath, homeDir, c.includeBuiltins)
	if fresh == nil {
		fresh = []SkillEntry{}
	}

	c.mu.Lock()
	prev, hadPrev := c.byScope[key]
	var added, updated, removed []string
	if hadPrev {
		added, updated, removed = DiffSkillHashes(prev.skills, fresh)
	} else {
		added, updated, removed = []string{}, []string{}, []string{}
	}
	rev := nextSkillRevision(prev, hadPrev, fresh)
	c.byScope[key] = cachedSkillScope{
		skills:   slices.Clone(fresh),
		loadedAt: c.nowFn(),
		revision: rev,
	}
	c.mu.Unlock()

	return SkillReloadSummary{
		Skills:   slices.Clone(fresh),
		Added:    added,
		Updated:  updated,
		Removed:  removed,
		Total:    len(fresh),
		Revision: rev,
	}
}

// ReadBody resolves name via Get (reloading once if missing or deleted on disk)
// and reads the bounded SKILL.md body fresh from disk.
func (c *SkillCatalog) ReadBody(workspacePath, homeDir, name string) (SkillEntry, string, error) {
	target := strings.ToLower(strings.TrimSpace(name))
	if target == "" {
		return SkillEntry{}, "", errors.New("config: skill name must not be empty")
	}

	skills, _ := c.Get(workspacePath, homeDir)
	if entry, ok := findSkillEntry(skills, target); ok {
		raw, err := readSkillEntryBody(entry, maxSkillBodyBytes)
		if err == nil {
			return entry, string(raw), nil
		}
		if !os.IsNotExist(err) {
			return SkillEntry{}, "", err
		}
	}

	reloaded := c.Reload(workspacePath, homeDir)
	entry, ok := findSkillEntry(reloaded.Skills, target)
	if !ok {
		return SkillEntry{}, "", os.ErrNotExist
	}
	raw, err := readSkillEntryBody(entry, maxSkillBodyBytes)
	if err != nil {
		return SkillEntry{}, "", err
	}
	return entry, string(raw), nil
}

// DiffSkillHashes compares two skill snapshots by canonical lowercase name and ContentHash,
// returning sorted non-nil added, updated, and removed display names.
func DiffSkillHashes(prev, next []SkillEntry) (added, updated, removed []string) {
	prevByName := make(map[string]SkillEntry, len(prev))
	for _, e := range prev {
		prevByName[strings.ToLower(strings.TrimSpace(e.Name))] = e
	}
	nextByName := make(map[string]SkillEntry, len(next))
	for _, e := range next {
		nextByName[strings.ToLower(strings.TrimSpace(e.Name))] = e
	}

	added = []string{}
	updated = []string{}
	removed = []string{}
	for norm, ne := range nextByName {
		pe, exists := prevByName[norm]
		if !exists {
			added = append(added, ne.Name)
			continue
		}
		if pe.ContentHash != ne.ContentHash {
			updated = append(updated, ne.Name)
		}
	}
	for norm, pe := range prevByName {
		if _, exists := nextByName[norm]; !exists {
			removed = append(removed, pe.Name)
		}
	}
	sort.Strings(added)
	sort.Strings(updated)
	sort.Strings(removed)
	return added, updated, removed
}

func nextSkillRevision(prev cachedSkillScope, hadPrev bool, fresh []SkillEntry) uint64 {
	if !hadPrev {
		return 1
	}
	added, updated, removed := DiffSkillHashes(prev.skills, fresh)
	if len(added)+len(updated)+len(removed) > 0 {
		return prev.revision + 1
	}
	return prev.revision
}

func findSkillEntry(entries []SkillEntry, normName string) (SkillEntry, bool) {
	for _, e := range entries {
		if strings.ToLower(strings.TrimSpace(e.Name)) == normName {
			return e, true
		}
	}
	return SkillEntry{}, false
}

// CanonicalSkillWorkspace normalizes workspacePath (expanding ~, resolving symlinks when present, and cleaning).
func CanonicalSkillWorkspace(workspacePath string) string {
	ws := strings.TrimSpace(workspacePath)
	if ws == "" {
		return ""
	}
	if expanded, err := ExpandTilde(ws); err == nil {
		ws = expanded
	}
	if resolved, err := filepath.EvalSymlinks(ws); err == nil {
		ws = resolved
	}
	return filepath.Clean(ws)
}

func skillScopeKey(workspacePath, homeDir string) string {
	ws := CanonicalSkillWorkspace(workspacePath)
	home := strings.TrimSpace(homeDir)
	if home == "" {
		if detected, err := os.UserHomeDir(); err == nil {
			home = detected
		}
	}
	if home != "" {
		if resolved, err := filepath.EvalSymlinks(home); err == nil {
			home = resolved
		}
		home = filepath.Clean(home)
	}
	return ws + "\x00" + home
}
