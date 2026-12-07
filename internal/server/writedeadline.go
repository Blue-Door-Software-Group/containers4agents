package server

import (
	"net/http"
	"sync"
	"time"
)

// timeResponseOnly makes the write timeout cover sending a response, not the
// work before it. http.Server starts WriteTimeout when the request arrives,
// so a command or an image pull that took longer finished, but its result
// could no longer be sent: the caller got an EOF. The work has limits of its
// own (the profile's exec timeout, the caller's context).
func timeResponseOnly(next http.Handler, timeout time.Duration) http.Handler {
	if timeout <= 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		if err := rc.SetWriteDeadline(time.Time{}); err != nil {
			next.ServeHTTP(w, r) // not a real connection (a test recorder)
			return
		}
		dw := &deadlineWriter{ResponseWriter: w, start: func() { _ = rc.SetWriteDeadline(time.Now().Add(timeout)) }}
		next.ServeHTTP(dw, r)
		dw.once.Do(dw.start) // nothing written: net/http still sends the headers
	})
}

// deadlineWriter starts the write deadline at the first write.
type deadlineWriter struct {
	http.ResponseWriter
	once  sync.Once
	start func()
}

func (w *deadlineWriter) WriteHeader(code int) {
	w.once.Do(w.start)
	w.ResponseWriter.WriteHeader(code)
}

func (w *deadlineWriter) Write(b []byte) (int, error) {
	w.once.Do(w.start)
	return w.ResponseWriter.Write(b)
}

func (w *deadlineWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
