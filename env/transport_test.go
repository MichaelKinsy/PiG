package env

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type fakeTransport struct {
	mu      sync.Mutex
	closed  bool
	onWrite func(data []byte)
	onClose func()
}

func (f *fakeTransport) Write(data []byte) {
	f.mu.Lock()
	fn := f.onWrite
	f.mu.Unlock()
	if fn != nil {
		fn(data)
	}
}

func (f *fakeTransport) Close() {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.closed = true
	fn := f.onClose
	f.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// TestConnectionTransport492bd42e57 verifies ConnectionOptions.Transport lifecycle:
// sync line + hello handshake, request/reply, log capture on start failure, custom RemoteError preservation,
// and reconnect after transport end (Pi 492bd42e57).
func TestConnectionTransport492bd42e57(t *testing.T) {
	t.Run("serves hello and requests over a custom transport and reconnects after end", func(t *testing.T) {
		var starts atomic.Int32
		var closedCount atomic.Int32
		var activeEvents TransportEvents
		var eventsMu sync.Mutex

		conn := NewConnection(ConnectionOptions{
			Transport: func(_ context.Context, token string, events TransportEvents) (Transport, error) {
				n := starts.Add(1)
				eventsMu.Lock()
				activeEvents = events
				eventsMu.Unlock()

				ft := &fakeTransport{
					onClose: func() { closedCount.Add(1) },
				}
				var buf []byte
				ft.onWrite = func(data []byte) {
					buf = append(buf, data...)
					for len(buf) >= 4 {
						length := int(binary.BigEndian.Uint32(buf[:4]))
						if len(buf) < 4+length {
							return
						}
						body := buf[4 : 4+length]
						buf = buf[4+length:]
						id := binary.BigEndian.Uint32(body[1:5])
						jsonLen := int(binary.BigEndian.Uint32(body[5:9]))
						var req Json
						if err := json.Unmarshal(body[9:9+jsonLen], &req); err != nil {
							return
						}
						switch req["op"] {
						case "hello":
							frame, _ := encodeFrame(frameResult, id, Json{
								"protocol": 1, "version": "test", "os": "linux", "arch": "x86_64",
								"home": "/home/u", "tmpdir": "/tmp", "separator": "/", "cwd": "/work", "pid": int(n),
							}, nil)
							events.Data(frame)
						case "echo":
							frame, _ := encodeFrame(frameResult, id, Json{"seen": req["msg"], "session": int(n)}, nil)
							events.Data(frame)
						}
					}
				}
				go func() {
					events.Data([]byte("banner noise\nPI-ENV " + token + "\n"))
				}()
				return ft, nil
			},
		})
		defer conn.Close()

		ctx := context.Background()
		info, err := conn.Info(ctx)
		if err != nil {
			t.Fatalf("Info: %v", err)
		}
		if info.Pid != 1 || info.OS != "linux" {
			t.Fatalf("info = %+v, want pid=1 os=linux", info)
		}
		reply, err := conn.Request(ctx, "echo", Json{"msg": "hi"}, RequestOptions{})
		if err != nil || reply.JSON["seen"] != "hi" {
			t.Fatalf("reply = (%+v, %v)", reply, err)
		}

		// End the transport and verify the next request starts a second session.
		eventsMu.Lock()
		ev := activeEvents
		eventsMu.Unlock()
		ev.End(errors.New("relay closed"))

		reply, err = conn.Request(ctx, "echo", Json{"msg": "again"}, RequestOptions{})
		if err != nil || reply.JSON["session"] != float64(2) {
			t.Fatalf("second session reply = (%+v, %v)", reply, err)
		}
		conn.Close()
		if closedCount.Load() < 2 {
			t.Fatalf("closedCount = %d, want >= 2", closedCount.Load())
		}
	})

	t.Run("preserves custom RemoteError from transport open and attaches log tail on early end", func(t *testing.T) {
		wantErr := NewRemoteError(Json{"code": "relay_offline", "message": "agent offline", "lost": true})
		conn := NewConnection(ConnectionOptions{
			Transport: func(_ context.Context, _ string, _ TransportEvents) (Transport, error) {
				return nil, wantErr
			},
		})
		defer conn.Close()
		_, err := conn.Info(context.Background())
		var re *RemoteError
		if !errors.As(err, &re) || re.Code != "relay_offline" {
			t.Fatalf("err = %v, want RemoteError code=relay_offline", err)
		}

		conn2 := NewConnection(ConnectionOptions{
			Transport: func(_ context.Context, _ string, events TransportEvents) (Transport, error) {
				go func() {
					events.Log("fatal: bad token\n")
					events.End(errors.New("channel closed"))
				}()
				return &fakeTransport{}, nil
			},
		})
		defer conn2.Close()
		_, err = conn2.Info(context.Background())
		if err == nil || !strings.Contains(err.Error(), "channel closed") || !strings.Contains(err.Error(), "fatal: bad token") {
			t.Fatalf("early end err = %v, want channel closed + stderr tail", err)
		}
	})
}

// TestRunDaemonWindowsValidation492bd42e57 verifies RunDaemon rejects non-plain arguments on Windows (Pi 492bd42e57).
func TestRunDaemonWindowsValidation492bd42e57(t *testing.T) {
	_, err := RunDaemon(
		context.Background(),
		SshConnectOptions{SshTarget: SshTarget{Host: "example"}},
		RemotePlatform{Platform: "windows", Shell: "cmd"},
		`C:\pi-env.exe`,
		[]string{"install", "bad arg with space"},
		RunDaemonOptions{},
	)
	var sshErr *SshError
	if !errors.As(err, &sshErr) || !strings.Contains(sshErr.Error(), "Arguments must be plain words on Windows") {
		t.Fatalf("err = %v, want SshError about Windows plain words", err)
	}
}
