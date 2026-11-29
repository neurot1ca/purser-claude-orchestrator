package jobs

import (
	"bytes"
	"io"
	"strings"
	"sync"
	"testing"
)

func TestConcurrentCaptureWritesAndClose(t *testing.T) {
	var output bytes.Buffer
	capture := &limitedCapture{file: &output, limit: 4096, head: 2048}
	var writers sync.WaitGroup
	for _, value := range []string{"stdout", "stderr"} {
		writers.Add(1)
		go func(value string) {
			defer writers.Done()
			for i := 0; i < 100; i++ {
				if _, err := io.WriteString(capture, strings.Repeat(value, 4)); err != nil {
					t.Errorf("capture.Write: %v", err)
					return
				}
			}
		}(value)
	}
	writers.Wait()
	if err := capture.Finish(); err != nil {
		t.Fatal(err)
	}
	finished := output.String()
	if n, err := io.WriteString(capture, "late write"); err != nil || n != len("late write") {
		t.Fatalf("late capture.Write = %d, %v", n, err)
	}
	if output.String() != finished {
		t.Fatal("capture changed after Finish")
	}

	var tail tailBuffer
	tail.limit = 4096
	writers = sync.WaitGroup{}
	for _, value := range []string{"stdout", "stderr"} {
		writers.Add(1)
		go func(value string) {
			defer writers.Done()
			for i := 0; i < 100; i++ {
				if _, err := io.WriteString(&tail, value); err != nil {
					t.Errorf("tail.Write: %v", err)
					return
				}
			}
		}(value)
	}
	writers.Wait()
	got := tail.String()
	if len(got) != 1200 || strings.Contains(got, "late write") {
		t.Fatalf("tail snapshot has %d bytes", len(got))
	}
	if n, err := io.WriteString(&tail, "late write"); err != nil || n != len("late write") {
		t.Fatalf("late tail.Write = %d, %v", n, err)
	}
	if tail.String() != got {
		t.Fatal("tail changed after String")
	}
}
