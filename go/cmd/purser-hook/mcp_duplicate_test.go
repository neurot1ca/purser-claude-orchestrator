package main

import (
	"bytes"
	"testing"
)

func TestMCPHandleRejectsDuplicateRawFrameKeys(t *testing.T) {
	for _, line := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{},"params":{"name":"ping"}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"codex_apply","arguments":{"jobId":"one","jobId":"two"}}}`,
	} {
		var out bytes.Buffer
		(&mcpServer{out: &out}).handle([]byte(line))
		want := `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}` + "\n"
		if out.String() != want {
			t.Errorf("duplicate raw frame was not rejected with parse error:\n got %s\nwant %s", out.String(), want)
		}
	}
}
