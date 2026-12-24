package web

import (
	"bufio"
	"embed"
	"errors"
	"html"
	"html/template"
	"io"
	"iter"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"chameth.com/dlogd/internal/logs"
	"github.com/moby/moby/client"
)

//go:embed templates/*.html
var templateFiles embed.FS

var templates = template.Must(
	template.New("").Funcs(template.FuncMap{"linkify": linkify}).ParseFS(templateFiles, "templates/*.html"),
)

// urlPattern matches http(s) URLs up to whitespace or a character that's more
// likely to be quoting the URL than part of it. It must match the pattern used
// by the logs page's script.
var urlPattern = regexp.MustCompile(`https?://[^\s"'<>\\` + "`" + `]+`)

// linkify escapes the message and turns any URLs in it into links. Trailing
// punctuation is left out of the link, as it usually ends a sentence.
func linkify(message string) template.HTML {
	var b strings.Builder
	last := 0
	for _, match := range urlPattern.FindAllStringIndex(message, -1) {
		start, end := match[0], match[1]
		end = start + len(strings.TrimRight(message[start:end], ".,;:!?)]}"))
		b.WriteString(html.EscapeString(message[last:start]))
		link := html.EscapeString(message[start:end])
		b.WriteString(`<a href="` + link + `" rel="noreferrer">` + link + `</a>`)
		last = end
	}
	b.WriteString(html.EscapeString(message[last:]))
	return template.HTML(b.String())
}

// Paths in the embedded FS keep their "static/" prefix, so it can be served
// from the root and requests for /static/... map straight onto it.
//
//go:embed static
var staticFiles embed.FS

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
		data["StreamURL"] = "/c/" + url.PathEscape(inspect.Container.ID) + "/logs?" + r.URL.Query().Encode()
		renderPage(w, "logs.html", data)
		return
	}

	stream, err := logs.OpenTail(r.Context(), s.docker, id, options)
	if err != nil {
		writeDockerError(w, err)
		return
	}
	defer func() { _ = stream.Close() }()

	data["Name"] = stream.Name
	data["Truncated"] = stream.Truncated
	data["Lines"] = streamLines(stream)
	renderPage(w, "logs.html", data)
}

// streamLines yields lines from the stream as they're read, so the page can be
// rendered without holding all the logs in memory.
func streamLines(stream *logs.Stream) iter.Seq[logLine] {
	return func(yield func(logLine) bool) {
		pr, pw := io.Pipe()
		defer func() { _ = pr.Close() }()
		go func() { _ = pw.CloseWithError(stream.CopyTo(pw)) }()

		reader := bufio.NewReader(pr)
		for {
			line, err := reader.ReadString('\n')
			if line != "" {
				timestamp, message, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
				if !yield(logLine{Timestamp: timestamp, Message: message}) {
					return
				}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					slog.Error("Failed to read logs", "container", stream.ID, "error", err)
				}
				return
			}
		}
	}
}

// renderPage writes the template straight to the response, as the logs page can
// be very large. An error part way through can only be logged.
func renderPage(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := templates.ExecuteTemplate(w, name, data); err != nil {
		slog.Error("Failed to render page", "template", name, "error", err)
	}
}
