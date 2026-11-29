package jobs

import (
	"runtime"
	"strings"
	"testing"
)

func TestValidationEnvironmentKeyCaseByOS(t *testing.T) {
	tests := []struct {
		goos      string
		left      string
		right     string
		wantEqual bool
	}{
		{goos: "windows", left: "http_proxy", right: "HTTP_PROXY", wantEqual: true},
		{goos: "linux", left: "http_proxy", right: "HTTP_PROXY", wantEqual: false},
		{goos: "darwin", left: "npm_config_cache", right: "NPM_CONFIG_CACHE", wantEqual: false},
	}
	for _, tt := range tests {
		t.Run(tt.goos, func(t *testing.T) {
			gotEqual := validationEnvKey(tt.left, tt.goos) == validationEnvKey(tt.right, tt.goos)
			if gotEqual != tt.wantEqual {
				t.Fatalf("%s key comparison equality = %v, want %v", tt.goos, gotEqual, tt.wantEqual)
			}
		})
	}
}

func TestValidationEnvironmentPreservesOriginalKeyCase(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		if got := validationEnvKey("http_proxy", goos); got != "http_proxy" {
			t.Fatalf("%s key = %q", goos, got)
		}
	}
	if got := validationEnvKey("http_proxy", "windows"); got != "HTTP_PROXY" {
		t.Fatalf("windows key = %q", got)
	}
	got := replaceValidationEnv([]string{"http_proxy=lower", "HTTP_PROXY=upper"}, "HTTP_PROXY", "replacement")
	if runtime.GOOS == "windows" {
		if len(got) != 1 || got[0] != "HTTP_PROXY=replacement" {
			t.Fatalf("Windows replacement = %#v", got)
		}
	} else if len(got) != 2 || got[0] != "http_proxy=lower" || !strings.Contains(strings.Join(got, "\n"), "HTTP_PROXY=replacement") {
		t.Fatalf("%s replacement = %#v", runtime.GOOS, got)
	}
	t.Setenv("npm_config_case_fixture", "lower")
	env := validationEnvironment(t.TempDir())
	found := false
	for _, entry := range env {
		if entry == "npm_config_case_fixture=lower" {
			found = true
		}
		if entry == "NPM_CONFIG_CASE_FIXTURE=lower" {
			t.Fatal("validationEnvironment changed the original key case")
		}
	}
	if !found {
		t.Fatal("validationEnvironment dropped a lowercase environment key")
	}
}
