package initsetup

import (
	"errors"
	"testing"
)

// Provider-only fixtures retain the observed ANSI/bullet/display-name shape.
const goAuthOutput = "\x1b[90m•\x1b[0m  OpenCode Go \x1b[90mapi\x1b[0m\n"
const zenAuthOutput = "\x1b[90m•\x1b[0m  OpenCode Zen \x1b[90mapi\x1b[0m\n"

func TestResolveOpenCodeModel(t *testing.T) {
	all := []map[string]any{
		{"id": "opencode/gemini-3.5-flash-free"},
		{"id": "opencode/gemini-3.5-flash"},
		{"id": "opencode-go/gemini-3.5-flash"},
	}
	tests := []struct {
		name, requested, authOutput string
		authErr                     error
		want                        string
	}{
		{name: "Go auth wins over Zen", requested: "flash", authOutput: goAuthOutput + zenAuthOutput, want: "opencode-go/gemini-3.5-flash"},
		{name: "providerless model id", requested: "gemini-3.5-flash", authOutput: goAuthOutput, want: "opencode-go/gemini-3.5-flash"},
		{name: "Zen auth prefers paid", requested: "flash", authOutput: zenAuthOutput, want: "opencode/gemini-3.5-flash"},
		{name: "listed Go is not auth", requested: "flash", want: "opencode/gemini-3.5-flash-free"},
		{name: "explicit id", requested: "opencode/gemini-3.5-flash-free", authOutput: goAuthOutput, want: "opencode/gemini-3.5-flash-free"},
		{name: "auth failure ignores partial output", requested: "flash", authOutput: goAuthOutput + zenAuthOutput, authErr: errors.New("fake timeout"), want: "opencode/gemini-3.5-flash-free"},
		{name: "no tier match keeps input", requested: "unknown", authOutput: goAuthOutput + zenAuthOutput, want: "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolveOpenCodeModel(tt.requested, all, tt.authOutput, tt.authErr); got != tt.want {
				t.Fatalf("resolveOpenCodeModel() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAuthProviderListed(t *testing.T) {
	tests := []struct {
		name, output    string
		goAuth, zenAuth bool
	}{
		{name: "observed Go row", output: goAuthOutput, goAuth: true},
		{name: "Zen display name", output: zenAuthOutput, zenAuth: true},
		{name: "ids with box drawing and mixed case", output: "│  OPENCODE-GO api\n│  OpenCode api\n", goAuth: true, zenAuth: true},
		{name: "Go id must not match Zen", output: "• opencode-go api\n", goAuth: true},
		{name: "unrelated provider and heading", output: "Credentials /example/opencode/auth.json\n• other-provider api\n"},
		{name: "similar provider", output: "• opencode-other api\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := authProviderListed(tt.output, "opencode-go"); got != tt.goAuth {
				t.Errorf("Go auth = %v, want %v", got, tt.goAuth)
			}
			if got := authProviderListed(tt.output, "opencode"); got != tt.zenAuth {
				t.Errorf("Zen auth = %v, want %v", got, tt.zenAuth)
			}
		})
	}
}

func TestOpenCodeRoleOptions(t *testing.T) {
	models := []map[string]any{
		{"id": "opencode/gemini-3.5-flash-free", "family": "google"},
		{"id": "opencode/gemini-3.5-flash", "family": "google"},
		{"id": "opencode-go/gemini-3.5-flash", "family": "google"},
	}
	tests := []struct {
		name, output, want string
		err                error
	}{
		{name: "Go first", output: goAuthOutput + zenAuthOutput, want: "opencode-go/gemini-3.5-flash"},
		{name: "Zen first", output: zenAuthOutput, want: "opencode/gemini-3.5-flash"},
		{name: "unauthenticated preserves free group", want: "opencode/gemini-3.5-flash-free"},
		{name: "failure preserves free group", output: goAuthOutput, err: errors.New("fake timeout"), want: "opencode/gemini-3.5-flash-free"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			priority := func(id string) int { return openCodeModelTier(id, tt.output, tt.err) }
			options := modelOptions("opencode", models, priority)
			first := options[0].(map[string]any)
			if got := first["models"].([]string)[0]; got != tt.want {
				t.Fatalf("first model = %q, want %q", got, tt.want)
			}
			// A recommended free group must not displace an authenticated option
			// when the actual init JSON is compacted.
			for _, option := range options {
				entry := option.(map[string]any)
				entry["recommended"] = entry["models"].([]string)[0] == "opencode/gemini-3.5-flash-free"
			}
			agent := map[string]any{"options": options}
			detected := map[string]any{"agents": map[string]any{"opencode": agent}}
			compactDetection(detected, func() (string, error) { return tt.output, tt.err })
			compacted := agent["options"].([]any)
			if got := compacted[0].(map[string]any)["models"].([]string)[0]; got != tt.want {
				t.Fatalf("first compacted model = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPaidOpenCodeCoderDefault(t *testing.T) {
	models := []map[string]any{
		{"id": "opencode-go/deepseek-v4-flash"},
		{"id": "opencode/deepseek-v4-pro"},
		{"id": "opencode-go/deepseek-v4-pro"},
		{"id": "opencode/deepseek-v99-free"},
		{"id": "opencode-go/deepseek-v99-free"},
		{"id": "opencode/big-pickle"},
		{"id": "deepseek/deepseek-v99"},
	}
	for _, tt := range []struct {
		name, auth, want string
		err              error
	}{
		{name: "Go before Zen", auth: goAuthOutput + zenAuthOutput, want: "opencode-go/deepseek-v4-pro"},
		{name: "Zen without Go", auth: zenAuthOutput, want: "opencode/deepseek-v4-pro"},
		{name: "listed models without subscription"},
		{name: "partial auth result", auth: goAuthOutput, err: errors.New("fake timeout")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			priority := func(id string) int { return openCodeModelTier(id, tt.auth, tt.err) }
			if got := paidDeepSeekModel(models, priority); got != tt.want {
				t.Fatalf("paid OpenCode coder model = %q, want %q", got, tt.want)
			}
		})
	}
}
