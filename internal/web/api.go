package web

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"chameth.com/dlogd/internal/logs"
	"github.com/containerd/errdefs"
	"github.com/csmith/containuum/v3"
	"github.com/moby/moby/client"
)

const defaultTail = "500"

// truncatedHeader is set to "true" on logs that have lines left out. The logs
// page's script uses it too.
const truncatedHeader = "X-Logs-Truncated"

type Server struct {
	docker logs.Client

	mutex      sync.RWMutex
	containers []containuum.Container
}

func NewServer(docker logs.Client) *Server {
	return &Server{docker: docker}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/containers", s.handleContainers)
	mux.HandleFunc("GET /api/containers/{container}/logs", s.handleLogs)
	mux.HandleFunc("GET /{$}", s.handleContainersPage)
	mux.HandleFunc("GET /c/{container}", s.handleLogsPage)
	// The logs page streams from here when following. It is the API's handler
	// outside /api/, so a browser can reach it with a login rather than a token.
	mux.HandleFunc("GET /c/{container}/logs", s.handleLogs)
	mux.Handle("GET /static/", http.FileServerFS(staticFiles))
	return mux
}

// UpdateContainers replaces the known set of containers. It is intended to be
// used as a containuum callback.
func (s *Server) UpdateContainers(containers []containuum.Container) {
	sorted := slices.Clone(containers)
	slices.SortFunc(
		sorted,
		func(a, b containuum.Container) int {
			return strings.Compare(a.Name, b.Name)
		},
	)

	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.containers = sorted
}

func (s *Server) handleContainers(w http.ResponseWriter, r *http.Request) {
	type containerJSON struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Image string `json:"image"`
		State string `json:"state"`
	}

	containers := s.filterContainers(r)
	res := make([]containerJSON, 0, len(containers))
	for _, c := range containers {
		res = append(res, containerJSON{ID: c.ID, Name: c.Name, Image: c.Image, State: c.State})
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(res); err != nil {
		slog.Debug("Failed to write container list", "error", err)
	}
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	options, err := logsOptions(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	id, ok := s.resolveContainer(r.PathValue("container"))
	if !ok {
		http.Error(w, "container not found", http.StatusNotFound)
		return
	}

	stream, err := logs.OpenTail(r.Context(), s.docker, id, options)
	if err != nil {
		writeDockerError(w, err)
		return
	}
	defer func() { _ = stream.Close() }()

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if stream.Truncated {
		w.Header().Set(truncatedHeader, "true")
	}

	var out io.Writer = w
	if options.Follow {
		out = &flushWriter{w: w, rc: http.NewResponseController(w)}
	}

	if err := stream.CopyTo(out); err != nil && r.Context().Err() == nil {
		slog.Debug("Failed to copy logs", "container", stream.ID, "error", err)
	}
}

// resolveContainer finds the ID of a known container from a reference given by
// a client. Like Docker, it accepts a full ID, a name, or an unambiguous ID
// prefix. Only known IDs are passed on to Docker, as the client doesn't
// validate references and would let them address other API paths.
func (s *Server) resolveContainer(ref string) (string, bool) {
	if ref == "" {
		return "", false
	}

	s.mutex.RLock()
	defer s.mutex.RUnlock()

	for _, c := range s.containers {
		if c.ID == ref {
			return c.ID, true
		}
	}
	for _, c := range s.containers {
		if c.Name == ref {
			return c.ID, true
		}
	}

	var match string
	for _, c := range s.containers {
		if strings.HasPrefix(c.ID, ref) {
			if match != "" {
				return "", false
			}
			match = c.ID
		}
	}
	return match, match != ""
}

func (s *Server) filterContainers(r *http.Request) []containuum.Container {
	name := strings.ToLower(r.URL.Query().Get("name"))
	image := strings.ToLower(r.URL.Query().Get("image"))

	var res []containuum.Container
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	for _, c := range s.containers {
		if strings.Contains(strings.ToLower(c.Name), name) && strings.Contains(strings.ToLower(c.Image), image) {
			res = append(res, c)
		}
	}
	return res
}

func logsOptions(r *http.Request) (client.ContainerLogsOptions, error) {
	query := r.URL.Query()

	tail := query.Get("tail")
	if tail == "" {
		tail = defaultTail
	} else if tail != "all" {
		if n, err := strconv.ParseInt(tail, 10, 32); err != nil || n < 0 {
			return client.ContainerLogsOptions{}, errors.New(`tail must be a non-negative number or "all"`)
		}
	}

	follow := false
	if v := query.Get("follow"); v != "" {
		var err error
		if follow, err = strconv.ParseBool(v); err != nil {
			return client.ContainerLogsOptions{}, errors.New("follow must be a boolean")
		}
	}

	for _, param := range []string{"since", "until"} {
		if v := query.Get(param); v != "" {
			if !validTime(v) {
				return client.ContainerLogsOptions{}, errors.New(
					param + " must be an RFC3339 time or a duration such as 15m",
				)
			}
		}
	}

	return client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Timestamps: true,
		Follow:     follow,
		Tail:       tail,
		Since:      query.Get("since"),
		Until:      query.Get("until"),
	}, nil
}

func validTime(value string) bool {
	if _, err := time.ParseDuration(value); err == nil {
		return true
	}
	_, err := time.Parse(time.RFC3339, value)
	return err == nil
}

func writeDockerError(w http.ResponseWriter, err error) {
	switch {
	case errdefs.IsNotFound(err):
		http.Error(w, "container not found", http.StatusNotFound)
	case errdefs.IsInvalidArgument(err):
		http.Error(w, err.Error(), http.StatusBadRequest)
	default:
		slog.Error("Docker request failed", "error", err)
		http.Error(w, "docker request failed", http.StatusBadGateway)
	}
}

type flushWriter struct {
	w  io.Writer
	rc *http.ResponseController
}

func (f *flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if err == nil {
		_ = f.rc.Flush()
	}
	return n, err
}
