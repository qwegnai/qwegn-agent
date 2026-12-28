/**
 * Shared Secrets Vault mode metadata, validators, and sensitive-paste detector.
 * Zero network, DOM-API safe, keeps settings-vault.js and secret-entry-* compact.
 */

export const SECRET_NAME_RE = /^[A-Z][A-Z0-9_]{0,63}$/;

export const RESERVED_KEYS = new Set([
  "PATH", "HOME", "TMPDIR", "GOCACHE", "GOPATH", "GOMODCACHE",
  "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME",
  "BASH_ENV", "ENV", "ZDOTDIR", "IFS", "SHELLOPTS",
  "NODE_OPTIONS", "PYTHONPATH", "PYTHONSTARTUP", "PYTHONDONTWRITEBYTECODE",
  "RUBYOPT", "PERL5OPT", "GIT_SSH_COMMAND", "GIT_CONFIG_GLOBAL",
  "GIT_CONFIG_NOSYSTEM", "GIT_TERMINAL_PROMPT", "GOFLAGS", "DEVELOPER_DIR",
  "SDKROOT", "TERM", "NO_COLOR", "LANG", "LC_ALL",
  "QWEN_API_KEY", "EXA_API_KEY", "TAVILY_API_KEY", "BRAVE_SEARCH_API_KEY", "SEARXNG_URL",
]);

export const EXPOSURE_MODES = [
  { id: "http", label: "HTTPS Bearer / Header (vault_http, recommended)", short: "HTTPS header", kind: "http", hdrName: "Authorization", hdrFmt: "Bearer {{secret}}" },
  { id: "http_basic", label: "HTTPS Basic Auth (user + password)", short: "Basic auth", kind: "http", hdrName: "Authorization", hdrFmt: "Basic {{basic}}" },
  { id: "http_hmac", label: "Outbound Webhook HMAC-SHA256 Signing", short: "HMAC header", kind: "http", hdrName: "X-Signature-256", hdrFmt: "sha256={{signature}}" },
  { id: "totp", label: "2FA / TOTP Seed (RFC 6238)", short: "TOTP code", kind: "totp", hdrName: "", hdrFmt: "" },
  { id: "pipe_fd", label: "Pipe FD 3 (direct-exec CLI stdin)", short: "Stdin pipe", kind: "bin", hdrName: "", hdrFmt: "" },
  { id: "env", label: "Scoped Env (legacy CLI / stdio MCP)", short: "Env var", kind: "bin", hdrName: "", hdrFmt: "" },
];

export function isHTTPMode(mode) {
  return mode === "http" || mode === "http_basic" || mode === "http_hmac";
}

export function modeDefaults(mode) {
  return EXPOSURE_MODES.find((m) => m.id === mode) || EXPOSURE_MODES[0];
}

export function exposureLabel(mode) {
  return EXPOSURE_MODES.find((m) => m.id === mode)?.short || String(mode || "Secret");
}

export function validateVaultName(name) {
  const clean = String(name || "").trim().toUpperCase();
  if (!clean) return "Enter an uppercase secret name (e.g. GITHUB_TOKEN).";
  if (!SECRET_NAME_RE.test(clean)) return "Use uppercase A–Z, 0–9, and underscores (start with A–Z, max 64 chars).";
  if (clean.startsWith("QWG_") || clean.startsWith("DYLD_") || clean.startsWith("LD_") || clean.startsWith("BASH_FUNC_") || RESERVED_KEYS.has(clean)) {
    return `${clean} is reserved or blocked by security policy.`;
  }
  return "";
}

export function splitCsv(raw) {
  return String(raw || "").split(",").map((s) => s.trim()).filter(Boolean);
}

const SUGGESTION_RULES = [
  { re: /(?:gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{20,})/, label: "GitHub token", name: "GITHUB_TOKEN", mode: "http", hosts: "api.github.com", bins: "" },
  { re: /sk-ant-[A-Za-z0-9_-]{16,}/, label: "Anthropic API key", name: "ANTHROPIC_API_KEY", mode: "http", hosts: "api.anthropic.com", bins: "" },
  { re: /(?:sk-proj-[A-Za-z0-9_-]{12,}|sk-[A-Za-z0-9_-]{16,})/, label: "API key", name: "API_KEY", mode: "http", hosts: "", bins: "" },
  { re: /xox[bp]-[A-Za-z0-9-]{16,}/, label: "Slack token", name: "SLACK_TOKEN", mode: "http", hosts: "slack.com", bins: "" },
  { re: /glpat-[A-Za-z0-9_-]{16,}/, label: "GitLab token", name: "GITLAB_TOKEN", mode: "http", hosts: "gitlab.com", bins: "" },
  { re: /AKIA[0-9A-Z]{16}/, label: "AWS access key", name: "AWS_ACCESS_KEY", mode: "env", hosts: "", bins: "aws" },
  { re: /AIza[0-9A-Za-z_-]{20,}/, label: "Google API key", name: "GOOGLE_API_KEY", mode: "http", hosts: "googleapis.com", bins: "" },
  { re: /npm_[A-Za-z0-9]{20,}/, label: "npm token", name: "NPM_TOKEN", mode: "pipe_fd", hosts: "", bins: "npm" },
  { re: /hf_[A-Za-z0-9]{20,}/, label: "Hugging Face token", name: "HF_TOKEN", mode: "http", hosts: "huggingface.co", bins: "" },
  { re: /otpauth:\/\/totp\/\S+/i, label: "2FA TOTP seed", name: "APP_TOTP", mode: "totp", hosts: "", bins: "" },
  { re: /(?:postgres(?:ql)?|mysql|redis|rediss|mongodb(?:\+srv)?):\/\/[^:\s/]+:[^@\s/]+@\S+/i, label: "database DSN", name: "DATABASE_URL", mode: "env", hosts: "", bins: "psql" },
  { re: /-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----/, label: "PEM private key", name: "PRIVATE_KEY", mode: "pipe_fd", hosts: "", bins: "" },
  { re: /eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}/, label: "JWT token", name: "JWT_TOKEN", mode: "http", hosts: "", bins: "" },
];

export function detectSecretSuggestion(text) {
  const s = String(text || "");
  for (const rule of SUGGESTION_RULES) {
    if (rule.re.test(s)) {
      return { label: rule.label, name: rule.name, mode: rule.mode, hosts: rule.hosts, bins: rule.bins };
    }
  }
  return null;
}

export function looksLikeSecretPaste(text) {
  return detectSecretSuggestion(text) !== null;
}
