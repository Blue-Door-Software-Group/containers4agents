package server

import (
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Blue-Door-Software-Group/containers4agents/internal/config"
)

func serve(t *testing.T, writeTimeout time.Duration, h http.HandlerFunc) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := New(config.Config{WriteTimeout: writeTimeout, ReadTimeout: time.Second}, slog.Default(), h)
	go func() { _ = s.httpServer.Serve(ln) }()
	t.Cleanup(func() { _ = s.httpServer.Close() })
	return "http://" + ln.Addr().String()
}

// A command that runs longer than the write timeout still gets its result back.
func TestWorkLongerThanTheWriteTimeoutStillAnswers(t *testing.T) {
	url := serve(t, 100*time.Millisecond, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(400 * time.Millisecond)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	// Twice, so a reused connection is covered too.
	for range 2 {
		resp, err := http.Post(url, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || string(body) != `{"status":"ok"}` {
			t.Fatalf("body %q, %v", body, err)
		}
	}
}

// A caller that stops reading is still cut off.
func TestSendingTheResponseIsStillBounded(t *testing.T) {
	done := make(chan error, 1)
	url := serve(t, 200*time.Millisecond, func(w http.ResponseWriter, _ *http.Request) {
		chunk := make([]byte, 1<<20)
		for range 256 {
			if _, err := w.Write(chunk); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	})
	conn, err := net.Dial("tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("wrote 256 MB to a caller that reads nothing")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the write never timed out")
	}
}
