package control

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Server exposes the control API.
type Server struct {
	ctl  *Control
	info func() map[string]any
	mux  *http.ServeMux
}

// NewServer wires the endpoints. info is merged into /status so the caller can
// add run identity and counters without this package knowing about them.
func NewServer(ctl *Control, info func() map[string]any) *Server {
	s := &Server{ctl: ctl, info: info, mux: http.NewServeMux()}

	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "ok")
	})
	s.mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		snap := ctl.Snapshot()
		out := map[string]any{
			"paused":          snap.Paused,
			"ticks":           snap.Ticks,
			"story_seconds":   snap.Story.Seconds(),
			"story":           snap.Story.Truncate(time.Second).String(),
			"phase":           snap.Phase,
			"elapsed_seconds": snap.Elapsed.Seconds(),
		}
		if s.info != nil {
			for k, v := range s.info() {
				out[k] = v
			}
		}
		writeJSON(w, out)
	})
	s.mux.HandleFunc("POST /control/pause", func(w http.ResponseWriter, _ *http.Request) {
		ctl.Pause()
		writeJSON(w, map[string]any{"paused": true})
	})
	s.mux.HandleFunc("POST /control/resume", func(w http.ResponseWriter, _ *http.Request) {
		ctl.Resume()
		writeJSON(w, map[string]any{"paused": false})
	})
	return s
}

// Handler returns the mux, for embedding in another server.
func (s *Server) Handler() http.Handler { return s.mux }

// Serve runs the API until the process ends.
func (s *Server) Serve(addr string, out io.Writer) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	fmt.Fprintf(out, "  control API on http://%s (GET /status, POST /control/pause, POST /control/resume)\n", addr)
	return srv.ListenAndServe()
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
