package automation

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/vm"
	"github.com/robfig/cron/v3"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

const (
	maxFieldPreviewBytes = 4096
	maxPreviewSamples    = 12
	maxExprNodes         = 64
	minIntervalDuration  = time.Minute
)

func mandatoryIgnoreDirs() []string {
	return []string{".git", ".qwg", "node_modules", "out", "vendor", "dist"}
}

func isMandatoryIgnoredName(name string) bool {
	if slices.Contains(mandatoryIgnoreDirs(), name) || name == ".DS_Store" {
		return true
	}
	return strings.HasSuffix(name, ".tmp") || strings.HasSuffix(name, ".swp") || strings.HasSuffix(name, "~")
}

func isValidWebhookSlug(slug string) bool {
	if len(slug) < 2 || len(slug) > 64 {
		return false
	}
	for i := range len(slug) {
		c := slug[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLower && !isDigit {
			return false
		}
		if !isLower && !isDigit && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func globalWatchBudget(softNofile int) int {
	if softNofile <= 0 {
		softNofile = DefaultSoftNofileLimit
	}
	return min(max(softNofile/4, 64), HardMaxGlobalWatchedDirs)
}

type noRangePatcher struct{ err error }

func (p *noRangePatcher) Visit(node *ast.Node) {
	if p.err != nil {
		return
	}
	if bn, ok := (*node).(*ast.BinaryNode); ok && bn.Operator == ".." {
		p.err = fmt.Errorf("%w: range operator '..' is forbidden in filter_expr", ErrInvalidAutomation)
	}
}

func safeExprOptions() []expr.Option {
	return []expr.Option{
		expr.Env(EventEnv{}),
		expr.DisableAllBuiltins(),
		expr.MaxNodes(maxExprNodes),
		expr.AsBool(),
		expr.Function("hasPrefix", func(p ...any) (any, error) {
			if len(p) != 2 {
				return false, fmt.Errorf("hasPrefix expects 2 args")
			}
			return strings.HasPrefix(fmt.Sprint(p[0]), fmt.Sprint(p[1])), nil
		}, new(func(string, string) bool)),
		expr.Function("hasSuffix", func(p ...any) (any, error) {
			if len(p) != 2 {
				return false, fmt.Errorf("hasSuffix expects 2 args")
			}
			return strings.HasSuffix(fmt.Sprint(p[0]), fmt.Sprint(p[1])), nil
		}, new(func(string, string) bool)),
		expr.Function("contains", func(p ...any) (any, error) {
			if len(p) != 2 {
				return false, fmt.Errorf("contains expects 2 args")
			}
			return strings.Contains(fmt.Sprint(p[0]), fmt.Sprint(p[1])), nil
		}, new(func(string, string) bool)),
		expr.Function("lower", func(p ...any) (any, error) {
			if len(p) != 1 {
				return "", fmt.Errorf("lower expects 1 arg")
			}
			return strings.ToLower(fmt.Sprint(p[0])), nil
		}, new(func(string) string)),
		expr.Function("upper", func(p ...any) (any, error) {
			if len(p) != 1 {
				return "", fmt.Errorf("upper expects 1 arg")
			}
			return strings.ToUpper(fmt.Sprint(p[0])), nil
		}, new(func(string) string)),
		expr.Function("trim", func(p ...any) (any, error) {
			if len(p) != 1 {
				return "", fmt.Errorf("trim expects 1 arg")
			}
			return strings.TrimSpace(fmt.Sprint(p[0])), nil
		}, new(func(string) string)),
		expr.Function("strLen", func(p ...any) (any, error) {
			if len(p) != 1 {
				return 0, fmt.Errorf("strLen expects 1 arg")
			}
			return utf8.RuneCountInString(fmt.Sprint(p[0])), nil
		}, new(func(string) int)),
		expr.Function("matchesGlob", func(p ...any) (any, error) {
			if len(p) != 2 {
				return false, fmt.Errorf("matchesGlob expects 2 args")
			}
			return matchPathGlob(fmt.Sprint(p[0]), fmt.Sprint(p[1])), nil
		}, new(func(string, string) bool)),
	}
}

// CompileFilterExpr compiles a DoS-hardened boolean filter expression over EventEnv.
func CompileFilterExpr(raw string) (*vm.Program, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if len(trimmed) > MaxFilterExprBytes {
		return nil, fmt.Errorf("%w: filter_expr exceeds %d bytes", ErrInvalidAutomation, MaxFilterExprBytes)
	}
	if strings.Contains(trimmed, "..") {
		return nil, fmt.Errorf("%w: range operator '..' is forbidden in filter_expr", ErrInvalidAutomation)
	}
	opts := safeExprOptions()
	prog, err := expr.Compile(trimmed, opts...)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid filter_expr: %w", ErrInvalidAutomation, err)
	}
	checker := &noRangePatcher{}
	node := prog.Node()
	ast.Walk(&node, checker)
	if checker.err != nil {
		return nil, checker.err
	}
	return prog, nil
}

// EvalFilterExpr evaluates a compiled filter expression against a truncated EventEnv.
func EvalFilterExpr(prog *vm.Program, env EventEnv) (bool, error) {
	if prog == nil {
		return true, nil
	}
	env = capEventEnv(env)
	out, err := expr.Run(prog, env)
	if err != nil {
		return false, err
	}
	b, ok := out.(bool)
	return ok && b, nil
}

func capEventEnv(env EventEnv) EventEnv {
	env.WebhookBody = capBytes(env.WebhookBody, maxFieldPreviewBytes)
	env.Path = capBytes(env.Path, maxFieldPreviewBytes)
	if len(env.ChangedFiles) > 128 {
		env.ChangedFiles = env.ChangedFiles[:128]
	}
	return env
}

func capBytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes]
}

func matchPathGlob(pattern, relPath string) bool {
	pat := path.Clean(strings.TrimPrefix(strings.ReplaceAll(pattern, "\\", "/"), "./"))
	target := path.Clean(strings.TrimPrefix(strings.ReplaceAll(relPath, "\\", "/"), "./"))
	if pat == "" || pat == "." || pat == "*" || pat == "**" {
		return true
	}
	if ok, _ := path.Match(pat, target); ok {
		return true
	}
	if suffix, ok := strings.CutPrefix(pat, "**/"); ok {
		if ok, _ := path.Match(suffix, path.Base(target)); ok {
			return true
		}
		if ok, _ := path.Match(suffix, target); ok {
			return true
		}
	}
	if strings.Contains(pat, "/**/") {
		parts := strings.SplitN(pat, "/**/", 2)
		if rest, ok := strings.CutPrefix(target, parts[0]+"/"); ok {
			if ok, _ := path.Match(parts[1], rest); ok {
				return true
			}
			if ok, _ := path.Match(parts[1], path.Base(rest)); ok {
				return true
			}
		}
	}
	return false
}

// ValidateDraft checks all trigger, filter, preflight, and fs_watch budget invariants.
func ValidateDraft(
	draft DraftInput,
	realHomeDir string,
	rules config.ToolRules,
	softNofile int,
	now time.Time,
) (ValidateDraftResult, *store.SchedulerJob) {
	res := ValidateDraftResult{Valid: true, NormalizedType: strings.ToLower(strings.TrimSpace(draft.TriggerType))}
	addErr := func(msg string) {
		res.Valid = false
		res.Errors = append(res.Errors, msg)
	}
	if strings.TrimSpace(draft.Name) == "" {
		addErr("name is required")
	}
	validateDraftPromptAndGraph(draft, realHomeDir, rules, addErr)
	if err := policy.ValidatePreflightScript(draft.PreflightScript, realHomeDir, rules); err != nil {
		addErr(err.Error())
	}
	if draft.MaxSteps < 0 || draft.MaxSteps > 100 {
		addErr("max_steps must be between 0 and 100")
	}
	if draft.MaxTokensIn < 0 || draft.MaxTokensOut < 0 {
		addErr("max_tokens_in and max_tokens_out must be >= 0")
	}
	if draft.MaxAttempts < 0 || draft.MaxAttempts > 5 {
		addErr("max_attempts must be between 0 and 5")
	}

	sched := validateDraftTrigger(draft, softNofile, now, &res, addErr)
	if res.Valid {
		a := draftToAutomation(draft)
		res.SpecSHA256 = store.ComputeAutomationSpecHash(a)
	}
	return res, sched
}

func validateDraftPromptAndGraph(draft DraftInput, realHomeDir string, rules config.ToolRules, addErr func(string)) {
	hasGraph := hasRawJSON(draft.GraphSpec)
	if !draft.NoAgent && !hasGraph && strings.TrimSpace(draft.Prompt) == "" {
		addErr("prompt is required when no_agent is false and graph_spec is omitted")
	}
	if !hasGraph {
		return
	}
	policyMode := config.ModeSandboxAuto
	if strings.TrimSpace(draft.PolicyMode) == string(config.ModeReadOnly) {
		policyMode = config.ModeReadOnly
	}
	_, gErrs := validateAutomationGraphSpec(draft.GraphSpec, policyMode, realHomeDir, rules)
	for _, msg := range gErrs {
		addErr(msg)
	}
}

func validateDraftTrigger(draft DraftInput, softNofile int, now time.Time, res *ValidateDraftResult, addErr func(string)) *store.SchedulerJob {
	switch store.AutomationTriggerType(res.NormalizedType) {
	case store.TriggerCron:
		sj, fires, err := validateCronConfig(draft.TriggerConfig, now)
		if err != nil {
			addErr(err.Error())
			return nil
		}
		res.NextFireTimes = fires
		return sj
	case store.TriggerInterval:
		sj, fires, err := validateIntervalConfig(draft.TriggerConfig, now)
		if err != nil {
			addErr(err.Error())
			return nil
		}
		res.NextFireTimes = fires
		return sj
	case store.TriggerOneshot:
		sj, fires, err := validateOneshotConfig(draft.TriggerConfig, now)
		if err != nil {
			addErr(err.Error())
			return nil
		}
		res.NextFireTimes = fires
		return sj
	case store.TriggerFSWatch:
		validateFSWatchDraft(draft, softNofile, res, addErr)
	case store.TriggerWebhook:
		validateWebhookDraft(draft, res, addErr)
	default:
		addErr(fmt.Sprintf("unsupported trigger_type %q", draft.TriggerType))
	}
	return nil
}

func validateCronConfig(raw json.RawMessage, now time.Time) (*store.SchedulerJob, []string, error) {
	var cfg CronTriggerConfig
	if err := json.Unmarshal(rawOrEmpty(raw), &cfg); err != nil {
		return nil, nil, fmt.Errorf("invalid cron trigger_config: %w", err)
	}
	tz := strings.TrimSpace(cfg.Timezone)
	if tz == "" {
		tz = "UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid timezone %q: %w", tz, err)
	}
	sched, err := cron.ParseStandard(strings.TrimSpace(cfg.Expr))
	if err != nil {
		return nil, nil, fmt.Errorf("invalid cron expr %q: %w", cfg.Expr, err)
	}
	fires := make([]string, 0, 3)
	cursor := now.In(loc)
	for range 3 {
		cursor = sched.Next(cursor)
		fires = append(fires, cursor.UTC().Format(time.RFC3339))
	}
	return &store.SchedulerJob{
		Timezone:      tz,
		ScheduleSpec:  strings.TrimSpace(cfg.Expr),
		GraceMS:       cfg.GraceMS,
		MisfirePolicy: normalizeMisfire(cfg.MisfirePolicy),
	}, fires, nil
}

func validateIntervalConfig(raw json.RawMessage, now time.Time) (*store.SchedulerJob, []string, error) {
	var cfg IntervalTriggerConfig
	if err := json.Unmarshal(rawOrEmpty(raw), &cfg); err != nil {
		return nil, nil, fmt.Errorf("invalid interval trigger_config: %w", err)
	}
	dur, err := time.ParseDuration(strings.TrimSpace(cfg.Every))
	if err != nil || dur < minIntervalDuration {
		return nil, nil, fmt.Errorf("interval every must be a valid Go duration >= 1m (got %q)", cfg.Every)
	}
	fires := make([]string, 0, 3)
	cursor := now.UTC()
	for range 3 {
		cursor = cursor.Add(dur)
		fires = append(fires, cursor.Format(time.RFC3339))
	}
	return &store.SchedulerJob{
		Timezone:      "UTC",
		ScheduleSpec:  dur.String(),
		GraceMS:       cfg.GraceMS,
		MisfirePolicy: normalizeMisfire(cfg.MisfirePolicy),
	}, fires, nil
}

func validateOneshotConfig(raw json.RawMessage, now time.Time) (*store.SchedulerJob, []string, error) {
	var cfg OneshotTriggerConfig
	if err := json.Unmarshal(rawOrEmpty(raw), &cfg); err != nil {
		return nil, nil, fmt.Errorf("invalid oneshot trigger_config: %w", err)
	}
	ts, err := time.Parse(time.RFC3339, strings.TrimSpace(cfg.RunAt))
	if err != nil {
		return nil, nil, fmt.Errorf("oneshot run_at must be RFC3339 (got %q)", cfg.RunAt)
	}
	if !ts.After(now) {
		return nil, nil, fmt.Errorf("oneshot run_at %q must be in the future", cfg.RunAt)
	}
	tz := strings.TrimSpace(cfg.Timezone)
	if tz == "" {
		tz = "UTC"
	}
	return &store.SchedulerJob{
		Timezone:      tz,
		ScheduleSpec:  ts.UTC().Format(time.RFC3339),
		GraceMS:       cfg.GraceMS,
		MisfirePolicy: normalizeMisfire(cfg.MisfirePolicy),
	}, []string{ts.UTC().Format(time.RFC3339)}, nil
}

func validateFSWatchDraft(draft DraftInput, softNofile int, res *ValidateDraftResult, addErr func(string)) {
	var cfg FSWatchTriggerConfig
	if err := json.Unmarshal(rawOrEmpty(draft.TriggerConfig), &cfg); err != nil {
		addErr("invalid fs_watch trigger_config: " + err.Error())
		return
	}
	if strings.TrimSpace(cfg.FilterExpr) != "" {
		if _, err := CompileFilterExpr(cfg.FilterExpr); err != nil {
			addErr(err.Error())
		} else {
			res.FilterCompiled = true
		}
	}
	root := strings.TrimSpace(draft.WorkspacePath)
	if cfg.RootDir != "" {
		root = filepath.Join(root, filepath.Clean(cfg.RootDir))
	}
	if root == "" {
		addErr("workspace_path is required for fs_watch")
		return
	}
	dirs, ignored, samples, err := walkFSWatchSafe(root, cfg.Include, cfg.Exclude, MaxWatchedDirsPerAutomation)
	if err != nil {
		addErr(err.Error())
		return
	}
	budget := globalWatchBudget(softNofile)
	if len(dirs) > budget {
		addErr(fmt.Sprintf("fs_watch directory count %d exceeds global budget %d", len(dirs), budget))
		return
	}
	res.WatchedDirCount = len(dirs)
	res.IgnoredDirs = ignored
	res.MatchedFilesSample = samples
}

func validateWebhookDraft(draft DraftInput, res *ValidateDraftResult, addErr func(string)) {
	var cfg WebhookTriggerConfig
	if err := json.Unmarshal(rawOrEmpty(draft.TriggerConfig), &cfg); err != nil {
		addErr("invalid webhook trigger_config: " + err.Error())
		return
	}
	slug := strings.TrimSpace(draft.WebhookSlug)
	if slug == "" {
		slug = strings.TrimSpace(cfg.Slug)
	}
	if slug != "" && !isValidWebhookSlug(slug) {
		addErr("webhook slug must match ^[a-z0-9][a-z0-9_-]{1,63}$")
	}
	if strings.TrimSpace(cfg.FilterExpr) != "" {
		if _, err := CompileFilterExpr(cfg.FilterExpr); err != nil {
			addErr(err.Error())
		} else {
			res.FilterCompiled = true
		}
	}
}

// walkFSWatchSafe traverses root using os.Lstat, never following directory symlinks,
// skipping mandatory auto-ignored directories, and enforcing maxDirs.
func walkFSWatchSafe(root string, include, exclude []string, maxDirs int) (dirs, ignored, samples []string, err error) {
	info, err := os.Lstat(root)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("fs_watch root unavailable: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, nil, nil, fmt.Errorf("%w: fs_watch root must be a real directory (not a symlink)", ErrInvalidAutomation)
	}

	st := &fsWalkState{
		root:       root,
		include:    include,
		exclude:    exclude,
		maxDirs:    maxDirs,
		ignoredSet: make(map[string]struct{}),
	}
	if err = filepath.WalkDir(root, st.visit); err != nil {
		return nil, nil, nil, err
	}
	for name := range st.ignoredSet {
		ignored = append(ignored, name)
	}
	slices.Sort(ignored)
	return st.dirs, ignored, st.samples, nil
}

type fsWalkState struct {
	root       string
	include    []string
	exclude    []string
	maxDirs    int
	dirs       []string
	samples    []string
	ignoredSet map[string]struct{}
}

func (s *fsWalkState) visit(p string, d fs.DirEntry, walkErr error) error {
	if walkErr != nil {
		return nil //nolint:nilerr // unreadable entries are skipped gracefully during walk.
	}
	if p == s.root {
		s.dirs = append(s.dirs, p)
		return nil
	}
	if d.Type()&os.ModeSymlink != 0 {
		if d.IsDir() {
			return filepath.SkipDir
		}
		return nil
	}
	rel, _ := filepath.Rel(s.root, p)
	rel = filepath.ToSlash(rel)
	if d.IsDir() {
		return s.visitDir(p, d.Name(), rel)
	}
	if !isMandatoryIgnoredName(d.Name()) && !matchesAnyGlob(s.exclude, rel) &&
		(len(s.include) == 0 || matchesAnyGlob(s.include, rel)) && len(s.samples) < maxPreviewSamples {
		s.samples = append(s.samples, rel)
	}
	return nil
}

func (s *fsWalkState) visitDir(p, name, rel string) error {
	if isMandatoryIgnoredName(name) || matchesAnyGlob(s.exclude, rel) {
		s.ignoredSet[name] = struct{}{}
		return filepath.SkipDir
	}
	if len(s.dirs) >= s.maxDirs {
		return fmt.Errorf("%w: fs_watch exceeds max %d directories per automation", ErrInvalidAutomation, s.maxDirs)
	}
	s.dirs = append(s.dirs, p)
	return nil
}

func matchesAnyGlob(globs []string, rel string) bool {
	for _, g := range globs {
		if matchPathGlob(g, rel) {
			return true
		}
	}
	return false
}

func normalizeMisfire(m string) string {
	if strings.EqualFold(strings.TrimSpace(m), "skip") {
		return "skip"
	}
	return "run_once"
}

func hasRawJSON(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed != "" && trimmed != "null"
}

func validateAutomationGraphSpec(
	raw json.RawMessage,
	policyMode config.ApprovalMode,
	realHomeDir string,
	rules config.ToolRules,
) (string, []string) {
	specs, canonical, err := store.ParseAndValidateAutomationGraphSpec(string(raw))
	if err != nil {
		return "", []string{err.Error()}
	}
	var errs []string
	for _, s := range specs {
		if policyMode == config.ModeReadOnly {
			if s.Role == store.AgentRoleCoder {
				errs = append(errs, fmt.Sprintf("graph_spec node %q: role='coder' is forbidden in read-only policy_mode", s.NodeKey))
			}
			if s.Role == store.AgentRoleCode && !s.IsReadOnlyCode() {
				errs = append(errs, fmt.Sprintf("graph_spec node %q: mutating code node (read_only=false) is forbidden in read-only policy_mode", s.NodeKey))
			}
		}
		if s.Role == store.AgentRoleCode {
			if cmdErr := policy.ValidatePreflightScript(s.Command, realHomeDir, rules); cmdErr != nil {
				errs = append(errs, fmt.Sprintf("graph_spec code node %q: %s", s.NodeKey, cmdErr.Error()))
			}
		}
	}
	if len(errs) > 0 {
		return "", errs
	}
	return canonical, nil
}

func rawOrEmpty(raw json.RawMessage) []byte {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return []byte("{}")
	}
	return raw
}

func canonicalGraphSpecFromRaw(raw json.RawMessage) string {
	if !hasRawJSON(raw) {
		return ""
	}
	_, canon, err := store.ParseAndValidateAutomationGraphSpec(string(raw))
	if err != nil {
		return strings.TrimSpace(string(raw))
	}
	return canon
}

func draftToAutomation(d DraftInput) store.Automation {
	policyMode := config.ModeSandboxAuto
	if d.PolicyMode == string(config.ModeReadOnly) {
		policyMode = config.ModeReadOnly
	}
	var slug *string
	if s := strings.TrimSpace(d.WebhookSlug); s != "" {
		slug = &s
	}
	return store.Automation{
		Name:                   strings.TrimSpace(d.Name),
		Description:            strings.TrimSpace(d.Description),
		ProjectID:              d.ProjectID,
		WorkspacePath:          strings.TrimSpace(d.WorkspacePath),
		TriggerType:            store.AutomationTriggerType(strings.ToLower(strings.TrimSpace(d.TriggerType))),
		TriggerConfigJSON:      string(rawOrEmpty(d.TriggerConfig)),
		Prompt:                 d.Prompt,
		GraphSpecJSON:          canonicalGraphSpecFromRaw(d.GraphSpec),
		SessionMode:            d.SessionMode,
		PolicyMode:             policyMode,
		ModelID:                d.ModelID,
		ReasoningEffort:        d.ReasoningEffort,
		PreflightScript:        d.PreflightScript,
		NoAgent:                d.NoAgent,
		CheckpointGit:          d.CheckpointGit,
		AllowUnscreenedWebhook: d.AllowUnscreenedWebhook,
		SecretBindingsJSON:     marshalSecretBindings(d.SecretBindings),
		IdleTimeoutSec:         d.IdleTimeoutSec,
		RetentionRuns:          d.RetentionRuns,
		MaxRunsPerHour:         d.MaxRunsPerHour,
		NotifyPolicy:           d.NotifyPolicy,
		AllowOnBattery:         d.AllowOnBattery,
		WebhookSlug:            slug,
		MaxSteps:               d.MaxSteps,
		MaxTokensIn:            d.MaxTokensIn,
		MaxTokensOut:           d.MaxTokensOut,
		MaxAttempts:            d.MaxAttempts,
	}
}
