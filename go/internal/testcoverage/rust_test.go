package testcoverage

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseRustLCOVNormalizesAndRejectsOutsideSrc(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "src", "lib.rs")
	data := []byte("TN:\nSF:" + inside + "\nDA:1,1\nLF:1\nLH:1\nend_of_record\n")
	c, lines, covered, err := parseRustLCOV(data, root)
	if err != nil || c.Executable != 1 || c.Covered != 1 || strings.Join(lines, ",") != "src/lib.rs:1" || strings.Join(covered, ",") != "src/lib.rs:1" {
		t.Fatalf("counts=%+v lines=%v covered=%v err=%v", c, lines, covered, err)
	}
	for _, outside := range []string{filepath.Join(root, "tests", "x.rs"), filepath.Join(t.TempDir(), "src", "lib.rs")} {
		if _, _, _, err = parseRustLCOV([]byte("TN:\nSF:"+outside+"\nDA:1,1\nLF:1\nLH:1\nend_of_record\n"), root); err == nil {
			t.Fatalf("accepted outside source %s", outside)
		}
	}
}

func TestParseRustJUnitAttributesOnlyPassingNewTargets(t *testing.T) {
	xml := `<testsuites><testsuite name="demo::x"><testcase name="new"/><testcase name="bad"><failure/></testcase></testsuite><testsuite name="demo::old"><testcase name="existing"/></testsuite></testsuites>`
	passed, err := parseRustJUnit([]byte(xml), "demo", []string{"x"})
	if err != nil || len(passed) != 1 || passed[0] != "demo::x/new" {
		t.Fatalf("passed=%v err=%v", passed, err)
	}
	if _, err = parseRustJUnit([]byte("<"), "demo", []string{"x"}); err == nil {
		t.Fatal("accepted unparsable JUnit")
	}
}

func TestParseRustJUnitFullRunPreservesPassingTests(t *testing.T) {
	xml := `<testsuites><testsuite name="demo"><testcase name="unit"/></testsuite><testsuite name="demo::added"><testcase name="new"/><testcase name="ignored"><skipped/></testcase></testsuite><testsuite name="other::x"><testcase name="unrelated"/></testsuite></testsuites>`
	passed, err := parseRustJUnit([]byte(xml), "demo", nil)
	if err != nil || strings.Join(passed, ",") != "demo/unit,demo::added/new" {
		t.Fatalf("full-run tests=%v err=%v", passed, err)
	}
}

func TestDiscoverRustPackagesUsesTrackedCargoPackages(t *testing.T) {
	root := t.TempDir()
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = root
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s %v", b, err)
	}
	for name, body := range map[string]string{
		"Cargo.toml":        "[workspace]\nmembers=[\"member\"]\n",
		"member/Cargo.toml": "[package]\nname=\"member\"\nversion=\"0.1.0\"\n",
		"target/Cargo.toml": "[package]\nname=\"built\"\nversion=\"0.1.0\"\n",
		"vendor/Cargo.toml": "[package]\nname=\"vendored\"\nversion=\"0.1.0\"\n",
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	cmd = exec.Command("git", "add", ".")
	cmd.Dir = root
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %s %v", b, err)
	}
	packages, err := discoverRustPackages(context.Background(), root)
	if err != nil || len(packages) != 1 || packages[0].root != "member" || packages[0].crate != "member" {
		t.Fatalf("packages=%+v err=%v", packages, err)
	}
}

func TestRustChangedFileGate(t *testing.T) {
	root := t.TempDir()
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s: %v", args, b, err)
		}
	}
	gitRun("init", "-q")
	write := func(name, value string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("Cargo.toml", "[package]\nname=\"demo\"\nversion=\"0.1.0\"\nedition=\"2021\"\n")
	write("Cargo.lock", "version = 3\n")
	write("src/lib.rs", "pub fn value() -> bool { true }\n")
	write("tests/old.rs", "#[test] fn old() {}\n")
	gitRun("add", ".")
	gitRun("-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-qm", "baseline")
	p := rustPackage{root: "", crate: "demo"}
	cfg := &RustConfig{Manifest: rustFileHash(filepath.Join(root, "Cargo.toml")), Lock: rustFileHash(filepath.Join(root, "Cargo.lock"))}
	write("tests/new.rs", "#[test] fn new() {}\n")
	if err := rustChangesAllowed(context.Background(), root, p, []string{"tests/new.rs"}, cfg); err != nil {
		t.Fatalf("new test rejected: %v", err)
	}
	for _, changed := range []string{"src/lib.rs", "tests/old.rs", "Cargo.toml", "Cargo.lock"} {
		t.Run(changed, func(t *testing.T) {
			// Restore the baseline and introduce one forbidden modification.
			cmd := exec.Command("git", "checkout", "--", ".")
			cmd.Dir = root
			if b, e := cmd.CombinedOutput(); e != nil {
				t.Fatalf("restore: %s %v", b, e)
			}
			write("tests/new.rs", "#[test] fn new() {}\n")
			write(changed, "changed\n")
			if err := rustChangesAllowed(context.Background(), root, p, []string{"tests/new.rs"}, cfg); err == nil {
				t.Fatalf("accepted changed %s", changed)
			}
		})
	}
}

func TestRustMissingPrerequisiteReasons(t *testing.T) {
	if _, err := exec.LookPath("cargo"); err != nil {
		t.Skip("missing tool: cargo")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("missing tool: git")
	}
	for _, tc := range []struct{ name, output, want string }{
		{"cargo-llvm-cov", "", "cargo-llvm-cov is unavailable"},
		{"cargo-nextest", "", "cargo-nextest is unavailable"},
		{"llvm-tools", "error: llvm-tools component is not installed", "llvm-tools component is unavailable"},
		{"offline dependencies", "error: no matching package named foo found", "offline locked Rust test run failed (dependencies may not be cached)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := "run"
			if tc.name == "cargo-llvm-cov" {
				tool = "llvm-cov"
			}
			if tc.name == "cargo-nextest" {
				tool = "nextest"
			}
			got := rustRunFailure(tc.output, errorsForRustTest(tc.name), tool)
			if !strings.Contains(got.Error(), tc.want) {
				t.Fatalf("reason=%v, want %q", got, tc.want)
			}
		})
	}
	if _, err := parseRustJUnit(nil, "demo", []string{"x"}); err == nil {
		t.Fatal("missing JUnit did not fail closed")
	}
	t.Setenv("PATH", t.TempDir())
	if _, _, err := executeRust(context.Background(), t.TempDir(), rustPackage{}, &RustConfig{}, nil); err == nil || err.Error() != "cargo is unavailable" {
		t.Fatalf("missing cargo reason=%v", err)
	}
}

func errorsForRustTest(name string) error {
	if name == "cargo-llvm-cov" || name == "cargo-nextest" {
		return exec.ErrNotFound
	}
	return nil
}

func TestRustRealToolsAttributeNewIntegrationTest(t *testing.T) {
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("missing tool: cargo")
	}
	for _, tool := range []string{"llvm-cov", "nextest"} {
		cmd := exec.Command(cargo, tool, "--version")
		if err := cmd.Run(); err != nil {
			t.Skip("missing tool: cargo " + tool)
		}
	}
	for _, rejected := range []bool{false, true} {
		t.Run(map[bool]string{false: "positive", true: "unattributable"}[rejected], func(t *testing.T) {
			root := t.TempDir()
			run := func(args ...string) {
				t.Helper()
				cmd := exec.Command("git", args...)
				cmd.Dir = root
				if b, e := cmd.CombinedOutput(); e != nil {
					t.Fatalf("git %v: %s %v", args, b, e)
				}
			}
			write := func(name, value string) {
				t.Helper()
				path := filepath.Join(root, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(value), 0644); err != nil {
					t.Fatal(err)
				}
			}
			write("Cargo.toml", "[package]\nname=\"rust_fixture\"\nversion=\"0.1.0\"\nedition=\"2021\"\n")
			write("Cargo.lock", "version = 3\n\n[[package]]\nname = \"rust_fixture\"\nversion = \"0.1.0\"\n")
			write("src/lib.rs", "pub fn answer() -> i32 {\n    42\n}\n\n#[cfg(test)]\nmod tests {\n    #[test]\n    fn baseline() { assert!(true); }\n}\n")
			run("init", "-q")
			run("add", ".")
			run("-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-qm", "baseline")
			before := MeasureRustPackage(context.Background(), root, 5*time.Minute, 100)
			if before.Status != "measured" {
				t.Skipf("Rust real-tool baseline unavailable: %s", before.Reason)
			}
			source := "#[test]\nfn covers_answer() { assert_eq!(rust_fixture::answer(), 42); }\n"
			if rejected {
				source = "#[test]\n#[ignore]\nfn ignored() { assert_eq!(rust_fixture::answer(), 42); }\n"
			}
			write("tests/x.rs", source)
			first, _, firstErr := MeasureRustTests(context.Background(), root, before, []string{"tests/x.rs"}, 5*time.Minute)
			if rejected {
				if firstErr == nil {
					t.Fatal("ignored test was attributed")
				}
				return
			}
			if firstErr != nil {
				t.Fatalf("targeted run: %v", firstErr)
			}
			second, _, err := MeasureRustTests(context.Background(), root, before, []string{"tests/x.rs"}, 5*time.Minute)
			if err != nil {
				t.Fatalf("second targeted run: %v", err)
			}
			gain, err := AttributedRustGain(beforeRawLCOV(t, before), first, second)
			if err != nil || gain <= 0 {
				t.Fatalf("gain=%d err=%v", gain, err)
			}
		})
	}
}

func beforeRawLCOV(t *testing.T, e Evidence) []byte { t.Helper(); return []byte(e.Raw) }
