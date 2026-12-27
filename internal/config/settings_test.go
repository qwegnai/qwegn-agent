package config

import (
	"errors"
	"strings"
	"testing"
)

func TestApprovalMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		mode      ApprovalMode
		wantValid bool
		wantUI    bool
	}{
		{name: "read-only", mode: ModeReadOnly, wantValid: true, wantUI: true},
		{name: "ask", mode: ModeAsk, wantValid: true, wantUI: true},
		{name: "sandbox-auto", mode: ModeSandboxAuto, wantValid: true, wantUI: true},
		{name: "auto disk only", mode: ModeAuto, wantValid: true, wantUI: false},
		{name: "empty invalid", mode: "", wantValid: false, wantUI: false},
		{name: "unknown invalid", mode: "yolo", wantValid: false, wantUI: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.mode.Valid(); got != tt.wantValid {
				t.Errorf("Valid() = %v, want %v", got, tt.wantValid)
			}
			if got := tt.mode.IsUIAllowed(); got != tt.wantUI {
				t.Errorf("IsUIAllowed() = %v, want %v", got, tt.wantUI)
			}
		})
	}
}

func TestDecodeSettingsPatch(t *testing.T) {
	t.Parallel()

	t.Run("tri-state temperature omitted vs null vs value", func(t *testing.T) {
		t.Parallel()

		omitted, err := DecodeSettingsPatch([]byte(`{"max_steps_per_turn": 40}`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if omitted.DefaultTemperature.Set {
			t.Fatalf("expected DefaultTemperature.Set == false")
		}

		explicitNull, err := DecodeSettingsPatch([]byte(`{"default_temperature": null}`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !explicitNull.DefaultTemperature.Set || explicitNull.DefaultTemperature.Value != nil {
			t.Fatalf("expected Set=true, Value=nil, got %+v", explicitNull.DefaultTemperature)
		}

		withVal, err := DecodeSettingsPatch([]byte(`{"default_temperature": 0.4}`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !withVal.DefaultTemperature.Set || withVal.DefaultTemperature.Value == nil || *withVal.DefaultTemperature.Value != 0.4 {
			t.Fatalf("expected Set=true, Value=0.4, got %+v", withVal.DefaultTemperature)
		}
	})

	t.Run("locked keys and auto mode return ErrLockedSetting", func(t *testing.T) {
		t.Parallel()

		lockedCases := []string{
			`{"engine_url": "http://127.0.0.1:9999"}`,
			`{"allow_auto_mode": true}`,
			`{"shell_env_allowlist": ["FOO"]}`,
			`{"tool_rules": {"allow": ["*"]}}`,
			`{"allowed_workspace_roots": ["/tmp"]}`,
			`{"sandbox_extra_read_paths": ["/opt"]}`,
			`{"approval_ttl_seconds": 60}`,
			`{"allow_web_tools": false}`,
			`{"allow_loopback_background": true}`,
			`{"web_search_endpoint": "http://127.0.0.1:8888"}`,
			`{"web_domain_allowlist": ["go.dev"]}`,
			`{"web_domain_denylist": ["evil.example"]}`,
			`{"max_download_bytes": 4096}`,
			`{"default_approval_mode": "auto"}`,
			`{"locked": {}}`,
		}
		for _, body := range lockedCases {
			_, err := DecodeSettingsPatch([]byte(body))
			if !errors.Is(err, ErrLockedSetting) {
				t.Errorf("DecodeSettingsPatch(%s) err = %v, want ErrLockedSetting", body, err)
			}
		}
	})

	t.Run("allow_full_access is the only PATCH-able locked key", func(t *testing.T) {
		t.Parallel()

		patch, err := DecodeSettingsPatch([]byte(`{"allow_full_access": true}`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if patch.AllowFullAccess == nil || !*patch.AllowFullAccess {
			t.Fatalf("expected AllowFullAccess=true, got %+v", patch)
		}

		// Nested locked objects stay rejected even when they only carry allow_full_access.
		if _, err := DecodeSettingsPatch([]byte(`{"locked": {"allow_full_access": true}}`)); !errors.Is(err, ErrLockedSetting) {
			t.Errorf("nested locked patch err = %v, want ErrLockedSetting", err)
		}
	})

	t.Run("unknown fields and trailing JSON rejected", func(t *testing.T) {
		t.Parallel()

		badCases := []string{
			`{"unknown_key": 1}`,
			`null`,
			`{"max_steps_per_turn": 10}{"extra":1}`,
		}
		for _, body := range badCases {
			_, err := DecodeSettingsPatch([]byte(body))
			if !errors.Is(err, ErrInvalidSetting) {
				t.Errorf("DecodeSettingsPatch(%s) err = %v, want ErrInvalidSetting", body, err)
			}
		}
	})
}

func TestValidateErgonomicAndLocked(t *testing.T) {
	t.Parallel()

	def := DefaultSettings("/tmp/settings.json")
	if err := ValidateErgonomic(def.Ergonomic, LockedSettings{}); err != nil {
		t.Fatalf("default ergonomic invalid: %v", err)
	}
	if err := ValidateLocked(def.Locked); err != nil {
		t.Fatalf("default locked invalid: %v", err)
	}

	e := def.Ergonomic
	e.DefaultSystemPrompt = strings.Repeat("a", MaxSystemPromptBytes+1)
	if err := ValidateErgonomic(e, LockedSettings{}); !errors.Is(err, ErrInvalidSetting) {
		t.Fatalf("oversized system prompt err = %v, want ErrInvalidSetting", err)
	}

	e = def.Ergonomic
	e.DefaultApprovalMode = ModeAuto
	if err := ValidateErgonomic(e, LockedSettings{}); !errors.Is(err, ErrLockedSetting) {
		t.Fatalf("auto without allow_auto_mode err = %v, want ErrLockedSetting", err)
	}
	if err := ValidateErgonomic(e, LockedSettings{AllowAutoMode: true}); err != nil {
		t.Fatalf("auto with allow_auto_mode=true err = %v, want nil", err)
	}

	e = def.Ergonomic
	e.DefaultApprovalMode = ModeFullAccess
	if err := ValidateErgonomic(e, LockedSettings{}); !errors.Is(err, ErrLockedSetting) {
		t.Fatalf("full-access without allow_full_access err = %v, want ErrLockedSetting", err)
	}
	if err := ValidateErgonomic(e, LockedSettings{AllowFullAccess: true}); err != nil {
		t.Fatalf("full-access with allow_full_access=true err = %v, want nil", err)
	}

	l := def.Locked
	l.ShellEnvAllowlist = []string{"QWG_API_KEY"}
	if err := ValidateLocked(l); !errors.Is(err, ErrInvalidSetting) {
		t.Fatalf("blocked env var err = %v, want ErrInvalidSetting", err)
	}
	l.ShellEnvAllowlist = []string{"DYLD_INSERT_LIBRARIES"}
	if err := ValidateLocked(l); !errors.Is(err, ErrInvalidSetting) {
		t.Fatalf("DYLD env var err = %v, want ErrInvalidSetting", err)
	}
	l.ShellEnvAllowlist = []string{"GOPRIVATE"}
	if err := ValidateLocked(l); err != nil {
		t.Fatalf("valid env var err = %v, want nil", err)
	}

	for _, managed := range []string{
		"HOME", "PATH", "TMPDIR", "GOCACHE", "GOPATH", "GOMODCACHE",
		"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME",
		"GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM", "GOFLAGS", "DEVELOPER_DIR", "SDKROOT",
		"EXA_API_KEY", "TAVILY_API_KEY", "BRAVE_SEARCH_API_KEY", "SEARXNG_URL",
	} {
		if IsAllowedEnvKey(managed) {
			t.Errorf("IsAllowedEnvKey(%q) = true, want false (sandbox-managed)", managed)
		}
		l.ShellEnvAllowlist = []string{managed}
		if err := ValidateLocked(l); !errors.Is(err, ErrInvalidSetting) {
			t.Errorf("ValidateLocked(%q) err = %v, want ErrInvalidSetting", managed, err)
		}
	}

	// Ergonomic web defaults patch decoding & validation.
	webPatch, err := DecodeSettingsPatch([]byte(`{"default_web_tools": true, "web_search_provider": "exa"}`))
	if err != nil {
		t.Fatalf("DecodeSettingsPatch web ergonomic: %v", err)
	}
	if webPatch.DefaultWebTools == nil || !*webPatch.DefaultWebTools || webPatch.WebSearchProvider == nil || *webPatch.WebSearchProvider != "exa" {
		t.Fatalf("unexpected webPatch: %+v", webPatch)
	}

	// Web ergonomic & locked settings validation.
	e = def.Ergonomic
	e.WebSearchProvider = "bing"
	if err := ValidateErgonomic(e, LockedSettings{}); !errors.Is(err, ErrInvalidSetting) {
		t.Errorf("invalid ergonomic WebSearchProvider err = %v, want ErrInvalidSetting", err)
	}

	l = def.Locked
	l.WebSearchEndpoint = "http://127.0.0.1:8888"
	l.WebDomainAllowlist = []string{"*.go.dev", "github.com"}
	l.WebDomainDenylist = []string{"internal.corp"}
	l.MaxDownloadBytes = 1024 * 1024
	if err := ValidateLocked(l); err != nil {
		t.Fatalf("valid web locked settings err = %v", err)
	}

	badWebCases := []func(*LockedSettings){
		func(ls *LockedSettings) { ls.WebSearchEndpoint = "ftp://127.0.0.1:8888" },
		func(ls *LockedSettings) { ls.WebDomainAllowlist = []string{"https://go.dev"} },
		func(ls *LockedSettings) { ls.WebDomainDenylist = []string{"go.dev/path"} },
		func(ls *LockedSettings) { ls.MaxDownloadBytes = 512 },
		func(ls *LockedSettings) { ls.MaxDownloadBytes = MaxAllowedDownloadBytes + 1 },
	}
	for i, mutate := range badWebCases {
		bad := def.Locked
		mutate(&bad)
		if err := ValidateLocked(bad); !errors.Is(err, ErrInvalidSetting) {
			t.Errorf("badWebCases[%d] err = %v, want ErrInvalidSetting", i, err)
		}
	}
}

func TestNewSettingsFieldsAndEnvMasking(t *testing.T) {
	t.Parallel()

	def := DefaultSettings("/tmp/settings.json")
	if !def.Ergonomic.SandboxEnabled || !def.Locked.AllowUnsandboxedExec {
		t.Fatalf("expected sandbox_enabled=true and allow_unsandboxed_exec=true defaults")
	}
	if !def.Ergonomic.AskAutoAllowReadOnly {
		t.Fatalf("expected ask_auto_allow_readonly=true default")
	}

	for _, body := range []string{
		`{"allow_unsandboxed_exec": false}`,
		`{"sandbox_extra_write_paths": ["/tmp/out"]}`,
		`{"browser_url_allowlist": ["https://example.com"]}`,
		`{"browser_url_denylist": ["internal.corp"]}`,
	} {
		if _, err := DecodeSettingsPatch([]byte(body)); !errors.Is(err, ErrLockedSetting) {
			t.Errorf("DecodeSettingsPatch(%s) err = %v, want ErrLockedSetting", body, err)
		}
	}

	if _, err := DecodeSettingsPatch([]byte(`{"shell_env_vars": {"FOO":"BAR"}}`)); !errors.Is(err, ErrInvalidSetting) {
		t.Fatalf("raw shell_env_vars patch should fail with ErrInvalidSetting")
	}

	readonlyPatch, err := DecodeSettingsPatch([]byte(`{"ask_auto_allow_readonly": false}`))
	if err != nil || readonlyPatch.AskAutoAllowReadOnly == nil || *readonlyPatch.AskAutoAllowReadOnly {
		t.Fatalf("DecodeSettingsPatch(ask_auto_allow_readonly=false) = (%+v, %v), want non-nil false", readonlyPatch, err)
	}

	e := def.Ergonomic
	e.InterfaceLayout = "knowledge_work"
	e.DefaultQueueMode = "steer"
	e.ComposerSendKey = "cmd_enter"
	e.ShellEnvVars = map[string]string{"MY_APP_TOKEN": "super-secret"}
	if err := ValidateErgonomic(e, LockedSettings{}); err != nil {
		t.Fatalf("valid new ergonomic settings failed: %v", err)
	}
	masked := e.MaskedShellEnvVars()
	if len(masked) != 1 || masked[0].Key != "MY_APP_TOKEN" || !masked[0].Set {
		t.Fatalf("unexpected masked env vars: %+v", masked)
	}

	for _, badKey := range []string{"HOME", "PATH", "DYLD_LIBRARY_PATH", "lower_case"} {
		bad := def.Ergonomic
		bad.ShellEnvVars = map[string]string{badKey: "v"}
		if err := ValidateErgonomic(bad, LockedSettings{}); !errors.Is(err, ErrInvalidSetting) {
			t.Errorf("ValidateErgonomic bad env key %q err = %v, want ErrInvalidSetting", badKey, err)
		}
	}

	badWrite := def.Locked
	badWrite.SandboxExtraWritePaths = []string{"/usr/bin"}
	if err := ValidateLocked(badWrite); err == nil {
		t.Fatalf("expected /usr/bin extra write path to fail")
	}

	l := def.Locked
	l.BrowserURLAllowlist = []string{"https://docs.example.com/api", "*.go.dev"}
	l.BrowserURLDenylist = []string{"admin.internal"}
	if err := ValidateLocked(l); err != nil {
		t.Fatalf("valid browser URL rules failed: %v", err)
	}
	l.BrowserURLAllowlist = []string{"ftp://bad.example"}
	if err := ValidateLocked(l); !errors.Is(err, ErrInvalidSetting) {
		t.Fatalf("expected invalid browser URL scheme to fail, got %v", err)
	}

	if def.Ergonomic.MaxConcurrentAutomations != DefaultMaxConcurrentAutomations {
		t.Fatalf("default max_concurrent_automations = %d, want %d", def.Ergonomic.MaxConcurrentAutomations, DefaultMaxConcurrentAutomations)
	}
	for _, valid := range []int{1, 4, 8} {
		ea := def.Ergonomic
		ea.MaxConcurrentAutomations = valid
		if err := ValidateErgonomic(ea, LockedSettings{}); err != nil {
			t.Errorf("ValidateErgonomic max_concurrent_automations=%d unexpected err: %v", valid, err)
		}
	}
	for _, invalid := range []int{0, -1, 9} {
		ea := def.Ergonomic
		ea.MaxConcurrentAutomations = invalid
		if err := ValidateErgonomic(ea, LockedSettings{}); !errors.Is(err, ErrInvalidSetting) {
			t.Errorf("ValidateErgonomic max_concurrent_automations=%d err=%v, want ErrInvalidSetting", invalid, err)
		}
	}
}
