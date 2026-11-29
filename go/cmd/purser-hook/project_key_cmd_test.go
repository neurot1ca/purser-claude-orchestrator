package main

import (
	"io"
	"os"
	"testing"

	"purser-hook/internal/projectkey"
)

func TestProjectKeyCommand(t *testing.T) {
	repo := t.TempDir()
	oldArgs, oldStdout := os.Args, os.Stdout
	t.Cleanup(func() { os.Args, os.Stdout = oldArgs, oldStdout })
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	os.Args = []string{"purser-hook", "project-key", repo}
	os.Stdout = writer
	code := privateMain()
	_ = writer.Close()
	os.Stdout = oldStdout
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if want := projectkey.For(repo) + "\n"; code != 0 || string(output) != want {
		t.Fatalf("project-key output = %q, code %d; want %q, 0", output, code, want)
	}
}
