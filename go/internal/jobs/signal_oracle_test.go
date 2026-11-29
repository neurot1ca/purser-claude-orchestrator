package jobs

import (
	"io"
	"net"
	"testing"
	"time"
)

func TestSignalHostDoesNotCloseOnPartialCredentialMismatch(t *testing.T) {
	for _, test := range []struct {
		name    string
		partial string
		rest    string
		valid   bool
	}{
		{name: "wrong prefix", partial: "job:wr", rest: "ong:PING\n"},
		{name: "right prefix", partial: "job:se", rest: "cret:PING\n", valid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, client := net.Pipe()
			host := &SignalHost{jobID: "job", token: "secret", terminal: make(chan struct{})}
			go host.handle(server)
			defer client.Close()

			if _, err := io.WriteString(client, test.partial); err != nil {
				t.Fatalf("write partial frame: %v", err)
			}
			time.Sleep(2 * signalCompleteReadBound)
			if _, err := io.WriteString(client, test.rest); err != nil {
				t.Fatalf("connection closed before the frame was complete: %v", err)
			}
			_ = client.SetReadDeadline(time.Now().Add(time.Second))
			var response [1]byte
			n, err := client.Read(response[:])
			if test.valid && (n != 1 || err != nil || response[0] != '1') {
				t.Fatalf("valid partial PING response = %q, n=%d, err=%v", response, n, err)
			}
			if !test.valid && (n != 0 || err == nil) {
				t.Fatalf("wrong credential response = %q, n=%d, err=%v", response, n, err)
			}
		})
	}
}

func TestSignalHostRejectsTrailingData(t *testing.T) {
	server, client := net.Pipe()
	cancelled := make(chan struct{}, 1)
	host := &SignalHost{jobID: "job", token: "secret", cancel: func() bool {
		cancelled <- struct{}{}
		return true
	}}
	go host.handle(server)
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(time.Second))
	if _, err := io.WriteString(client, "job:secret:CANCEL\nextra"); err != nil {
		t.Fatal(err)
	}
	var response [1]byte
	if n, err := client.Read(response[:]); n != 0 || err != io.EOF {
		t.Fatalf("trailing data response: n=%d err=%v", n, err)
	}
	select {
	case <-cancelled:
		t.Fatal("CANCEL executed despite trailing data")
	default:
	}
}

func TestSignalHostFragmentedCancel(t *testing.T) {
	server, client := net.Pipe()
	cancelled := make(chan struct{}, 1)
	host := &SignalHost{jobID: "job", token: "secret", cancel: func() bool {
		cancelled <- struct{}{}
		return true
	}}
	go host.handle(server)
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(time.Second))
	for i, fragment := range []string{"job:se", "cret:CA", "NCEL\n"} {
		if i > 0 {
			time.Sleep(2 * signalCompleteReadBound)
		}
		if _, err := io.WriteString(client, fragment); err != nil {
			t.Fatalf("write fragment %d: %v", i, err)
		}
	}
	var response [1]byte
	if _, err := io.ReadFull(client, response[:]); err != nil || response[0] != '1' {
		t.Fatalf("fragmented CANCEL response = %q, err=%v", response, err)
	}
	select {
	case <-cancelled:
	default:
		t.Fatal("fragmented CANCEL did not execute")
	}
}

func TestSignalHostValidPingAndCancel(t *testing.T) {
	terminal := make(chan struct{})
	host, err := StartSignalHost("job", "secret", terminal, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	for _, request := range []struct {
		name string
		call func(string, string, string, time.Duration) (bool, error)
	}{
		{name: "PING", call: SignalPing},
		{name: "CANCEL", call: SignalCancel},
	} {
		t.Run(request.name, func(t *testing.T) {
			ok, err := request.call(host.Addr().String(), "job", "secret", time.Second)
			if err != nil || !ok {
				t.Fatalf("%s: ok=%v err=%v", request.name, ok, err)
			}
		})
	}
}
