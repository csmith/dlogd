package logs

import (
	"bytes"
	"context"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/csmith/containuum/v3"
	"github.com/moby/moby/client"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	minRetryDelay = time.Second
	maxRetryDelay = time.Minute

	// maxLineLength stops a container that never writes a newline from growing
	// the line buffer indefinitely.
	maxLineLength = 1 << 20
)

// Counter follows the logs of running containers and counts the lines that
// match each applicable pattern.
type Counter struct {
	docker       Client
	patterns     []Pattern
	matches      *prometheus.CounterVec
	followErrors *prometheus.CounterVec
	disconnected *prometheus.GaugeVec
	start        time.Time

	followers map[string]*follower
	series    map[series]struct{}
	names     map[string]struct{}
}

type series struct {
	pattern   string
	container string
}

func NewCounter(docker Client, patterns []Pattern, registerer prometheus.Registerer) *Counter {
	matches := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "dlogd_log_matches_total",
			Help: "Number of log lines matching a pattern since dlogd started.",
		},
		[]string{"pattern", "container"},
	)
	followErrors := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "dlogd_follow_errors_total",
			Help: "Number of times following a container's logs failed since dlogd started.",
		},
		[]string{"container"},
	)
	disconnected := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "dlogd_follow_disconnected_since_seconds",
			Help: "Unix time when following a container's logs was last interrupted, or zero while connected.",
		},
		[]string{"container"},
	)
	registerer.MustRegister(matches, followErrors, disconnected)

	return &Counter{
		docker:       docker,
		patterns:     patterns,
		matches:      matches,
		followErrors: followErrors,
		disconnected: disconnected,
		start:        time.Now(),
		followers:    make(map[string]*follower),
		series:       make(map[series]struct{}),
		names:        make(map[string]struct{}),
	}
}

// UpdateContainers starts and stops followers to match the given containers,
// and exports a series for each applicable pattern and container pair. It
// must not be called concurrently.
func (c *Counter) UpdateContainers(ctx context.Context, containers []containuum.Container) {
	targets := make(map[string]target)
	current := make(map[series]struct{})
	names := make(map[string]struct{})

	for _, ct := range containers {
		var matchers []matcher
		for _, p := range c.patterns {
			if p.appliesTo(ct) {
				matchers = append(matchers, matcher{regex: p.Regex, count: c.matches.WithLabelValues(p.Name, ct.Name)})
				current[series{pattern: p.Name, container: ct.Name}] = struct{}{}
			}
		}
		if len(matchers) > 0 {
			targets[ct.ID] = target{name: ct.Name, running: ct.State == "running", matchers: matchers}
			names[ct.Name] = struct{}{}
		}
	}

	// Metrics are shared by name, so a follower has to be stopped before
	// another container that has taken over its name is followed.
	for id, f := range c.followers {
		t, ok := targets[id]
		if !ok || !t.running || t.name != f.name {
			f.stop()
		}
		if !ok {
			delete(c.followers, id)
		}
	}
	for id, t := range targets {
		c.follow(ctx, id, t)
	}

	// Series follow the container name rather than its ID, so a recreated
	// container carries on with the same counter. Series are dropped when the
	// name goes away, as short-lived containers would otherwise accumulate.
	for s := range c.series {
		if _, ok := current[s]; !ok {
			c.matches.DeleteLabelValues(s.pattern, s.container)
		}
	}
	c.series = current

	for name := range c.names {
		if _, ok := names[name]; !ok {
			c.followErrors.DeleteLabelValues(name)
			c.disconnected.DeleteLabelValues(name)
		}
	}
	c.names = names
}

type target struct {
	name     string
	running  bool
	matchers []matcher
}

func (c *Counter) follow(ctx context.Context, id string, t target) {
	failures := c.followErrors.WithLabelValues(t.name)
	disconnected := c.disconnected.WithLabelValues(t.name)

	f, ok := c.followers[id]
	if !ok {
		// Starting from dlogd's start time rather than the present means old
		// logs aren't replayed, but nothing is missed from a container that
		// started in the time it took us to notice it.
		f = &follower{docker: c.docker, id: id, since: c.start}
		c.followers[id] = f
	}

	if f.cancel == nil && t.running {
		f.name = t.name
		f.matchers = t.matchers
		f.failures = failures
		f.disconnected = disconnected
		f.start(ctx)
	}
}

type matcher struct {
	regex *regexp.Regexp
	count prometheus.Counter
}

type follower struct {
	docker       Client
	id           string
	name         string
	matchers     []matcher
	failures     prometheus.Counter
	disconnected prometheus.Gauge

	// since is owned by the running goroutine, and survives it so that
	// following can resume without missing or recounting lines.
	since time.Time

	cancel context.CancelFunc
	done   chan struct{}
}

func (f *follower) start(ctx context.Context) {
	ctx, f.cancel = context.WithCancel(ctx)
	f.done = make(chan struct{})
	go func() {
		defer close(f.done)
		f.run(ctx)
	}()
}

func (f *follower) stop() {
	if f.cancel != nil {
		f.cancel()
		<-f.done
		f.cancel = nil
	}
}

func (f *follower) run(ctx context.Context) {
	// Counting as disconnected until the first stream opens covers attempts
	// that hang as well as those that fail.
	f.disconnected.SetToCurrentTime()
	defer f.disconnected.Set(0)

	delay := minRetryDelay
	for {
		previous := f.since
		err := f.follow(ctx)
		if ctx.Err() != nil {
			return
		}

		// A stream ending as its container is removed reconnects before the
		// container list catches up and stops us, which isn't a failure.
		if errdefs.IsConflict(err) || errdefs.IsNotFound(err) {
			slog.Debug("Container is being removed", "container", f.name, "error", err)
		} else if err != nil {
			f.failures.Inc()
			slog.Warn("Failed to follow container logs", "container", f.name, "error", err)
		}
		if !f.since.Equal(previous) {
			delay = minRetryDelay
		}

		// The stream can end while the container stays running, such as when
		// docker restarts, and no container update would tell us to reconnect.
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, maxRetryDelay)
	}
}

func (f *follower) follow(ctx context.Context) error {
	stream, err := Open(ctx,
		f.docker,
		f.id,
		client.ContainerLogsOptions{
			ShowStdout: true,
			ShowStderr: true,
			Timestamps: true,
			Follow:     true,
			Since:      f.since.UTC().Format(time.RFC3339Nano),
		},
	)
	if err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()

	f.disconnected.Set(0)
	defer f.disconnected.SetToCurrentTime()

	lines := &lineWriter{handle: f.handleLine}
	if err := stream.CopyTo(lines); err != nil {
		return err
	}
	lines.flush()
	return nil
}

func (f *follower) handleLine(line string) {
	line = strings.TrimSuffix(line, "\r")

	timestamp, message, _ := strings.Cut(line, " ")
	if parsed, err := time.Parse(time.RFC3339Nano, timestamp); err == nil {
		// Docker's since filter is inclusive.
		f.since = parsed.Add(time.Nanosecond)
	} else {
		message = line
	}

	for _, m := range f.matchers {
		if m.regex.MatchString(message) {
			m.count.Inc()
		}
	}
}

type lineWriter struct {
	handle func(string)
	buffer []byte
}

func (w *lineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for {
		line, rest, found := bytes.Cut(p, []byte{'\n'})
		if !found {
			break
		}
		w.buffer = append(w.buffer, line...)
		w.flush()
		p = rest
	}

	w.buffer = append(w.buffer, p...)
	if len(w.buffer) > maxLineLength {
		w.flush()
	}
	return n, nil
}

func (w *lineWriter) flush() {
	if len(w.buffer) > 0 {
		w.handle(string(w.buffer))
		w.buffer = w.buffer[:0]
	}
}
