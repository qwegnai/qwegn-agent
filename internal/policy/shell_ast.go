package policy

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"mvdan.cc/sh/v3/syntax"
)

// ShellCall is one unwrapped binary invocation found in the AST, with its
// post-binary arguments (wrapper commands like env/nohup/xargs already stripped).
type ShellCall struct {
	Bin  string
	Args []string
}

// SimpleShellCall is one strictly literal CallExpr extracted from a simple or
// compound-simple (&& / ;) command with zero redirects, pipes, or expansions.
type SimpleShellCall struct {
	Program   string
	Args      []string
	Canonical string
}

// ParsedShell captures POSIX AST analysis for red-line checks and simple-command allow-glob gating.
type ParsedShell struct {
	Simple         bool
	CompoundSimple bool
	Program        string
	Args           []string
	Canonical      string
	Commands       []string          // Unwrapped binary basenames across the full AST.
	Calls          []ShellCall       // Same invocations with arguments, for subcommand-aware risk classification.
	SimpleCalls    []SimpleShellCall // Strictly literal calls when CompoundSimple is true.
	RedLineHit     string            // Non-empty when a local hard red-line matched.
	RejectReason   string            // Non-empty when Simple == false.
}

// ParseShellCommand parses command with LangPOSIX (falling back to LangBash for deny inspection)
// and computes exact AST safety metadata per Spec 02 §5.3.
func ParseShellCommand(command string) (ParsedShell, error) {
	return ParseShellCommandWithHome(command, "")
}

// ParseShellCommandWithHome parses command and checks expanded sensitive paths under realHomeDir.
func ParseShellCommandWithHome(command, realHomeDir string) (ParsedShell, error) {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return ParsedShell{RejectReason: "empty command"}, fmt.Errorf("policy: empty shell command")
	}

	posixParser := syntax.NewParser(syntax.Variant(syntax.LangPOSIX))
	file, err := posixParser.Parse(strings.NewReader(trimmed), "")
	posixOK := err == nil

	if !posixOK {
		bashParser := syntax.NewParser(syntax.Variant(syntax.LangBash))
		bashFile, bashErr := bashParser.Parse(strings.NewReader(trimmed), "")
		if bashErr == nil {
			file = bashFile
		}
	}

	res := ParsedShell{}
	if !posixOK {
		res.RejectReason = "failed LangPOSIX parse"
	}

	if file != nil {
		res.Commands, res.Calls, res.RedLineHit = inspectAST(file, trimmed, realHomeDir)
		if posixOK {
			extractSimpleCommand(file, &res)
			populateCompoundSimple(file, &res)
		}
	} else {
		res.RedLineHit = detectRawRedLine(trimmed, realHomeDir)
	}

	if res.RedLineHit == "" {
		res.RedLineHit = detectRawRedLine(trimmed, realHomeDir)
	}
	if res.RedLineHit != "" {
		res.CompoundSimple = false
		res.SimpleCalls = nil
		if !res.Simple {
			res.Canonical = ""
		}
	}
	return res, nil
}

// CheckSecretShellExfil blocks reflection builtins, indirect execution, and direct secret
// or /dev/fd/N exfiltration when a shell command binds Vault secrets.
func CheckSecretShellExfil(parsed ParsedShell, rawCmd string, boundNames []string) string {
	for _, call := range parsed.Calls {
		bin := strings.ToLower(call.Bin)
		switch bin {
		case "env", "printenv", "set", "export", "declare", "typeset", "compgen",
			"eval", "exec", "source", ".", "alias",
			"echo", "printf", "cat", "head", "tail", "od", "xxd", "hexdump",
			"base64", "strings", "ln", "tee":
			return fmt.Sprintf("command %q is forbidden when vault secrets are bound", call.Bin)
		case "git":
			if hasDangerousGitSecretFlag(call.Args) {
				return "git config overrides are forbidden when vault secrets are bound"
			}
		}
	}
	low := strings.ToLower(rawCmd)
	if strings.Contains(low, "${!") || strings.Contains(low, "set -x") || strings.Contains(low, "set -o xtrace") {
		return "indirect variable expansion or xtrace is forbidden when vault secrets are bound"
	}
	for _, name := range boundNames {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			continue
		}
		if strings.Contains(rawCmd, "$"+trimmed) || strings.Contains(rawCmd, "${"+trimmed) {
			return fmt.Sprintf("direct shell expansion of secret %q is forbidden", trimmed)
		}
	}
	return ""
}

func hasDangerousGitSecretFlag(args []string) bool {
	for i := range args {
		a := args[i]
		if a == "-c" || strings.HasPrefix(a, "-c") || a == "--config-env" || strings.HasPrefix(a, "--config-env=") {
			return true
		}
		if i > 0 && !strings.HasPrefix(a, "-") && strings.EqualFold(a, "config") {
			return true
		}
	}
	return false
}

// MatchShellGlob matches pattern against canonical command text where '*' matches any rune sequence
// (including '/') and '?' matches any single rune.
func MatchShellGlob(pattern, text string) bool {
	p := []rune(strings.TrimSpace(pattern))
	s := []rune(strings.TrimSpace(text))
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0

	for si < len(s) {
		switch {
		case pi < len(p) && (p[pi] == '?' || p[pi] == s[si]):
			pi++
			si++
		case pi < len(p) && p[pi] == '*':
			starIdx = pi
			matchIdx = si
			pi++
		case starIdx != -1:
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

func extractSimpleCommand(file *syntax.File, out *ParsedShell) {
	if len(file.Stmts) != 1 {
		out.RejectReason = "multiple shell statements"
		return
	}
	stmt := file.Stmts[0]
	if stmt.Background {
		out.RejectReason = "background operator '&' not allowed for allow-globs"
		return
	}
	if stmt.Negated {
		out.RejectReason = "negated command '!' not allowed for allow-globs"
		return
	}
	if len(stmt.Redirs) > 0 {
		out.RejectReason = "shell redirection not allowed for allow-globs"
		return
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok {
		out.RejectReason = "compound shell construct not allowed for allow-globs"
		return
	}
	if len(call.Assigns) > 0 {
		out.RejectReason = "inline environment assignments not allowed for allow-globs"
		return
	}
	if len(call.Args) == 0 {
		out.RejectReason = "missing command arguments"
		return
	}

	argv := make([]string, 0, len(call.Args))
	for _, word := range call.Args {
		lit, reason := extractStrictLiteralWord(word)
		if reason != "" {
			out.RejectReason = reason
			return
		}
		argv = append(argv, lit)
	}

	out.Simple = true
	out.Program = filepath.Base(argv[0])
	out.Args = argv
	out.Canonical = strings.Join(argv, " ")
}

func populateCompoundSimple(file *syntax.File, res *ParsedShell) {
	if res.Simple || res.RedLineHit != "" {
		return
	}
	calls, ok := extractCompoundSimpleCalls(file)
	if !ok {
		return
	}
	res.CompoundSimple = true
	res.SimpleCalls = calls
	canonicals := make([]string, len(calls))
	for i, c := range calls {
		canonicals[i] = c.Canonical
	}
	res.Canonical = strings.Join(canonicals, " && ")
}

func extractCompoundSimpleCalls(file *syntax.File) ([]SimpleShellCall, bool) {
	if len(file.Stmts) < 1 {
		return nil, false
	}
	var calls []SimpleShellCall
	for _, stmt := range file.Stmts {
		if !collectLiteralAndCalls(stmt, &calls) {
			return nil, false
		}
	}
	return calls, len(calls) >= 2
}

func collectLiteralAndCalls(stmt *syntax.Stmt, calls *[]SimpleShellCall) bool {
	if stmt == nil || stmt.Background || stmt.Negated || len(stmt.Redirs) > 0 || stmt.Cmd == nil {
		return false
	}
	switch cmd := stmt.Cmd.(type) {
	case *syntax.BinaryCmd:
		if cmd.Op != syntax.AndStmt {
			return false
		}
		return collectLiteralAndCalls(cmd.X, calls) && collectLiteralAndCalls(cmd.Y, calls)
	case *syntax.CallExpr:
		call, ok := extractStrictLiteralCall(cmd)
		if !ok {
			return false
		}
		*calls = append(*calls, call)
		return true
	default:
		return false
	}
}

func extractStrictLiteralCall(cmd *syntax.CallExpr) (SimpleShellCall, bool) {
	if len(cmd.Assigns) > 0 || len(cmd.Args) == 0 {
		return SimpleShellCall{}, false
	}
	argv := make([]string, 0, len(cmd.Args))
	for _, word := range cmd.Args {
		lit, reason := extractStrictLiteralWord(word)
		if reason != "" {
			return SimpleShellCall{}, false
		}
		argv = append(argv, lit)
	}
	return SimpleShellCall{
		Program:   filepath.Base(argv[0]),
		Args:      argv,
		Canonical: strings.Join(argv, " "),
	}, true
}

func extractStrictLiteralWord(word *syntax.Word) (string, string) {
	if word == nil || len(word.Parts) == 0 {
		return "", "empty shell word"
	}
	var sb strings.Builder
	for i, part := range word.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			if strings.ContainsAny(p.Value, "()`$;&|<>\n\r\x00") {
				return "", fmt.Sprintf("unquoted shell metacharacter in %q", p.Value)
			}
			if i == 0 && (strings.HasPrefix(p.Value, "~") || strings.HasPrefix(p.Value, "=")) {
				return "", fmt.Sprintf("leading shell expansion character in %q", p.Value)
			}
			sb.WriteString(p.Value)
		case *syntax.SglQuoted:
			sb.WriteString(p.Value)
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				lit, ok := inner.(*syntax.Lit)
				if !ok {
					return "", "dynamic expansion inside double quotes"
				}
				sb.WriteString(lit.Value)
			}
		default:
			return "", fmt.Sprintf("unsupported dynamic word part %T", part)
		}
	}
	return sb.String(), ""
}

func inspectAST(file *syntax.File, rawCmd, realHomeDir string) ([]string, []ShellCall, string) {
	var (
		commands []string
		calls    []ShellCall
		redLine  string
	)

	syntax.Walk(file, func(node syntax.Node) bool {
		if redLine != "" {
			return false
		}
		bin, args, hit := inspectASTNode(node, realHomeDir)
		if bin != "" {
			commands = append(commands, bin)
			calls = append(calls, ShellCall{Bin: bin, Args: args})
		}
		if hit != "" {
			redLine = hit
			return false
		}
		return true
	})

	if redLine == "" {
		redLine = detectRawRedLine(rawCmd, realHomeDir)
	}
	return commands, calls, redLine
}

func inspectASTNode(node syntax.Node, realHomeDir string) (string, []string, string) {
	switch n := node.(type) {
	case *syntax.CallExpr:
		words := extractBestEffortWords(n.Args)
		if len(words) == 0 {
			return "", nil, ""
		}
		bin, rest := unwrapWrapperCommand(words)
		if bin == "" {
			return "", nil, ""
		}
		return bin, rest, checkCommandRedLine(bin, rest)
	case *syntax.BinaryCmd:
		if n.Op == syntax.Pipe {
			return "", nil, checkPipeToShell(n)
		}
	case *syntax.Redirect:
		target := bestEffortWord(n.Word)
		if strings.HasPrefix(strings.ToLower(target), "/dev/disk") {
			return "", nil, "redirect targeting /dev/disk*"
		}
		return "", nil, checkSensitivePathRef(target, realHomeDir)
	case *syntax.Lit:
		return "", nil, checkSensitivePathRef(n.Value, realHomeDir)
	}
	return "", nil, ""
}

func unwrapWrapperCommand(words []string) (string, []string) {
	cur := words
	for len(cur) > 0 {
		base := strings.ToLower(filepath.Base(cur[0]))
		switch base {
		case "env":
			cur = skipEnvArgs(cur[1:])
		case "command":
			cur = skipLeadingFlags(cur[1:], nil)
		case "nohup", "exec", "time":
			cur = skipLeadingFlags(cur[1:], nil)
		case "nice":
			cur = skipLeadingFlags(cur[1:], map[string]bool{"-n": true})
		case "xargs":
			cur = skipLeadingFlags(cur[1:], map[string]bool{"-I": true, "-L": true, "-n": true, "-P": true, "-s": true, "-E": true, "-J": true, "-R": true})
		default:
			return base, cur[1:]
		}
	}
	return "", nil
}

func skipEnvArgs(args []string) []string {
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			return args[i+1:]
		}
		if a == "-u" || a == "-C" || a == "-S" {
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-") {
			i++
			continue
		}
		if strings.Contains(a, "=") && !strings.HasPrefix(a, "/") && !strings.HasPrefix(a, ".") {
			i++
			continue
		}
		break
	}
	if i >= len(args) {
		return nil
	}
	return args[i:]
}

func skipLeadingFlags(args []string, takesVal map[string]bool) []string {
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			return args[i+1:]
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			break
		}
		if takesVal != nil && takesVal[a] {
			i += 2
			continue
		}
		i++
	}
	if i >= len(args) {
		return nil
	}
	return args[i:]
}

func checkCommandRedLine(bin string, args []string) string {
	switch bin {
	case "sudo", "su", "osascript", "security", "open":
		return fmt.Sprintf("forbidden command %q", bin)
	case "shutdown", "reboot", "halt", "poweroff":
		return fmt.Sprintf("forbidden system power command %q", bin)
	case "rm":
		return checkRmRedLine(args)
	case "dd":
		return checkDDRedLine(args)
	case "chmod":
		return checkChmodRedLine(args)
	case "kill":
		return checkKillRedLine(args)
	default:
		if strings.HasPrefix(bin, "mkfs") || strings.HasPrefix(bin, "newfs") {
			return fmt.Sprintf("forbidden filesystem format command %q", bin)
		}
		return ""
	}
}

func checkRmRedLine(args []string) string {
	recursive, force, targets := parseRmArgs(args)
	if !recursive {
		return ""
	}
	for _, t := range targets {
		if isDestructiveRmTarget(strings.TrimSpace(t), force) {
			return fmt.Sprintf("destructive rm target %q", strings.TrimSpace(t))
		}
	}
	return ""
}

func parseRmArgs(args []string) (recursive, force bool, targets []string) {
	for _, a := range args {
		if strings.HasPrefix(a, "-") && a != "-" && a != "--" {
			lower := strings.ToLower(a)
			if strings.Contains(lower, "r") {
				recursive = true
			}
			if strings.Contains(lower, "f") {
				force = true
			}
			continue
		}
		if a != "--" {
			targets = append(targets, a)
		}
	}
	return recursive, force, targets
}

func isDestructiveRmTarget(clean string, force bool) bool {
	switch clean {
	case "/", "/*", "~", "~/*", "*":
		return true
	case ".", "..":
		return force
	default:
		return false
	}
}

func checkDDRedLine(args []string) string {
	hasIf, hasDevOf := false, false
	for _, a := range args {
		low := strings.ToLower(a)
		if strings.HasPrefix(low, "if=") {
			hasIf = true
		}
		if strings.HasPrefix(low, "of=/dev/") {
			hasDevOf = true
		}
	}
	if hasIf && hasDevOf {
		return "destructive dd write to /dev/*"
	}
	return ""
}

func checkChmodRedLine(args []string) string {
	recursive, mode777, rootTarget := false, false, false
	for _, a := range args {
		if a == "-R" || a == "--recursive" {
			recursive = true
		}
		if a == "777" || a == "0777" || a == "a+rwx" {
			mode777 = true
		}
		if a == "/" {
			rootTarget = true
		}
	}
	if recursive && mode777 && rootTarget {
		return "destructive chmod -R 777 /"
	}
	return ""
}

func checkKillRedLine(args []string) string {
	sig9, pid1 := false, false
	for _, a := range args {
		up := strings.ToUpper(a)
		if up == "-9" || up == "-KILL" || up == "-SIGKILL" {
			sig9 = true
		}
		if a == "1" || a == "-1" {
			pid1 = true
		}
	}
	if sig9 && pid1 {
		return "destructive kill -9 1"
	}
	return ""
}

func checkPipeToShell(pipe *syntax.BinaryCmd) string {
	var lhsBin, rhsBin string
	if call, ok := pipe.X.Cmd.(*syntax.CallExpr); ok {
		lhsBin, _ = unwrapWrapperCommand(extractBestEffortWords(call.Args))
	}
	if call, ok := pipe.Y.Cmd.(*syntax.CallExpr); ok {
		rhsBin, _ = unwrapWrapperCommand(extractBestEffortWords(call.Args))
	}
	isFetch := lhsBin == "curl" || lhsBin == "wget"
	isShell := rhsBin == "sh" || rhsBin == "bash" || rhsBin == "zsh" || rhsBin == "dash" || rhsBin == "ksh"
	if isFetch && isShell {
		return fmt.Sprintf("remote pipe-to-shell (%s | %s)", lhsBin, rhsBin)
	}
	return ""
}

func detectRawRedLine(rawCmd, realHomeDir string) string {
	compact := strings.ReplaceAll(strings.ToLower(rawCmd), " ", "")
	if strings.Contains(compact, ":(){:|:&};:") || strings.Contains(compact, ":(){:|:&}") {
		return "fork bomb detected"
	}
	if strings.Contains(compact, ">/dev/disk") {
		return "redirect targeting /dev/disk*"
	}
	return checkSensitivePathRef(rawCmd, realHomeDir)
}

func checkSensitivePathRef(text, realHomeDir string) string {
	low := strings.ToLower(text)
	needles := []string{
		"~/.ssh", ".ssh/",
		"~/.aws", ".aws/",
		"~/.gnupg", ".gnupg/",
		"~/.kube", ".kube/",
		"~/.config/gcloud", ".config/gcloud",
		"~/.qwg", "$home/.qwg", "${home}/.qwg",
		"library/keychains",
		"library/cookies",
		"library/application support/keychain",
		"library/mail",
		"library/messages",
	}
	if realHomeDir != "" {
		homeLow := strings.ToLower(filepath.Clean(realHomeDir))
		for _, suffix := range []string{
			".ssh", ".aws", ".gnupg", ".kube", ".config/gcloud", ".qwg",
			"library/keychains", "library/cookies", "library/application support/keychain",
			"library/mail", "library/messages",
		} {
			needles = append(needles, homeLow+"/"+suffix)
		}
	}
	for _, n := range needles {
		if strings.Contains(low, n) {
			return fmt.Sprintf("sensitive path reference %q", n)
		}
	}
	if containsHomeDirDotQwg(low) {
		return `sensitive path reference "~/.qwg"`
	}
	return ""
}

func containsHomeDirDotQwg(low string) bool {
	for _, prefix := range []string{"/users/", "/home/"} {
		rest := low
		for {
			idx := strings.Index(rest, prefix)
			if idx < 0 {
				break
			}
			after := rest[idx+len(prefix):]
			slash := strings.IndexByte(after, '/')
			if slash > 0 && hasDotQwgBoundary(after[slash+1:]) {
				return true
			}
			rest = after
		}
	}
	rest := low
	for {
		idx := strings.Index(rest, "/root/")
		if idx < 0 {
			break
		}
		after := rest[idx+len("/root/"):]
		if hasDotQwgBoundary(after) {
			return true
		}
		rest = after
	}
	return false
}

func hasDotQwgBoundary(s string) bool {
	if !strings.HasPrefix(s, ".qwg") {
		return false
	}
	if len(s) == len(".qwg") {
		return true
	}
	next := s[len(".qwg")]
	return next == '/' || next == ' ' || next == '\t' || next == '\n' || next == '"' || next == '\'' || next == ';' || next == ')'
}

func extractBestEffortWords(args []*syntax.Word) []string {
	out := make([]string, 0, len(args))
	for _, w := range args {
		out = append(out, bestEffortWord(w))
	}
	return out
}

func bestEffortWord(word *syntax.Word) string {
	if word == nil {
		return ""
	}
	var sb strings.Builder
	for _, part := range word.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			sb.WriteString(p.Value)
		case *syntax.SglQuoted:
			sb.WriteString(p.Value)
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				if lit, ok := inner.(*syntax.Lit); ok {
					sb.WriteString(lit.Value)
				}
			}
		}
	}
	return sb.String()
}

// IsReadOnlyShellCommand reports whether a strictly simple POSIX shell command is safe to
// execute concurrently with other read-only tools. It fails closed on compound constructs,
// unknown programs, or non-read-only subcommands/flags.
func IsReadOnlyShellCommand(parsed ParsedShell) bool {
	if !parsed.Simple || parsed.RedLineHit != "" || len(parsed.Args) == 0 {
		return false
	}
	switch strings.ToLower(parsed.Program) {
	case "ls", "cat", "head", "tail", "wc", "pwd", "stat", "file", "which",
		"echo", "printf", "uname", "date", "whoami", "id", "realpath", "dirname",
		"basename", "diff", "cmp", "shasum", "sha256sum", "md5", "md5sum",
		"rg", "grep", "egrep", "fgrep", "tree", "du", "df":
		return true
	case "git":
		return isReadOnlyGitArgs(parsed.Args[1:])
	case "go":
		return isReadOnlyGoArgs(parsed.Args[1:])
	default:
		return false
	}
}

func isReadOnlyCommandArgs(program string, args []string) bool {
	switch strings.ToLower(program) {
	case "ls", "cat", "head", "tail", "wc", "pwd", "stat", "file", "which",
		"echo", "printf", "uname", "date", "whoami", "id", "realpath", "dirname",
		"basename", "diff", "cmp", "shasum", "sha256sum", "md5", "md5sum",
		"rg", "grep", "egrep", "fgrep", "tree", "du", "df",
		"uniq", "cut", "tr", "jq", "cd", "test", "[", "true", "false", "nl":
		return true
	case "find":
		return isReadOnlyFindArgs(args)
	case "sort":
		return !hasAnyFlagPrefix(args, "-o", "--output")
	case "sed":
		return isReadOnlySedArgs(args)
	case "awk":
		return isReadOnlyAwkArgs(args)
	case "git":
		return isReadOnlyGitArgs(args)
	case "go":
		return isReadOnlyGoArgs(args)
	default:
		return false
	}
}

func hasAnyFlagPrefix(args []string, flags ...string) bool {
	for _, a := range args {
		for _, f := range flags {
			if a == f || strings.HasPrefix(a, f+"=") || (len(f) == 2 && strings.HasPrefix(a, f) && len(a) > 2) {
				return true
			}
		}
	}
	return false
}

func isReadOnlyFindArgs(args []string) bool {
	for _, a := range args {
		switch strings.ToLower(a) {
		case "-delete", "-exec", "-execdir", "-ok", "-okdir", "-fls", "-fprint", "-fprint0", "-fprintf":
			return false
		}
	}
	return true
}

func isReadOnlySedArgs(args []string) bool {
	for _, a := range args {
		if a == "-i" || strings.HasPrefix(a, "-i") || a == "--in-place" || strings.HasPrefix(a, "--in-place=") {
			return false
		}
	}
	return true
}

func isReadOnlyAwkArgs(args []string) bool {
	for _, a := range args {
		low := strings.ToLower(a)
		if strings.Contains(low, "system(") || strings.Contains(low, ">") {
			return false
		}
	}
	return true
}

// IsReadOnlyShellAST reports whether rawCmd parses cleanly under LangPOSIX and consists
// exclusively of read-only simple commands, pipelines, or &&/||/; lists with zero
// non-/dev/null output redirections, command substitutions, subshells, or eval/exec/xargs.
func IsReadOnlyShellAST(rawCmd string, parsed ParsedShell) bool {
	trimmed := strings.TrimSpace(rawCmd)
	if trimmed == "" || parsed.RedLineHit != "" {
		return false
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangPOSIX)).Parse(strings.NewReader(trimmed), "")
	if err != nil || len(file.Stmts) == 0 {
		return false
	}
	for _, stmt := range file.Stmts {
		if !isReadOnlyStmt(stmt) {
			return false
		}
	}
	return true
}

func isReadOnlyStmt(stmt *syntax.Stmt) bool {
	if stmt == nil || stmt.Background {
		return false
	}
	for _, r := range stmt.Redirs {
		if !isSafeReadOnlyRedir(r) {
			return false
		}
	}
	switch cmd := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		return isReadOnlyCallExpr(cmd)
	case *syntax.BinaryCmd:
		switch cmd.Op {
		case syntax.Pipe, syntax.AndStmt, syntax.OrStmt:
			return isReadOnlyStmt(cmd.X) && isReadOnlyStmt(cmd.Y)
		default:
			return false
		}
	default:
		return false
	}
}

func isReadOnlyCallExpr(cmd *syntax.CallExpr) bool {
	if len(cmd.Assigns) > 0 || len(cmd.Args) == 0 {
		return false
	}
	argv := make([]string, 0, len(cmd.Args))
	for _, w := range cmd.Args {
		lit, ok := extractSafeReadOnlyWord(w)
		if !ok {
			return false
		}
		argv = append(argv, lit)
	}
	prog := filepath.Base(argv[0])
	if prog == "eval" || prog == "exec" || prog == "xargs" {
		return false
	}
	return isReadOnlyCommandArgs(prog, argv[1:])
}

func isSafeReadOnlyRedir(r *syntax.Redirect) bool {
	if r == nil {
		return false
	}
	switch r.Op {
	case syntax.RdrIn, syntax.DplIn:
		return true
	case syntax.DplOut:
		target, ok := extractSafeReadOnlyWord(r.Word)
		return ok && (target == "1" || target == "2" || target == "-")
	case syntax.RdrOut, syntax.AppOut, syntax.RdrClob:
		target, ok := extractSafeReadOnlyWord(r.Word)
		return ok && target == "/dev/null"
	default:
		return false
	}
}

func extractSafeReadOnlyWord(word *syntax.Word) (string, bool) {
	if word == nil || len(word.Parts) == 0 {
		return "", false
	}
	var sb strings.Builder
	for _, part := range word.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			if strings.ContainsAny(p.Value, "`$\n\r\x00") {
				return "", false
			}
			sb.WriteString(p.Value)
		case *syntax.SglQuoted:
			sb.WriteString(p.Value)
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				lit, ok := inner.(*syntax.Lit)
				if !ok || strings.ContainsAny(lit.Value, "`$") {
					return "", false
				}
				sb.WriteString(lit.Value)
			}
		default:
			return "", false
		}
	}
	return sb.String(), true
}

// CommandReferencesSensitivePath reports whether any literal word in a command
// references a protected host target after ~ expansion: a credential store, shell
// startup file, macOS persistence vector, overly broad root, or app bundle.
// Dynamic expansions and unparseable commands conservatively return true so the
// Host Mode read-only fast path always declines them.
func CommandReferencesSensitivePath(rawCmd, realHomeDir string) bool {
	trimmed := strings.TrimSpace(rawCmd)
	if trimmed == "" {
		return false
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangPOSIX)).Parse(strings.NewReader(trimmed), "")
	if err != nil {
		return true
	}
	ref := false
	syntax.Walk(file, func(n syntax.Node) bool {
		if ref {
			return false
		}
		switch node := n.(type) {
		case *syntax.CallExpr:
			for _, w := range node.Args {
				if wordReferencesSensitivePath(w, realHomeDir) {
					ref = true
					return false
				}
			}
		case *syntax.Redirect:
			if wordReferencesSensitivePath(node.Word, realHomeDir) {
				ref = true
				return false
			}
		}
		return true
	})
	return ref
}

func wordReferencesSensitivePath(word *syntax.Word, realHomeDir string) bool {
	if word == nil || len(word.Parts) == 0 {
		return false
	}
	for _, part := range word.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			if strings.ContainsAny(p.Value, "`$\n\r\x00") {
				return true
			}
		case *syntax.SglQuoted:
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				if _, ok := inner.(*syntax.Lit); !ok {
					return true
				}
			}
		default:
			return true
		}
	}
	return pathReferencesSensitivePath(bestEffortWord(word), realHomeDir)
}

func pathReferencesSensitivePath(text, realHomeDir string) bool {
	t := strings.TrimSpace(text)
	if t == "" {
		return false
	}
	if strings.HasPrefix(t, "~") {
		if realHomeDir == "" {
			return true
		}
		if after, ok := strings.CutPrefix(t, "~/"); ok {
			t = filepath.Join(realHomeDir, after)
		} else if t == "~" {
			t = realHomeDir
		} else {
			return true // ~user expansion: cannot prove the target is benign
		}
	}
	if !filepath.IsAbs(t) {
		return false // workspace-relative targets never leave the jail
	}
	// Canonicalize the home root too so a symlinked home (macOS /var ->
	// /private/var) still matches the canonicalized target.
	canonHome := realHomeDir
	if canonHome != "" {
		if resolved := canonicalizeTargetBestEffort(canonHome); resolved != "" {
			canonHome = resolved
		}
	}
	canon := canonicalizeTargetBestEffort(t)
	return config.IsSensitiveExternalPath(canon, canonHome) ||
		config.IsBlockedBroadRoot(canon) ||
		config.IsInsideAppBundle(canon)
}

// HasObviousShellMutation reports whether rawCmd contains unambiguous filesystem, git,
// package-manager, or output-redirection mutations that must be blocked in plan/read-only mode.
func HasObviousShellMutation(rawCmd string, parsed ParsedShell) bool {
	trimmed := strings.TrimSpace(rawCmd)
	if trimmed == "" {
		return false
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangPOSIX)).Parse(strings.NewReader(trimmed), "")
	if err != nil {
		file, err = syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(trimmed), "")
		if err != nil {
			return false
		}
	}
	mutating := false
	syntax.Walk(file, func(n syntax.Node) bool {
		if mutating || n == nil {
			return false
		}
		if r, ok := n.(*syntax.Redirect); ok {
			switch r.Op {
			case syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.RdrAll, syntax.AppAll, syntax.RdrInOut:
				target := bestEffortWord(r.Word)
				if target != "/dev/null" {
					mutating = true
					return false
				}
			default:
			}
		}
		if call, ok := n.(*syntax.CallExpr); ok && len(call.Args) > 0 {
			argv := extractBestEffortWords(call.Args)
			if isObviousMutatingCall(argv) {
				mutating = true
				return false
			}
		}
		return true
	})
	return mutating
}

func isObviousMutatingCall(argv []string) bool {
	bin, args := unwrapWrapperCommand(argv)
	if bin == "" {
		return false
	}
	switch strings.ToLower(bin) {
	case "rm", "mv", "cp", "mkdir", "rmdir", "touch", "chmod", "chown", "ln",
		"truncate", "dd", "tee", "install", "kill", "pkill", "killall":
		return true
	case "sed", "perl":
		return hasInPlaceEditFlag(args)
	case "git":
		return isMutatingGitSubcommand(firstGitSubcommand(args))
	case "npm", "pnpm", "yarn", "bun", "pip", "pip3", "uv", "cargo", "brew":
		return isMutatingPkgSubcommand(args)
	}
	return false
}

func hasInPlaceEditFlag(args []string) bool {
	for _, a := range args {
		if a == "-i" || strings.HasPrefix(a, "-i") || a == "--in-place" || strings.HasPrefix(a, "--in-place=") {
			return true
		}
	}
	return false
}

func isMutatingGitSubcommand(sub string) bool {
	switch sub {
	case "commit", "add", "push", "reset", "checkout", "switch", "merge",
		"rebase", "cherry-pick", "stash", "clean", "rm", "mv", "apply",
		"am", "init", "clone", "pull", "fetch":
		return true
	default:
		return false
	}
}

func isMutatingPkgSubcommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch strings.ToLower(args[0]) {
	case "install", "add", "remove", "uninstall", "update", "publish":
		return true
	default:
		return false
	}
}

func firstGitSubcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--no-pager" {
			continue
		}
		if a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return strings.ToLower(a)
	}
	return ""
}

func isReadOnlyGitArgs(args []string) bool {
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--no-pager" {
			i++
			continue
		}
		if a == "-C" && i+1 < len(args) {
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-") {
			return false
		}
		break
	}
	if i >= len(args) {
		return false
	}
	sub := strings.ToLower(args[i])
	rest := args[i+1:]
	switch sub {
	case "status", "diff", "log", "show", "rev-parse", "ls-files", "ls-tree",
		"blame", "shortlog", "describe", "merge-base", "grep", "cat-file",
		"rev-list", "name-rev":
		return true
	case "branch":
		return allArgsIn(rest, "--show-current", "--list", "-a", "--all", "-r", "--remotes", "-v", "-vv", "--verbose")
	case "tag":
		return allArgsIn(rest, "-l", "--list")
	case "remote":
		return allArgsIn(rest, "-v", "--verbose")
	default:
		return false
	}
}

func allArgsIn(args []string, allowed ...string) bool {
	for _, a := range args {
		if !slices.Contains(allowed, a) {
			return false
		}
	}
	return true
}

func isReadOnlyGoArgs(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch strings.ToLower(args[0]) {
	case "version", "doc", "list":
		return true
	case "env":
		for _, a := range args[1:] {
			if a == "-w" || strings.HasPrefix(a, "-w=") || a == "-u" || strings.HasPrefix(a, "-u=") {
				return false
			}
		}
		return true
	default:
		return false
	}
}
