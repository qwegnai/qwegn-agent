package loop

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func buildParaphraseHesitationLoop(repeats int) string {
	var sb strings.Builder
	sb.WriteString("Let me check the workspace files and apply the requested patch to internal/loop/turn.go.\n")
	variants := []string{
		"OK, I'll call edit_file now.\n",
		"Actually, let me double check the line numbers before calling edit_file.\n",
		"Wait, let me reconsider the exact diff first.\n",
		"OK, here goes, calling edit_file now.\n",
		"Making the call right now.\n",
		"Actually, wait a second, let me verify the context lines again.\n",
		"Alright, proceeding with edit_file now.\n",
		"Wait, let me double check one more time before making the call.\n",
	}
	for i := range repeats {
		sb.WriteString(variants[i%len(variants)])
	}
	return sb.String()
}

func buildHealthyArchitecturalReasoning() string {
	// Realistic varied multi-paragraph engineering analysis (~18KB) with distinct prose per section.
	paragraphs := []string{
		"1. Storage layer opens SQLite with WAL mode and a single-writer mutex so concurrent HTTP status reads never hit SQLITE_BUSY during heavy tool streaming. Let's inspect internal/store/db.go line 84 to verify busy_timeout and foreign_keys pragmas.",
		"2. Blob hashing streams incoming attachments into temporary files, computes SHA-256 incrementally, and renames atomically into the content-addressed directory. Garbage collection holds blobMu across mark-and-sweep so PutBlob cannot race.",
		"3. Policy evaluation parses shell commands into a POSIX AST before checking home-directory red lines and consulting the local guard model over Unix domain sockets. Wait: make sure bare ./.qwg paths inside a workspace repo stay allowed for rg exclusions.",
		"4. Seatbelt profile generation emits deny rules for agent data paths before allowing scratch workspaces so child subprocesses cannot touch daemon auth tokens or vault keyrefs. Also validate canonical EvalSymlinks paths on macOS.",
		"5. Tool registry freezes the eight-tool prefix ordering at daemon startup so Radix KV prefix caches stay warm across turns without mid-session invalidation. Dynamic tools like load_skill and call_mcp_tool append strictly after the frozen block.",
		"6. Event hub broadcasts flattened wire JSON frames over bounded ring buffers per session, tracking oldest retained sequence numbers to signal reconnect overflow cleanly when a browser tab sleeps longer than the ring capacity.",
		"7. Compactor groups assistant tool calls with matching tool results into atomic units, guaranteeing pinned tail boundaries never orphan an unanswered tool_call_id. Tier-1 stubs collapse oversized tool outputs into blob pointers first.",
		"8. Autopilot tracks repeated identical tool failures via SHA-256 of normalized arguments plus exit code, pausing on repeated failures while delegating semantic drift checks to /v1/cognitive/supervise with nil ExitCode.",
		"9. Subagent coordinator constructs a topological DAG across requested child tasks, bounds concurrency with a channel semaphore, assigns role-scoped cache salts to non-forked siblings, and marks downstream dependents blocked on failure.",
		"10. Zero-disclosure secrets vault resolves credentials only at execution time across http, http_basic, http_hmac, totp, pipe_fd, and scrubbed env modes, registering every raw value inside the session Aho-Corasick redactor pre-injection.",
		"11. Keychain KEK management drives /usr/bin/security interactively over stdin with 64-character hex keys, validates vault.keyref using O_NOFOLLOW and 0600 permissions, and refuses silent downgrade to file storage when encrypted rows exist.",
		"12. External stdio MCP launchers enrich PATH strictly inside internal/mcp/stdio.go without weakening Seatbelt sandboxPATH, using a 45-second single-flight background probe and 1.5-second UI response so slow npx packages never get killed.",
		"13. WebUI streaming relies exclusively on fetch plus ReadableStream rather than EventSource so bearer authentication stays in headers. Markdown rendering runs through AGENT_MD_SANITIZER with zero raw style attributes or inline handlers.",
		"14. Sampling parameter resolution cascades turn overrides, session JSON parameters, ergonomic global defaults, and preset templates. Built-in presets omit temperature so sessions inherit the active engine model calibration unless overridden.",
		"15. Workspace path confinement normalizes absolute paths through sandbox.NormalizeWorkspacePath before os.Root calls, retrying RemoveAll after root-scoped chmod on read-only Go module caches while deliberately skipping symbolic links.",
		"16. Automation scheduling enforces filesystem watcher caps scaled from soft RLIMIT_NOFILE, debounces bursts over 750 milliseconds, verifies derived webhook HMAC signatures before charging replay counters, and yields to interactive turns.",
		"17. Reasoning content preservation sends non-empty reasoning_content back on assistant history messages so Qwen4 chat templates keep exact <think> boundaries without BPE-merging trailing newlines and leaking warm-RAM cache slots.",
		"18. Turn queue dispatches follow-up user messages only after UpdateSessionStatus completes and activeRuns releases the session lock, preventing ErrSessionBusy races right after turn.completed arrives on SSE.",
		"19. Plan mode automatically activates the architect-planner prompt, blocks unconditionally mutating built-in tools, and evaluates shell or MCP actions through /v1/decisions with strict POSIX AST fallback whenever the decision model sleeps.",
		"20. Error taxonomy separates retryable transport disconnects from store corruption, schema constraint checks, and policy denials, while preserving human-readable pause details inside SSE status and turn completion payloads.",
		"21. Host execution tiers isolate scrubbed Seatbelt environments from login-shell host environments, caching probed rc-file PATHs strictly in daemon memory with mtime invalidation and stripping DYLD, LD, BASH_ENV, and ZDOTDIR vectors.",
		"22. Cross-compilation checks verify every Go package builds cleanly for linux/amd64 with CGO_ENABLED=0, moving darwin-only sysctl wrappers into platform-suffixed files and keeping build-ignore headers on scripts.",
		"23. Context overflow recovery triggers automatic compaction when the engine returns context_length_exceeded, resets buffered reasoning and text builders for the active run, and replays the step once against the compacted prompt.",
		"24. Interactive question cards anchor to the requesting assistant message via tool_run_id lookup so answered prompts stay inline chronologically as later turns stream instead of floating awkwardly at the bottom of the transcript.",
		"25. Decision route effort latching captures X-Qwegn-Decision-Route headers for auto reasoning effort keyed by session, model, and compaction ID, eliminating per-step routing overhead and avoiding 32K sticky-guard cache invalidation.",
		"26. Subagent synthesis fallback issues one tool-free summary request whenever a child run hits max_steps or finishes with blank output, marking unresolved paused-empty runs failed so parent orchestrators never ingest silent blanks.",
		"27. Orphaned tool call synthesis scans active history on daemon restart and injects synthetic interrupted tool responses for every persisted tool_call lacking a matching tool result, preserving strict chat-template alternation.",
		"28. Streaming loop detection monitors rolling 64-clause stems, word trigrams, and periodic tails across both reasoning and visible channels, cancelling runaway generations mid-flight before wasting 16K tokens or poisoning SQLite.",
		"29. Length-truncated assistant steps with zero tool calls emit a structured warning, boost repetition penalty for the recovery retry, inject an ephemeral continuation nudge, and avoid dropping the user prematurely into idle status.",
		"30. Pre-push verification hooks strip Xcode git-core paths from hook PATH so Seatbelt smoke tests pass identically in terminal runs, git pre-push hooks, and GitHub Actions ubuntu-latest plus macos-15-intel runners.",
	}
	var sb strings.Builder
	for _, p := range paragraphs {
		sb.WriteString(p)
		sb.WriteByte('\n')
	}
	// Add a second distinct half simulating concrete code-review notes across packages so len > 16KB.
	codeReviewNotes := []string{
		"Checking internal/api/sessions.go: PATCH /v1/agent/sessions/:id validates approval_mode enum, preset_id existence, and params_json schema before calling store.UpdateSession.",
		"Checking internal/api/sse.go: Last-Event-ID header and after_seq query param map to EventHub.Subscribe; overflow emits stream.reset prompting full snapshot refetch.",
		"Checking internal/config/settings.go: atomic rename writes settings.json with mode 0600, refusing to let ergonomic HTTP endpoints mutate disk-locked security fields.",
		"Checking internal/engine/client.go: every POST marshals bytes upfront into bytes.NewReader so Go sets explicit Content-Length and never emits chunked transfer encoding.",
		"Checking internal/engine/cognitive.go: RerankScreen treats returned Items as a strict allowlist; empty Items quarantines every candidate chunk rather than failing open.",
		"Checking internal/policy/evaluator.go: degraded sidecar detection checks !RedLineTriggered && (ModelDecision == nil || Confidence == 0) to downgrade sandbox-auto safely.",
		"Checking internal/policy/shell_ast.go: mvdan.cc/sh/v3 parses LangPOSIX statements, rejecting command substitutions, redirections, and mutating subcommands under read-only mode.",
		"Checking internal/sandbox/seatbelt_darwin.go: launches /usr/bin/sandbox-exec with /bin/sh -c --, wires ExtraFiles FD 3 for pipe_fd secrets, and kills negative pgid on timeout.",
		"Checking internal/sandbox/login_env.go: skips live shell probing whenever RealHomeDir differs from os.UserHomeDir so unit tests stay 100% hermetic across developer machines.",
		"Checking internal/tools/edit_file.go: enforces os.Root confinement, verifies exact target matches before applying atomic replacement, and rejects traversal outside workspace root.",
		"Checking internal/tools/vault_http.go: blocks redirects to disallowed hosts, injects resolved Authorization headers in-memory, and redacts response bodies before returning.",
		"Checking internal/tools/web.go: honors Locked.AllowWebTools gate, validates URL schemes against SSRF private ranges, and runs fetched passages through RerankScreen.",
		"Checking internal/vault/store.go: encrypts secret payloads with AES-256-GCM using per-row random nonces, binding AAD to secret ID, scope, and owning session ID.",
		"Checking internal/vault/redactor.go: compiles Aho-Corasick matcher incrementally on secret resolution so stdout/stderr chunks scrub both raw and base64-encoded variants.",
		"Checking internal/automation/webhook.go: derives per-automation HMAC keys via HKDF-SHA256, verifies constant-time MACs first, and only then records nonce replay windows.",
		"Checking internal/automation/fswatch.go: walks directories with os.Lstat, skips .git trees completely, enforces per-automation and global FD budgets, and suppresses self-writes.",
		"Checking internal/mcp/manager.go: routes Vault calls via stateless POST /mcp and isolates external stdio processes behind per-server locks with clean SIGTERM/SIGKILL teardown.",
		"Checking internal/ui/embed_test.go: scans embedded static assets for forbidden network URLs, inline event handlers, line count ceilings, and raw DOM sink tokens.",
		"Checking cmd/qwg-agent/main.go: applies umask 0077 before opening state.db, registers SIGINT/SIGTERM handlers, drains active loops cleanly, and prints version/doctor diagnostics.",
		"Checking scripts/check_dag.sh: enforces layered import graph L0 through L6 and verifies go.mod contains strictly the seven allowlisted direct module dependencies.",
		"Reviewing internal/loop/manager.go: activeRun mutex protects reasoning, content, stepNudges, and retryBoost fields while remaining completely disjoint from Manager.mu lock ordering.",
		"Reviewing internal/loop/subagents.go: streamSynthesisAssistant cancels via derived context when either reasoning or content detector trips, avoiding hung child synthesis turns.",
		"Reviewing internal/loop/compactor.go: renderGroupPreview and estimatePromptTokens both call sanitizeLoopingReasoning on degenerate blocks so compaction math stays honest.",
		"Reviewing internal/loop/autopilot.go: prepareSupervisePayload keeps consecutiveAlerts non-zero while consecAnomalySteps is active so recurring truncations escalate reliably.",
		"Reviewing internal/config/presets.go: all seven built-in presets leave Temperature nil while keeping calibrated TopP and RepetitionPenalty fields for downstream merging.",
		"Reviewing docs/specs/02-protocols-storage-and-security.md: section 4.1 documents preset temperature inheritance, streaming loop aborts, length continuation, and replay sanitization.",
		"Verifying benchmark latency impact: loop detector runs every 256 bytes on a bounded 10KB slice, taking microseconds compared to tens of milliseconds per streamed token.",
		"Verifying cache prefix stability: clean assistant messages never enter sanitizeLoopingReasoning, leaving historical prompt tokens byte-for-byte identical for Radix KV reuse.",
		"Verifying SQLite compatibility: repetition_loop pauses store PauseReasonRepeatedToolErrors to obey the existing CHECK constraint while carrying rich text in SSE pause_detail.",
		"Verifying test hermeticity: every new loop test uses t.Parallel, isolated TempDir homes, fake EngineClient implementations, and passes goleak.VerifyTestMain cleanly.",
	}
	for _, note := range codeReviewNotes {
		sb.WriteString(note)
		sb.WriteByte('\n')
	}
	return sb.String()
}

func buildHealthyGoSource() string {
	var sb strings.Builder
	sb.WriteString("package sample\n\nimport (\n\t\"context\"\n\t\"fmt\"\n\t\"strconv\"\n)\n\n")
	for i := range 90 {
		fmt.Fprintf(&sb,
			"type Handler%d struct {\n\tName%d string\n\tLimit%d int\n}\n\nfunc (h *Handler%d) Process%d(ctx context.Context, input string) (string, error) {\n\tif ctx.Err() != nil {\n\t\treturn \"\", ctx.Err()\n\t}\n\tval, err := strconv.Atoi(input)\n\tif err != nil {\n\t\treturn \"\", fmt.Errorf(\"handler %d parse %%q: %%w\", input, err)\n\t}\n\treturn fmt.Sprintf(\"h%d-res=%%d\", val+h.Limit%d+%d), nil\n}\n\n",
			i, i, i, i, i, i, i, i, i*13,
		)
	}
	return sb.String()
}

func TestStreamLoopDetectorParaphraseHesitationLoop(t *testing.T) {
	t.Parallel()

	loopText := buildParaphraseHesitationLoop(140)
	det := newStreamLoopDetector(true)

	trippedAt := -1
	var tripReason string
	const chunkSize = 48
	for off := 0; off < len(loopText); off += chunkSize {
		end := min(off+chunkSize, len(loopText))
		if tripped, reason := det.Write(loopText[off:end]); tripped {
			trippedAt = end
			tripReason = reason
			break
		}
	}
	if trippedAt < 0 {
		t.Fatalf("expected paraphrase hesitation loop (%d bytes) to trip detector", len(loopText))
	}
	if trippedAt > 10240 {
		t.Fatalf("expected paraphrase loop to trip well before 10KB, tripped at %d bytes (%s)", trippedAt, tripReason)
	}

	if !isDegenerateReasoning(loopText) {
		t.Fatal("expected isDegenerateReasoning=true for looping reasoning")
	}
	withTailNote := loopText + "\nFinal summary: applied the requested fix cleanly to internal/loop/turn.go."
	if !isDegenerateReasoning(withTailNote) {
		t.Fatal("expected isDegenerateReasoning=true even with a brief non-looping trailing sentence")
	}
}

func TestStreamLoopDetectorExactPeriodicTail(t *testing.T) {
	t.Parallel()

	unit := "Checking the exact same configuration path again and verifying whether anything changed in the output. "
	repeated := strings.Repeat(unit, 60)

	for _, isReasoning := range []bool{true, false} {
		det := newStreamLoopDetector(isReasoning)
		tripped := false
		var reason string
		for off := 0; off < len(repeated); off += 64 {
			end := min(off+64, len(repeated))
			if ok, r := det.Write(repeated[off:end]); ok {
				tripped = true
				reason = r
				break
			}
		}
		if !tripped {
			t.Fatalf("isReasoning=%v: expected exact periodic repetition to trip detector", isReasoning)
		}
		if !strings.Contains(reason, "exact periodic") {
			t.Fatalf("isReasoning=%v: unexpected trip reason %q", isReasoning, reason)
		}
	}
}

func TestStreamLoopDetectorLongReasoningTrigramCollapse(t *testing.T) {
	t.Parallel()

	var sb strings.Builder
	// Distinct opening stems per line so clause-stem check alone may not fire immediately,
	// while the body reuses the same repeated deliberation phrases across >16KB.
	phrases := []string{
		"we should carefully review whether the existing helper function inside internal loop manager handles concurrent session updates without breaking backwards compatibility",
		"before applying any modification to the storage transaction boundary we must verify that every caller preserves deterministic ordering and does not drop cached prompt prefixes",
	}
	for i := range 130 {
		fmt.Fprintf(&sb, "Step%d note%d review%d: %s.\n", i, i*3+1, i*5+2, phrases[i%len(phrases)])
	}
	text := sb.String()
	if len(text) < longReasoningTriggerBytes {
		t.Fatalf("test fixture too short: %d < %d", len(text), longReasoningTriggerBytes)
	}
	tripped, reason := detectLoopInText(text, true)
	if !tripped {
		t.Fatalf("expected long-reasoning 3-gram collapse to trip on %d-byte text", len(text))
	}
	if reason == "" {
		t.Fatal("expected non-empty trip reason")
	}
}

func TestStreamLoopDetectorNoFalsePositives(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		text        string
		isReasoning bool
	}{
		{name: "healthy_architectural_reasoning", text: buildHealthyArchitecturalReasoning(), isReasoning: true},
		{name: "healthy_go_source_content", text: buildHealthyGoSource(), isReasoning: false},
		{name: "healthy_go_source_reasoning", text: buildHealthyGoSource(), isReasoning: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			det := newStreamLoopDetector(tc.isReasoning)
			for off := 0; off < len(tc.text); off += 128 {
				end := min(off+128, len(tc.text))
				if tripped, reason := det.Write(tc.text[off:end]); tripped {
					t.Fatalf("unexpected false positive at byte %d: %s", end, reason)
				}
			}
			if tc.isReasoning && isDegenerateReasoning(tc.text) {
				t.Fatal("unexpected isDegenerateReasoning=true on healthy text")
			}
		})
	}
}

func TestSanitizeLoopingReasoning(t *testing.T) {
	t.Parallel()

	if got := sanitizeLoopingReasoning("   \n\t  "); got != "[Repetitive reasoning truncated]" {
		t.Fatalf("unexpected sanitized blank output: %q", got)
	}

	short := "Initial thought before looping."
	if got := sanitizeLoopingReasoning(short); got != short+sanitizedReasoningSuffix {
		t.Fatalf("unexpected sanitized short output: %q", got)
	}

	// Build a multi-byte UTF-8 string crossing maxSanitizedReasoningBytes.
	prefix := strings.Repeat("αβγδε ", 250) // 11 bytes per repeat -> 2750 bytes
	got := sanitizeLoopingReasoning(prefix)
	if !utf8.ValidString(got) {
		t.Fatalf("sanitized output is not valid UTF-8: %q", got)
	}
	if !strings.HasSuffix(got, sanitizedReasoningSuffix) {
		t.Fatalf("expected sanitized suffix, got %q", got)
	}
	bodyLen := len(got) - len(sanitizedReasoningSuffix)
	if bodyLen == 0 || bodyLen > maxSanitizedReasoningBytes {
		t.Fatalf("expected 0 < bodyLen <= %d, got %d", maxSanitizedReasoningBytes, bodyLen)
	}
}

func TestApplyLoopRetrySamplingBoost(t *testing.T) {
	t.Parallel()

	lowTemp := 0.2
	s1 := SamplingParams{Temperature: &lowTemp}
	applyLoopRetrySamplingBoost(&s1)
	if s1.Temperature == nil || *s1.Temperature != loopRetryMinTemperature {
		t.Fatalf("expected low temp raised to %.2f, got %v", loopRetryMinTemperature, s1.Temperature)
	}
	if s1.RepetitionPenalty == nil || *s1.RepetitionPenalty != loopRetryMinRepetitionPenalty {
		t.Fatalf("expected repetition_penalty=%.2f, got %v", loopRetryMinRepetitionPenalty, s1.RepetitionPenalty)
	}

	// Nil temperature (model default) must stay nil so engine default (e.g. 1.0) is not lowered.
	lowRep := 1.05
	s2 := SamplingParams{RepetitionPenalty: &lowRep}
	applyLoopRetrySamplingBoost(&s2)
	if s2.Temperature != nil {
		t.Fatalf("expected nil temperature to stay nil, got %v", *s2.Temperature)
	}
	if s2.RepetitionPenalty == nil || *s2.RepetitionPenalty != loopRetryMinRepetitionPenalty {
		t.Fatalf("expected repetition_penalty boosted to %.2f, got %v", loopRetryMinRepetitionPenalty, s2.RepetitionPenalty)
	}

	// Already-high temperature and repetition_penalty stay untouched.
	hiTemp := 0.9
	hiRep := 1.25
	s3 := SamplingParams{Temperature: &hiTemp, RepetitionPenalty: &hiRep}
	applyLoopRetrySamplingBoost(&s3)
	if *s3.Temperature != 0.9 || *s3.RepetitionPenalty != 1.25 {
		t.Fatalf("expected high values untouched, got temp=%.2f rep=%.2f", *s3.Temperature, *s3.RepetitionPenalty)
	}
}
