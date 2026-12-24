package web

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/csmith/containuum/v3"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeDocker struct {
	containers map[string]container.InspectResponse
	logs       []byte
	logsErr    error
	// entries are timestamped lines served like Docker's json-file driver, with
	// the tail taken before the time window is applied.
	entries []string

	inspected   []string
	logsID      string
	logsOptions client.ContainerLogsOptions
}

func (f *fakeDocker) ContainerInspect(
	_ context.Context,
	id string,
	_ client.ContainerInspectOptions,
) (client.ContainerInspectResult, error) {
	f.inspected = append(f.inspected, id)
	c, ok := f.containers[id]
	if !ok {
		return client.ContainerInspectResult{}, cerrdefs.ErrNotFound
	}
	return client.ContainerInspectResult{Container: c}, nil
}

func (f *fakeDocker) ContainerLogs(
	_ context.Context,
	id string,
	options client.ContainerLogsOptions,
) (client.ContainerLogsResult, error) {
	f.logsID = id
	f.logsOptions = options
	content := f.logs
	if f.entries != nil {
		content = f.selectEntries(options)
	}
	var reader io.Reader = bytes.NewReader(content)
	if f.logsErr != nil {
		reader = io.MultiReader(reader, iotest.ErrReader(f.logsErr))
	}
	return io.NopCloser(reader), nil
}

func (f *fakeDocker) selectEntries(options client.ContainerLogsOptions) []byte {
	entries := f.entries
	if n, err := strconv.Atoi(options.Tail); err == nil {
		entries = entries[max(0, len(entries)-n):]
	}
	var res []byte
	for _, entry := range entries {
		timestamp, _, _ := strings.Cut(entry, " ")
		if (options.Since == "" || timestamp >= options.Since) && (options.Until == "" || timestamp <= options.Until) {
			res = append(res, entry+"\n"...)
		}
	}
	return res
}

func inspectResponse(tty bool) container.InspectResponse {
	return container.InspectResponse{
		ID:     "abc123",
		Config: &container.Config{Tty: tty},
	}
}

// newAppServer returns a server that knows about a single container named "app"
// with the ID "abc123".
func newAppServer(docker *fakeDocker) *Server {
	s := NewServer(docker)
	s.UpdateContainers([]containuum.Container{
		{ID: "abc123", Name: "app"},
	})
	return s
}

func frame(stream stdcopy.StdType, payload string) []byte {
	res := make([]byte, 8, 8+len(payload))
	res[0] = byte(stream)
	binary.BigEndian.PutUint32(res[4:], uint32(len(payload)))
	return append(res, payload...)
}

func get(t *testing.T, s *Server, url string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, url, nil))
	return rec
}

func TestContainers_filtersAndSorts(t *testing.T) {
	s := NewServer(&fakeDocker{})
	s.UpdateContainers(
		[]containuum.Container{
			{ID: "3", Name: "web-proxy", Image: "nginx:latest", State: "running"},
			{ID: "1", Name: "Web-app", Image: "example/app:1", State: "exited"},
			{ID: "2", Name: "db", Image: "postgres:17", State: "running"},
		},
	)

	type result struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Image string `json:"image"`
		State string `json:"state"`
	}

	tests := []struct {
		query string
		want  []string
	}{
		{
			"",
			[]string{"1", "2", "3"},
		},
		{
			"?name=web",
			[]string{"1", "3"},
		},
		{
			"?image=NGINX",
			[]string{"3"},
		},
		{
			"?name=web&image=app",
			[]string{"1"},
		},
		{
			"?name=nothing",
			[]string{},
		},
	}
	for _, tt := range tests {
		t.Run(
			tt.query,
			func(t *testing.T) {
				rec := get(t, s, "/api/containers"+tt.query)
				require.Equal(t, http.StatusOK, rec.Code)
				assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))

				var results []result
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &results))
				ids := make([]string, 0, len(results))
				for _, r := range results {
					ids = append(ids, r.ID)
				}
				assert.Equal(t, tt.want, ids)
			},
		)
	}
}

func TestContainers_emptyBeforeUpdate(t *testing.T) {
	rec := get(t, NewServer(&fakeDocker{}), "/api/containers")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, "[]", rec.Body.String())
}

func TestLogs_interleavesMultiplexedStreams(t *testing.T) {
	docker := &fakeDocker{
		containers: map[string]container.InspectResponse{"abc123": inspectResponse(false)},
		logs: slices.Concat(
			frame(stdcopy.Stdout, "2026-11-03T10:00:00Z out\n"),
			frame(stdcopy.Stderr, "2026-11-03T10:00:01Z err\n"),
		),
	}

	rec := get(t, newAppServer(docker), "/api/containers/app/logs")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "text/plain; charset=utf-8", rec.Header().Get("Content-Type"))
	assert.Equal(t, "2026-11-03T10:00:00Z out\n2026-11-03T10:00:01Z err\n", rec.Body.String())
	assert.Equal(t, "abc123", docker.logsID)
}

func TestLogs_copiesTTYStreamRaw(t *testing.T) {
	rec := get(
		t,
		newAppServer(
			&fakeDocker{
				containers: map[string]container.InspectResponse{"abc123": inspectResponse(true)},
				logs:       []byte("2026-11-03T10:00:00Z hello\n"),
			},
		),
		"/api/containers/app/logs",
	)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "2026-11-03T10:00:00Z hello\n", rec.Body.String())
}

func TestLogs_options(t *testing.T) {
	tests := []struct {
		name  string
		query string
		want  client.ContainerLogsOptions
	}{
		{
			name: "defaults",
			want: client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Timestamps: true, Tail: "501"},
		},
		{
			name:  "all parameters",
			query: "?tail=all&follow=1&since=15m&until=2026-11-03T10:00:00Z",
			want: client.ContainerLogsOptions{
				ShowStdout: true,
				ShowStderr: true,
				Timestamps: true,
				Follow:     true,
				Tail:       "all",
				Since:      "15m",
				Until:      "2026-11-03T10:00:00Z",
			},
		},
		{
			name:  "numeric tail",
			query: "?tail=20",
			want:  client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Timestamps: true, Tail: "21"},
		},
	}
	for _, tt := range tests {
		t.Run(
			tt.name,
			func(t *testing.T) {
				docker := &fakeDocker{
					containers: map[string]container.InspectResponse{"abc123": inspectResponse(true)},
				}
				rec := get(t, newAppServer(docker), "/api/containers/app/logs"+tt.query)
				require.Equal(t, http.StatusOK, rec.Code)
				assert.Equal(t, tt.want, docker.logsOptions)
			},
		)
	}
}

func TestLogs_tailsWithinWindow(t *testing.T) {
	entries := []string{
		"2026-11-03T10:00:00Z a",
		"2026-11-03T10:00:01Z b",
		"2026-11-03T10:00:02Z c",
		"2026-11-03T10:00:03Z d",
		"2026-11-03T10:00:04Z e",
	}
	tests := []struct {
		name      string
		query     string
		want      []string
		truncated bool
	}{
		{"fewer than tail", "?tail=6", entries, false},
		{"exactly tail", "?tail=5", entries, false},
		{"more than tail", "?tail=2", entries[3:], true},
		{"no lines", "?tail=0", nil, true},
		{"since", "?tail=3&since=2026-11-03T10:00:02Z", entries[2:], false},
		{"since, more than tail", "?tail=2&since=2026-11-03T10:00:02Z", entries[3:], true},
		{"until", "?tail=2&until=2026-11-03T10:00:01Z", entries[:2], false},
		{"until, more than tail", "?tail=1&until=2026-11-03T10:00:01Z", entries[1:2], true},
		{"until, default tail", "?until=2026-11-03T10:00:01Z", entries[:2], false},
		{"until in the future", "?tail=2&until=9999-01-01T00:00:00Z", entries[3:], true},
		{"until, all", "?tail=all&until=2026-11-03T10:00:01Z", entries[:2], false},
		{"follow", "?tail=2&follow=1", entries[3:], true},
		{"follow, exactly tail", "?tail=5&follow=1", entries, false},
		{"follow, until", "?tail=1&follow=1&until=2026-11-03T10:00:01Z", entries[1:2], true},
	}
	for _, tt := range tests {
		t.Run(
			tt.name,
			func(t *testing.T) {
				rec := get(
					t,
					newAppServer(&fakeDocker{
						containers: map[string]container.InspectResponse{"abc123": inspectResponse(true)},
						entries:    entries,
					}),
					"/api/containers/app/logs"+tt.query,
				)
				require.Equal(t, http.StatusOK, rec.Code)

				var want strings.Builder
				for _, line := range tt.want {
					want.WriteString(line + "\n")
				}
				assert.Equal(t, want.String(), rec.Body.String())
				assert.Equal(t, tt.truncated, rec.Header().Get("X-Logs-Truncated") == "true")
			},
		)
	}
}

func TestLogs_boundsBufferedBytes(t *testing.T) {
	long := "2026-11-03T10:00:01Z " + strings.Repeat("x", 9<<20)
	rec := get(
		t,
		newAppServer(&fakeDocker{
			containers: map[string]container.InspectResponse{"abc123": inspectResponse(true)},
			entries:    []string{"2026-11-03T10:00:00Z a", long, long, "2026-11-03T10:00:02Z b"},
		}),
		"/api/containers/app/logs",
	)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, long+"\n2026-11-03T10:00:02Z b\n", rec.Body.String())
	assert.Equal(t, "true", rec.Header().Get("X-Logs-Truncated"))
}

func TestLogs_leavesOutLineTooLongToBuffer(t *testing.T) {
	rec := get(
		t,
		newAppServer(&fakeDocker{
			containers: map[string]container.InspectResponse{"abc123": inspectResponse(true)},
			entries:    []string{"2026-11-03T10:00:01Z " + strings.Repeat("x", 17<<20), "2026-11-03T10:00:02Z b"},
		}),
		"/api/containers/app/logs",
	)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "2026-11-03T10:00:02Z b\n", rec.Body.String())
	assert.Equal(t, "true", rec.Header().Get("X-Logs-Truncated"))
}

func TestLogs_rejectsInvalidParameters(t *testing.T) {
	for _, query := range []string{"?tail=lots", "?tail=-1", "?follow=maybe", "?since=yesterday", "?until=soon"} {
		t.Run(
			query,
			func(t *testing.T) {
				docker := &fakeDocker{
					containers: map[string]container.InspectResponse{"abc123": inspectResponse(true)},
				}
				rec := get(t, newAppServer(docker), "/api/containers/app/logs"+query)
				assert.Equal(t, http.StatusBadRequest, rec.Code)
				assert.Empty(t, docker.logsID)
			},
		)
	}
}

func TestLogs_unknownContainer(t *testing.T) {
	rec := get(t, NewServer(&fakeDocker{}), "/api/containers/missing/logs")
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestLogs_resolvesContainerReferences(t *testing.T) {
	for _, ref := range []string{"abc123", "app", "abc"} {
		t.Run(
			ref,
			func(t *testing.T) {
				docker := &fakeDocker{
					containers: map[string]container.InspectResponse{"abc123": inspectResponse(true)},
				}
				rec := get(t, newAppServer(docker), "/api/containers/"+ref+"/logs")
				require.Equal(t, http.StatusOK, rec.Code)
				assert.Equal(t, "abc123", docker.logsID)
			},
		)
	}
}

func TestLogs_rejectsAmbiguousIDPrefix(t *testing.T) {
	docker := &fakeDocker{
		containers: map[string]container.InspectResponse{"abc123": inspectResponse(true)},
	}
	s := NewServer(docker)
	s.UpdateContainers([]containuum.Container{
		{ID: "abc123", Name: "app"},
		{ID: "abc456", Name: "db"},
	})

	assert.Equal(t, http.StatusNotFound, get(t, s, "/api/containers/abc/logs").Code)
	assert.Empty(t, docker.logsID)
}

func TestLogs_unknownReferencesNeverReachDocker(t *testing.T) {
	for _, path := range []string{
		"/api/containers/..%2Fimages%2Fnginx:latest/logs",
		"/api/containers/..%2Fdistribution%2Fevil.example.com%2Ffoo/logs",
		"/api/containers/json%2F../logs",
		"/c/..%2Fimages%2Fnginx:latest",
		"/c/..%2Fimages%2Fnginx:latest?follow=1",
	} {
		t.Run(
			path,
			func(t *testing.T) {
				docker := &fakeDocker{}
				rec := get(t, newAppServer(docker), path)
				assert.Equal(t, http.StatusNotFound, rec.Code)
				assert.Empty(t, docker.inspected)
			},
		)
	}
}

func TestMetrics_notServed(t *testing.T) {
	rec := get(t, NewServer(&fakeDocker{}), "/metrics")

	assert.Equal(t, http.StatusNotFound, rec.Code)
}
