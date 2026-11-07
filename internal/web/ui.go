package web

import (
	"bytes"
	"embed"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"chameth.com/dlogd/internal/logs"
	"github.com/moby/moby/client"
)

//go:embed templates/*.html
var templateFiles embed.FS

var templates = template.Must(template.ParseFS(templateFiles, "templates/*.html"))

func (s *Server) handleContainersPage(w http.ResponseWriter, r *http.Request) {
	renderPage(
		w,
		"containers.html",
		map[string]any{
			"Name":       r.URL.Query().Get("name"),
			"Image":      r.URL.Query().Get("image"),
			"Containers": s.filterContainers(r),
		},
	)
}

type logLine struct {
	Timestamp string
	Message   string
}

func (s *Server) handleLogsPage(w http.ResponseWriter, r *http.Request) {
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

	data := map[string]any{
		"Tail":   r.URL.Query().Get("tail"),
		"Since":  r.URL.Query().Get("since"),
		"Follow": options.Follow,
	}

	// When following, the page's script streams everything (including the
	// initial tail) from the API, so nothing is rendered here.
	if options.Follow {
		inspect, err := s.docker.ContainerInspect(r.Context(), id, client.ContainerInspectOptions{})
		if err != nil {
			writeDockerError(w, err)
			return
		}
		data["Name"] = strings.TrimPrefix(inspect.Container.Name, "/")
		data["StreamURL"] = "/api/containers/" + url.PathEscape(inspect.Container.ID) + "/logs?" + r.URL.Query().Encode()
		renderPage(w, "logs.html", data)
		return
	}

	stream, err := logs.Open(r.Context(), s.docker, id, options)
	if err != nil {
		writeDockerError(w, err)
		return
	}
	defer func() { _ = stream.Close() }()

	var buf bytes.Buffer
	if err := stream.CopyTo(&buf); err != nil {
		slog.Error("Failed to read logs", "container", stream.ID, "error", err)
		http.Error(w, "failed to read logs", http.StatusBadGateway)
		return
	}

	var lines []logLine
	for line := range strings.Lines(buf.String()) {
		timestamp, message, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		lines = append(lines, logLine{Timestamp: timestamp, Message: message})
	}

	data["Name"] = stream.Name
	data["Lines"] = lines
	renderPage(w, "logs.html", data)
}

func renderPage(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := templates.ExecuteTemplate(&buf, name, data); err != nil {
		slog.Error("Failed to render page", "template", name, "error", err)
		http.Error(w, "failed to render page", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}
