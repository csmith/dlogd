package web

import (
	"errors"
	"net/http"
	"testing"

	"github.com/csmith/containuum/v3"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestContainersPage_filters(t *testing.T) {
	s := NewServer(&fakeDocker{})
	s.UpdateContainers(
		[]containuum.Container{
			{ID: "1", Name: "web-app", Image: "example/app:1", State: "running"},
			{ID: "2", Name: "db", Image: "postgres:17", State: "exited"},
		},
	)

	rec := get(t, s, "/?image=postgres")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "text/html; charset=utf-8", rec.Header().Get("Content-Type"))
	assert.Contains(t, rec.Body.String(), `<a href="/c/db">db</a>`)
	assert.NotContains(t, rec.Body.String(), "web-app")
	assert.Contains(t, rec.Body.String(), `value="postgres"`)
}

func TestLogsPage_rendersEscapedLines(t *testing.T) {
	inspect := inspectResponse(true)
	inspect.Name = "/app"
	docker := &fakeDocker{
		containers: map[string]container.InspectResponse{"abc123": inspect},
		logs:       []byte("2026-11-03T10:00:00Z <b>hello</b>\n2026-11-03T10:00:01Z bye\n"),
	}

	rec := get(t, newAppServer(docker), "/c/app?tail=20")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "text/html; charset=utf-8", rec.Header().Get("Content-Type"))
	body := rec.Body.String()
	assert.Contains(t, body, `<span class="ts">2026-11-03T10:00:00Z</span> &lt;b&gt;hello&lt;/b&gt;</div>`)
	assert.Contains(t, body, `<span class="ts">2026-11-03T10:00:01Z</span> bye</div>`)
	assert.Contains(t, body, `value="20"`)
	assert.NotContains(t, body, "<script>")
	assert.Equal(t, "20", docker.logsOptions.Tail)
}

func TestLogsPage_keepsLinesReadBeforeAnError(t *testing.T) {
	rec := get(
		t,
		newAppServer(
			&fakeDocker{
				containers: map[string]container.InspectResponse{"abc123": inspectResponse(true)},
				logs:       []byte("2026-11-03T10:00:00Z hello\n2026-11-03T10:00:01Z partial"),
				logsErr:    errors.New("connection reset"),
			},
		),
		"/c/app",
	)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `<span class="ts">2026-11-03T10:00:00Z</span> hello</div>`)
	assert.Contains(t, rec.Body.String(), `<span class="ts">2026-11-03T10:00:01Z</span> partial</div>`)
	assert.Contains(t, rec.Body.String(), "</html>")
}

func TestLogsPage_followStreamsFromLogsRoute(t *testing.T) {
	docker := &fakeDocker{
		containers: map[string]container.InspectResponse{"abc123": inspectResponse(false)},
	}

	rec := get(t, newAppServer(docker), "/c/app?since=15m&follow=1")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `data-src="/c/abc123/logs?follow=1&amp;since=15m"`)
	assert.Contains(t, rec.Body.String(), "<script>")
	assert.Empty(t, docker.logsID)
}

func TestLogsPage_errors(t *testing.T) {
	docker := &fakeDocker{
		containers: map[string]container.InspectResponse{"abc123": inspectResponse(true)},
	}

	assert.Equal(t, http.StatusBadRequest, get(t, newAppServer(docker), "/c/app?tail=lots").Code)
	assert.Equal(t, http.StatusNotFound, get(t, newAppServer(docker), "/c/missing").Code)
	assert.Equal(t, http.StatusNotFound, get(t, newAppServer(docker), "/c/missing?follow=1").Code)
}

func TestAPI_unknownRouteIsNotHTML(t *testing.T) {
	rec := get(t, NewServer(&fakeDocker{}), "/api/nope")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.NotContains(t, rec.Header().Get("Content-Type"), "html")
}

func TestStatic_servesIcons(t *testing.T) {
	s := NewServer(&fakeDocker{})

	svg := get(t, s, "/static/icon.svg")
	require.Equal(t, http.StatusOK, svg.Code)
	assert.Equal(t, "image/svg+xml", svg.Header().Get("Content-Type"))

	png := get(t, s, "/static/icon.png")
	require.Equal(t, http.StatusOK, png.Code)
	assert.Equal(t, "image/png", png.Header().Get("Content-Type"))
}

func TestLogsStream_servesPlainText(t *testing.T) {
	docker := &fakeDocker{
		containers: map[string]container.InspectResponse{"abc123": inspectResponse(false)},
		logs:       frame(stdcopy.Stdout, "2026-11-03T10:00:00Z out\n"),
	}

	rec := get(t, newAppServer(docker), "/c/app/logs?tail=all")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "text/plain; charset=utf-8", rec.Header().Get("Content-Type"))
	assert.Equal(t, "2026-11-03T10:00:00Z out\n", rec.Body.String())
	assert.Equal(t, "abc123", docker.logsID)
}
