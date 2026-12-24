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
	rec := get(
		t,
		newAppServer(&fakeDocker{
			containers: map[string]container.InspectResponse{"abc123": inspect},
			logs:       []byte("2026-11-03T10:00:00Z <b>hello</b>\n2026-11-03T10:00:01Z bye\n"),
		}),
		"/c/app?tail=20",
	)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "text/html; charset=utf-8", rec.Header().Get("Content-Type"))
	body := rec.Body.String()
	assert.Contains(t, body, `<span class="ts">2026-11-03T10:00:00Z</span> &lt;b&gt;hello&lt;/b&gt;</div>`)
	assert.Contains(t, body, `<span class="ts">2026-11-03T10:00:01Z</span> bye</div>`)
	assert.Contains(t, body, `value="20"`)
	assert.NotContains(t, body, "<script>")
	assert.Contains(t, body, `<p id="truncated" hidden>`)
}

func TestLogsPage_saysWhenTruncated(t *testing.T) {
	rec := get(
		t,
		newAppServer(&fakeDocker{
			containers: map[string]container.InspectResponse{"abc123": inspectResponse(true)},
			entries:    []string{"2026-11-03T10:00:00Z first", "2026-11-03T10:00:01Z second"},
		}),
		"/c/app?tail=1",
	)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `<p id="truncated">`)
	assert.NotContains(t, rec.Body.String(), "first")
	assert.Contains(t, rec.Body.String(), "second")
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

func TestLinkify(t *testing.T) {
	link := func(url string) string {
		return `<a href="` + url + `" rel="noreferrer">` + url + `</a>`
	}
	tests := []struct {
		name    string
		message string
		want    string
	}{
		{
			name:    "no urls",
			message: `a <b> & c`,
			want:    `a &lt;b&gt; &amp; c`,
		},
		{
			name:    "quoted in a logfmt value",
			message: `msg="go to: https://login.example.com/a/xyz" component=ts`,
			want:    `msg=&#34;go to: ` + link("https://login.example.com/a/xyz") + `&#34; component=ts`,
		},
		{
			name:    "escaped quote in json",
			message: `{"msg":"see \"https://example.com/x?a=1&b=2\""}`,
			want:    `{&#34;msg&#34;:&#34;see \&#34;` + link("https://example.com/x?a=1&amp;b=2") + `\&#34;&#34;}`,
		},
		{
			name:    "trailing punctuation",
			message: `see http://example.com/a. or (https://example.com/b), ok`,
			want:    `see ` + link("http://example.com/a") + `. or (` + link("https://example.com/b") + `), ok`,
		},
		{
			name:    "other schemes",
			message: `javascript:alert(1) ftp://example.com`,
			want:    `javascript:alert(1) ftp://example.com`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, string(linkify(tt.message)))
		})
	}
}
