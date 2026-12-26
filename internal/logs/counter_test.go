package logs

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"iter"
	"regexp"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/containerd/errdefs"
	"github.com/csmith/containuum/v3"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeStream struct {
	body []byte
	ends bool
	err  error
}

type fakeDocker struct {
	mutex       sync.Mutex
	tty         bool
	streams     map[string][]fakeStream
	requests    map[string][]client.ContainerLogsOptions
	inspectErrs map[string]error
}

func (f *fakeDocker) ContainerInspect(
	_ context.Context,
	id string,
	_ client.ContainerInspectOptions,
) (client.ContainerInspectResult, error) {
	if err := f.inspectErrs[id]; err != nil {
		return client.ContainerInspectResult{}, err
	}
	return client.ContainerInspectResult{
		Container: container.InspectResponse{
			ID:     id,
			Name:   "/" + id,
			Config: &container.Config{Tty: f.tty},
		},
	}, nil
}

// ContainerLogs serves each queued stream in turn. A stream that doesn't end
// behaves like a following container with nothing further to say.
func (f *fakeDocker) ContainerLogs(
	ctx context.Context,
	id string,
	options client.ContainerLogsOptions,
) (client.ContainerLogsResult, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	if f.requests == nil {
		f.requests = make(map[string][]client.ContainerLogsOptions)
	}
	f.requests[id] = append(f.requests[id], options)

	var stream fakeStream
	if queued := f.streams[id]; len(queued) > 0 {
		stream, f.streams[id] = queued[0], queued[1:]
	}
	if stream.err != nil {
		return nil, stream.err
	}
	return io.NopCloser(&fakeReader{ctx: ctx, body: bytes.NewReader(stream.body), ends: stream.ends}), nil
}

func (f *fakeDocker) since(id string) []string {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	res := make([]string, 0, len(f.requests[id]))
	for _, r := range f.requests[id] {
		res = append(res, r.Since)
	}
	return res
}

type fakeReader struct {
	ctx  context.Context
	body *bytes.Reader
	ends bool
}

func (r *fakeReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	if err == nil {
		return n, nil
	}
	if r.ends {
		return 0, io.EOF
	}
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

func frames(lines ...string) []byte {
	var buf bytes.Buffer
	for i, line := range lines {
		stream := stdcopy.Stdout
		if i%2 == 1 {
			stream = stdcopy.Stderr
		}
		header := make([]byte, 8)
		header[0] = byte(stream)
		binary.BigEndian.PutUint32(header[4:], uint32(len(line)))
		buf.Write(header)
		buf.WriteString(line)
	}
	return buf.Bytes()
}

func counts(t *testing.T, registry *prometheus.Registry) map[string]float64 {
	t.Helper()
	res := make(map[string]float64)
	for labels, value := range family(t, registry, "dlogd_log_matches_total") {
		res[labels["pattern"]+"/"+labels["container"]] = value
	}
	return res
}

func followErrors(t *testing.T, registry *prometheus.Registry) map[string]float64 {
	t.Helper()
	res := make(map[string]float64)
	for labels, value := range family(t, registry, "dlogd_follow_errors_total") {
		res[labels["container"]] = value
	}
	return res
}

func disconnectedSince(t *testing.T, registry *prometheus.Registry) map[string]float64 {
	t.Helper()
	res := make(map[string]float64)
	for labels, value := range family(t, registry, "dlogd_follow_disconnected_since_seconds") {
		res[labels["container"]] = value
	}
	return res
}

func family(t *testing.T, registry *prometheus.Registry, name string) iter.Seq2[map[string]string, float64] {
	t.Helper()
	families, err := registry.Gather()
	require.NoError(t, err)

	return func(yield func(map[string]string, float64) bool) {
		for _, f := range families {
			if f.GetName() != name {
				continue
			}
			for _, metric := range f.GetMetric() {
				labels := make(map[string]string)
				for _, label := range metric.GetLabel() {
					labels[label.GetName()] = label.GetValue()
				}
				if !yield(labels, metric.GetCounter().GetValue()+metric.GetGauge().GetValue()) {
					return
				}
			}
		}
	}
}

func pattern(name, regex string) Pattern {
	return Pattern{Name: name, Regex: regexp.MustCompile(regex)}
}

func running(name string) containuum.Container {
	return containuum.Container{ID: name, Name: name, Image: "example:1", State: "running"}
}

func stopped(name string) containuum.Container {
	return containuum.Container{ID: name, Name: name, Image: "example:1", State: "exited"}
}

func newTestCounter(docker *fakeDocker, patterns ...Pattern) (*Counter, *prometheus.Registry) {
	registry := prometheus.NewRegistry()
	return NewCounter(docker, patterns, registry), registry
}

func TestCounter_exportsApplicablePairsAtZeroWhenSeen(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			docker := &fakeDocker{}
			byName := pattern("by-name", "x")
			byName.Container = regexp.MustCompile("^web-")
			byImage := pattern("by-image", "x")
			byImage.Image = regexp.MustCompile("^nginx:")
			both := pattern("both", "x")
			both.Container = regexp.MustCompile("^web-")
			both.Image = regexp.MustCompile("^nginx:")
			counter, registry := newTestCounter(docker, pattern("all", "x"), byName, byImage, both)

			counter.UpdateContainers(
				t.Context(),
				[]containuum.Container{
					{ID: "1", Name: "web-1", Image: "example:1", State: "running"},
					{ID: "2", Name: "db-1", Image: "nginx:1", State: "exited"},
					{ID: "3", Name: "web-2", Image: "nginx:1", State: "running"},
				},
			)
			synctest.Wait()

			assert.Equal(
				t,
				map[string]float64{
					"all/web-1":      0,
					"by-name/web-1":  0,
					"all/db-1":       0,
					"by-image/db-1":  0,
					"all/web-2":      0,
					"by-name/web-2":  0,
					"by-image/web-2": 0,
					"both/web-2":     0,
				},
				counts(t, registry),
			)
		},
	)
}

func TestCounter_onlyFollowsRunningContainersWithPatterns(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			docker := &fakeDocker{}
			limited := pattern("limited", "x")
			limited.Container = regexp.MustCompile("^web-")
			counter, _ := newTestCounter(docker, limited)

			counter.UpdateContainers(t.Context(), []containuum.Container{
				running("web-1"),
				stopped("web-2"),
				running("db"),
			})
			synctest.Wait()

			assert.Len(t, docker.since("web-1"), 1)
			assert.Empty(t, docker.since("web-2"))
			assert.Empty(t, docker.since("db"))
		},
	)
}

func TestCounter_countsMatchingLinesOncePerPattern(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			// Anchoring shows that the timestamp isn't part of what's matched.
			counter, registry := newTestCounter(
				&fakeDocker{
					streams: map[string][]fakeStream{
						"web": {{
							body: frames(
								"2026-11-03T10:00:00.000000001Z boom boom\n",
								"2026-11-03T10:00:01.000000001Z boom again\n",
								"2026-11-03T10:00:02.000000001Z all fine\n",
							),
						}},
					},
				},
				pattern("boom", "^boom"),
				pattern("fine", "fine$"),
				pattern("none", "nope"),
			)

			counter.UpdateContainers(t.Context(), []containuum.Container{running("web")})
			synctest.Wait()

			assert.Equal(t, map[string]float64{"boom/web": 2, "fine/web": 1, "none/web": 0}, counts(t, registry))
		},
	)
}

func TestCounter_handlesTTYStreams(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			counter, registry := newTestCounter(
				&fakeDocker{
					tty: true,
					streams: map[string][]fakeStream{
						"web": {
							{body: []byte("2026-11-03T10:00:00.000000001Z boom\r\n")},
						},
					},
				},
				pattern("boom", "^boom$"),
			)

			counter.UpdateContainers(t.Context(), []containuum.Container{running("web")})
			synctest.Wait()

			assert.Equal(t, map[string]float64{"boom/web": 1}, counts(t, registry))
		},
	)
}

func TestCounter_startsFollowingFromStartTime(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			docker := &fakeDocker{}
			start := time.Now().UTC().Format(time.RFC3339Nano)
			counter, _ := newTestCounter(docker, pattern("boom", "boom"))

			time.Sleep(time.Hour)
			counter.UpdateContainers(t.Context(), []containuum.Container{running("web")})
			synctest.Wait()

			docker.mutex.Lock()
			defer docker.mutex.Unlock()
			require.Len(t, docker.requests["web"], 1)
			options := docker.requests["web"][0]
			assert.Equal(t, start, options.Since)
			assert.True(t, options.Follow)
			assert.True(t, options.Timestamps)
			assert.True(t, options.ShowStdout)
			assert.True(t, options.ShowStderr)
			assert.Empty(t, options.Tail)
		},
	)
}

func TestCounter_reconnectsAfterLastLineWhenStreamEnds(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			start := time.Now().UTC().Format(time.RFC3339Nano)
			docker := &fakeDocker{
				streams: map[string][]fakeStream{
					"web": {
						{body: frames("2026-11-03T10:00:00.000000001Z boom\n"), ends: true},
						{err: errors.New("docker is unavailable")},
						{body: frames("2026-11-03T10:00:05.000000001Z boom\n")},
					},
				},
			}
			counter, registry := newTestCounter(docker, pattern("boom", "boom"))

			counter.UpdateContainers(t.Context(), []containuum.Container{running("web")})
			time.Sleep(10 * time.Second)
			synctest.Wait()

			assert.Equal(
				t,
				[]string{start, "2026-11-03T10:00:00.000000002Z", "2026-11-03T10:00:00.000000002Z"},
				docker.since("web"),
			)
			assert.Equal(t, map[string]float64{"boom/web": 2}, counts(t, registry))
		},
	)
}

func TestCounter_backsOffWhileStreamsFail(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			failures := make([]fakeStream, 100)
			for i := range failures {
				failures[i].err = errors.New("docker is unavailable")
			}
			docker := &fakeDocker{
				streams: map[string][]fakeStream{"web": failures},
			}
			counter, _ := newTestCounter(docker, pattern("boom", "boom"))

			counter.UpdateContainers(t.Context(), []containuum.Container{running("web")})

			// Attempts at 0, 1, 3, 7, 15, 31, 63, 123 and 183 seconds.
			time.Sleep(3*time.Minute + 30*time.Second)
			synctest.Wait()
			assert.Len(t, docker.since("web"), 9)
		},
	)
}

func TestCounter_resumesWhenContainerRestarts(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			docker := &fakeDocker{
				streams: map[string][]fakeStream{
					"web": {
						{body: frames("2026-11-03T10:00:00.000000001Z boom\n")},
						{body: frames("2026-11-03T10:10:00.000000001Z boom\n")},
					},
				},
			}
			counter, registry := newTestCounter(docker, pattern("boom", "boom"))

			counter.UpdateContainers(t.Context(), []containuum.Container{running("web")})
			synctest.Wait()
			counter.UpdateContainers(t.Context(), []containuum.Container{stopped("web")})
			synctest.Wait()

			assert.Equal(t, map[string]float64{"boom/web": 1}, counts(t, registry))
			assert.Len(t, docker.since("web"), 1)

			counter.UpdateContainers(t.Context(), []containuum.Container{running("web")})
			synctest.Wait()

			assert.Equal(t, map[string]float64{"boom/web": 2}, counts(t, registry))
			assert.Equal(t, "2026-11-03T10:00:00.000000002Z", docker.since("web")[1])
		},
	)
}

func TestCounter_removesSeriesWhenContainerRemoved(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			counter, registry := newTestCounter(&fakeDocker{}, pattern("boom", "boom"))

			counter.UpdateContainers(t.Context(), []containuum.Container{running("web"), running("db")})
			synctest.Wait()
			counter.UpdateContainers(t.Context(), []containuum.Container{running("db")})
			synctest.Wait()

			assert.Equal(t, map[string]float64{"boom/db": 0}, counts(t, registry))
		},
	)
}

func TestCounter_recreatedContainerKeepsCounterButStartsAfresh(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			start := time.Now().UTC().Format(time.RFC3339Nano)
			docker := &fakeDocker{
				streams: map[string][]fakeStream{
					"old": {
						{body: frames("2026-11-03T10:00:00.000000001Z boom\n")},
					},
					"new": {
						{body: frames("2026-11-03T10:10:00.000000001Z boom\n")},
					},
				},
			}
			counter, registry := newTestCounter(docker, pattern("boom", "boom"))

			counter.UpdateContainers(t.Context(), []containuum.Container{
				{ID: "old", Name: "web", State: "running"},
			})
			synctest.Wait()
			counter.UpdateContainers(t.Context(), []containuum.Container{
				{ID: "new", Name: "web", State: "running"},
			})
			synctest.Wait()

			assert.Equal(t, map[string]float64{"boom/web": 2}, counts(t, registry))
			assert.Equal(t, []string{start}, docker.since("new"))
		},
	)
}

func TestCounter_renamedContainerMovesToNewSeriesWithoutRecounting(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			docker := &fakeDocker{
				streams: map[string][]fakeStream{
					"id": {
						{body: frames("2026-11-03T10:00:00.000000001Z boom\n")},
						{body: frames("2026-11-03T10:10:00.000000001Z boom\n")},
					},
				},
			}
			counter, registry := newTestCounter(docker, pattern("boom", "boom"))

			counter.UpdateContainers(t.Context(), []containuum.Container{
				{ID: "id", Name: "before", State: "running"},
			})
			synctest.Wait()
			counter.UpdateContainers(t.Context(), []containuum.Container{
				{ID: "id", Name: "after", State: "running"},
			})
			synctest.Wait()

			assert.Equal(t, map[string]float64{"boom/after": 1}, counts(t, registry))
			assert.Equal(t, "2026-11-03T10:00:00.000000002Z", docker.since("id")[1])
		},
	)
}

func TestCounter_handlesUnterminatedFinalLine(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			counter, registry := newTestCounter(
				&fakeDocker{
					streams: map[string][]fakeStream{
						"web": {
							{body: frames("2026-11-03T10:00:00.000000001Z boom"), ends: true},
						},
					},
				},
				pattern("boom", "boom"),
			)

			counter.UpdateContainers(t.Context(), []containuum.Container{running("web")})
			synctest.Wait()

			assert.Equal(t, map[string]float64{"boom/web": 1}, counts(t, registry))
		},
	)
}

func TestCounter_countsFollowErrors(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			docker := &fakeDocker{
				streams: map[string][]fakeStream{
					"broken": {
						{err: errors.New("docker is unavailable")},
						{err: errors.New("docker is unavailable")},
					},
					"ended": {
						{ends: true},
					},
					"removing": {
						{err: fmt.Errorf("wrapped: %w", errdefs.ErrConflict)},
						{err: fmt.Errorf("wrapped: %w", errdefs.ErrConflict)},
					},
				},
				inspectErrs: map[string]error{"removed": fmt.Errorf("wrapped: %w", errdefs.ErrNotFound)},
			}
			counter, registry := newTestCounter(docker, pattern("boom", "boom"))

			counter.UpdateContainers(
				t.Context(),
				[]containuum.Container{
					running("broken"),
					running("ended"),
					stopped("idle"),
					running("removing"),
					running("removed"),
				},
			)
			synctest.Wait()
			assert.Equal(
				t,
				map[string]float64{"broken": 1, "ended": 0, "idle": 0, "removing": 0, "removed": 0},
				followErrors(t, registry),
			)

			time.Sleep(10 * time.Second)
			synctest.Wait()
			assert.Equal(
				t,
				map[string]float64{"broken": 2, "ended": 0, "idle": 0, "removing": 0, "removed": 0},
				followErrors(t, registry),
			)
			assert.Len(t, docker.since("removing"), 3)

			counter.UpdateContainers(t.Context(), []containuum.Container{running("ended")})
			synctest.Wait()
			assert.Equal(t, map[string]float64{"ended": 0}, followErrors(t, registry))
		},
	)
}

func TestCounter_exportsWhenDisconnectBegan(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			unavailable := fakeStream{err: errors.New("docker is unavailable")}
			counter, registry := newTestCounter(
				&fakeDocker{
					streams: map[string][]fakeStream{
						"initial": {
							unavailable,
							unavailable,
						},
						"dropped": {
							{ends: true},
							unavailable,
							unavailable,
							{},
						},
					},
				},
				pattern("boom", "boom"),
			)
			start := float64(time.Now().Unix())

			counter.UpdateContainers(
				t.Context(),
				[]containuum.Container{running("initial"), running("dropped"), running("quiet"), stopped("idle")},
			)
			synctest.Wait()
			assert.Equal(
				t,
				map[string]float64{"initial": start, "dropped": start, "quiet": 0, "idle": 0},
				disconnectedSince(t, registry),
			)

			// Retries happen at 1, 3 and 7 seconds.
			time.Sleep(2 * time.Second)
			synctest.Wait()
			assert.Equal(
				t,
				map[string]float64{"initial": start, "dropped": start, "quiet": 0, "idle": 0},
				disconnectedSince(t, registry),
			)

			time.Sleep(6 * time.Second)
			synctest.Wait()
			assert.Equal(
				t,
				map[string]float64{"initial": 0, "dropped": 0, "quiet": 0, "idle": 0},
				disconnectedSince(t, registry),
			)
		},
	)
}

func TestCounter_clearsDisconnectWhenFollowerStops(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			unavailable := fakeStream{err: errors.New("docker is unavailable")}
			counter, registry := newTestCounter(
				&fakeDocker{
					streams: map[string][]fakeStream{
						"stopping": {unavailable},
						"removed":  {unavailable},
					},
				},
				pattern("boom", "boom"),
			)
			start := float64(time.Now().Unix())

			counter.UpdateContainers(t.Context(), []containuum.Container{running("stopping"), running("removed")})
			synctest.Wait()
			assert.Equal(t, map[string]float64{"stopping": start, "removed": start}, disconnectedSince(t, registry))

			counter.UpdateContainers(t.Context(), []containuum.Container{stopped("stopping")})
			assert.Equal(t, map[string]float64{"stopping": 0}, disconnectedSince(t, registry))
		},
	)
}

func TestCounter_replacedContainerHasItsOwnDisconnect(t *testing.T) {
	unavailable := fakeStream{err: errors.New("docker is unavailable")}

	for _, tt := range []struct {
		name        string
		streams     map[string][]fakeStream
		replacement []containuum.Container
		expected    func(replaced float64) map[string]float64
	}{
		{
			name: "replacement connects",
			streams: map[string][]fakeStream{
				"old": {unavailable},
			},
			replacement: []containuum.Container{
				{ID: "new", Name: "web", State: "running"},
			},
			expected: func(float64) map[string]float64 { return map[string]float64{"web": 0} },
		},
		{
			name: "replacement fails",
			streams: map[string][]fakeStream{
				"new": {unavailable},
			},
			replacement: []containuum.Container{
				{ID: "new", Name: "web", State: "running"},
			},
			expected: func(replaced float64) map[string]float64 { return map[string]float64{"web": replaced} },
		},
		{
			name: "replacement fails after original is renamed",
			streams: map[string][]fakeStream{
				"new": {unavailable},
			},
			replacement: []containuum.Container{
				{ID: "new", Name: "web", State: "running"},
				{ID: "old", Name: "web-old", State: "running"},
			},
			expected: func(replaced float64) map[string]float64 {
				return map[string]float64{"web": replaced, "web-old": 0}
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(
				t,
				func(t *testing.T) {
					counter, registry := newTestCounter(&fakeDocker{streams: tt.streams}, pattern("boom", "boom"))
					counter.UpdateContainers(
						t.Context(),
						[]containuum.Container{
							{ID: "old", Name: "web", State: "running"},
						},
					)
					time.Sleep(500 * time.Millisecond)
					synctest.Wait()

					replaced := float64(time.Now().UnixNano()) / 1e9
					counter.UpdateContainers(t.Context(), tt.replacement)
					synctest.Wait()
					assert.Equal(t, tt.expected(replaced), disconnectedSince(t, registry))
				},
			)
		})
	}
}

func TestLineWriter(t *testing.T) {
	var lines []string
	w := &lineWriter{handle: func(line string) { lines = append(lines, line) }}

	for _, chunk := range []string{"fir", "st\nsecond\nth", "ird\n"} {
		n, err := w.Write([]byte(chunk))
		require.NoError(t, err)
		assert.Equal(t, len(chunk), n)
	}
	assert.Equal(t, []string{"first", "second", "third"}, lines)
}

func TestLineWriter_splitsOverlongLines(t *testing.T) {
	var lines []string
	w := &lineWriter{handle: func(line string) { lines = append(lines, line) }}

	long := strings.Repeat("x", maxLineLength+1)
	_, err := w.Write([]byte(long))
	require.NoError(t, err)
	_, err = w.Write([]byte("rest\n"))
	require.NoError(t, err)

	assert.Equal(t, []string{long, "rest"}, lines)
}
