package web

import (
	"context"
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

	"github.com/containerd/errdefs"
	"github.com/csmith/containuum/v2"
	"github.com/docker/docker/api/types/container"
	timetypes "github.com/docker/docker/api/types/time"
	"github.com/docker/docker/pkg/stdcopy"
)

const defaultTail = "500"

type DockerClient interface {
	ContainerInspect(ctx context.Context, containerID string) (container.InspectResponse, error)
	ContainerLogs(ctx context.Context, containerID string, options container.LogsOptions) (io.ReadCloser, error)
}

type Server struct {
	docker DockerClient

	mutex      sync.RWMutex
	containers []containuum.Container
}

func NewServer(docker DockerClient) *Server {
	return &Server{docker: docker}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/containers", s.handleContainers)
	mux.HandleFunc("GET /api/containers/{container}/logs", s.handleLogs)
	mux.HandleFunc("GET /{$}", s.handleContainersPage)
	mux.HandleFunc("GET /c/{container}", s.handleLogsPage)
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

	logs, err := s.openLogs(r.Context(), r.PathValue("container"), options)
	if err != nil {
		writeDockerError(w, err)
		return
	}
	defer func() { _ = logs.Close() }()

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	var out io.Writer = w
	if options.Follow {
		out = &flushWriter{w: w, rc: http.NewResponseController(w)}
	}

	if err := logs.copyTo(out); err != nil && r.Context().Err() == nil {
		slog.Debug("Failed to copy logs", "container", logs.id, "error", err)
	}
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

type containerLogs struct {
	io.ReadCloser
	id   string
	name string
	tty  bool
}

func (s *Server) openLogs(ctx context.Context, ref string, options container.LogsOptions) (*containerLogs, error) {
	inspect, err := s.docker.ContainerInspect(ctx, ref)
	if err != nil {
		return nil, err
	}

	logs, err := s.docker.ContainerLogs(ctx, inspect.ID, options)
	if err != nil {
		return nil, err
	}

	return &containerLogs{
		ReadCloser: logs,
		id:         inspect.ID,
		name:       strings.TrimPrefix(inspect.Name, "/"),
		tty:        inspect.Config != nil && inspect.Config.Tty,
	}, nil
}

func (l *containerLogs) copyTo(w io.Writer) error {
	// Containers with a TTY have a single raw stream; others multiplex stdout
	// and stderr, which we interleave into one output.
	var err error
	if l.tty {
		_, err = io.Copy(w, l)
	} else {
		_, err = stdcopy.StdCopy(w, w, l)
	}
	return err
}

func logsOptions(r *http.Request) (container.LogsOptions, error) {
	query := r.URL.Query()

	tail := query.Get("tail")
	if tail == "" {
		tail = defaultTail
	} else if tail != "all" {
		if n, err := strconv.Atoi(tail); err != nil || n < 0 {
			return container.LogsOptions{}, errors.New(`tail must be a non-negative number or "all"`)
		}
	}

	follow := false
	if v := query.Get("follow"); v != "" {
		var err error
		if follow, err = strconv.ParseBool(v); err != nil {
			return container.LogsOptions{}, errors.New("follow must be a boolean")
		}
	}

	for _, param := range []string{"since", "until"} {
		if v := query.Get(param); v != "" {
			if _, err := timetypes.GetTimestamp(v, time.Now()); err != nil {
				return container.LogsOptions{}, errors.New(param + " must be an RFC3339 time or a duration such as 15m")
			}
		}
	}

	return container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Timestamps: true,
		Follow:     follow,
		Tail:       tail,
		Since:      query.Get("since"),
		Until:      query.Get("until"),
	}, nil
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
