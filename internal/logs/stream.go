package logs

import (
	"bytes"
	"context"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

type Client interface {
	ContainerInspect(
		ctx context.Context,
		containerID string,
		options client.ContainerInspectOptions,
	) (client.ContainerInspectResult, error)
	ContainerLogs(
		ctx context.Context,
		containerID string,
		options client.ContainerLogsOptions,
	) (client.ContainerLogsResult, error)
}

type Stream struct {
	io.ReadCloser
	ID   string
	Name string
	// Truncated is whether OpenTail left out lines that were in the requested
	// time window.
	Truncated bool

	tty     bool
	tail    *tailBuffer
	tailErr error
}

func Open(ctx context.Context, docker Client, ref string, options client.ContainerLogsOptions) (*Stream, error) {
	inspect, err := docker.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
	if err != nil {
		return nil, err
	}

	logs, err := docker.ContainerLogs(ctx, inspect.Container.ID, options)
	if err != nil {
		return nil, err
	}

	return &Stream{
		ReadCloser: logs,
		ID:         inspect.Container.ID,
		Name:       strings.TrimPrefix(inspect.Container.Name, "/"),
		tty:        inspect.Container.Config != nil && inspect.Container.Config.Tty,
	}, nil
}

// OpenTail is like Open, but applies the time window before the tail. Docker
// takes the last lines of the whole log and then discards those outside the
// window, which can leave nothing of a window that ended a while ago.
//
// Unless following or asking for all lines, the result is held in memory and
// so is limited to the newest maxTailBytes.
func OpenTail(ctx context.Context, docker Client, ref string, options client.ContainerLogsOptions) (*Stream, error) {
	limit, err := strconv.Atoi(options.Tail)
	if err != nil {
		// Everything in the window is wanted, so there's nothing to leave out.
		return Open(ctx, docker, ref, options)
	}

	ended := windowEnded(options.Until)
	if options.Follow && !ended {
		stream, err := Open(ctx, docker, ref, options)
		if err != nil {
			return nil, err
		}
		// There's no telling when a followed stream has finished sending old
		// lines, so whether it left any out has to be checked separately.
		options.Follow = false
		snapshot, err := OpenTail(ctx, docker, ref, options)
		if err != nil {
			_ = stream.Close()
			return nil, err
		}
		_ = snapshot.Close()
		stream.Truncated = snapshot.Truncated
		return stream, nil
	}

	// Nothing can be added to a window that has ended.
	options.Follow = false
	if ended {
		options.Tail = "all"
	} else {
		// The newest lines of the log are also the newest in the window. The
		// extra one shows whether there were more.
		options.Tail = strconv.Itoa(limit + 1)
	}

	stream, err := Open(ctx, docker, ref, options)
	if err != nil {
		return nil, err
	}
	tail := &tailBuffer{limit: limit}
	stream.tailErr = stream.CopyTo(tail)
	tail.finish()
	stream.tail = tail
	stream.Truncated = tail.truncated || stream.tailErr != nil
	return stream, nil
}

func windowEnded(until string) bool {
	if until == "" {
		return false
	}
	// Docker takes durations as being before now.
	if d, err := time.ParseDuration(until); err == nil {
		return d >= 0
	}
	t, err := time.Parse(time.RFC3339, until)
	return err == nil && !t.After(time.Now())
}

func (s *Stream) CopyTo(w io.Writer) error {
	if s.tail != nil {
		for _, line := range s.tail.lines {
			if _, err := w.Write(line); err != nil {
				return err
			}
		}
		return s.tailErr
	}

	// Containers with a TTY have a single raw stream; others multiplex stdout
	// and stderr, which we interleave into one output.
	var err error
	if s.tty {
		_, err = io.Copy(w, s)
	} else {
		_, err = stdcopy.StdCopy(w, w, s)
	}
	return err
}

const maxTailBytes = 16 << 20

// tailBuffer keeps the newest lines written to it, up to a number of lines and
// maxTailBytes.
type tailBuffer struct {
	limit     int
	lines     [][]byte
	partial   []byte
	size      int
	skipping  bool
	truncated bool
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	for chunk := range bytes.Lines(p) {
		if !b.skipping {
			b.partial = append(b.partial, chunk...)
			b.size += len(chunk)
			b.enforceSize()
		}
		if chunk[len(chunk)-1] == '\n' {
			b.endLine()
		}
	}
	return len(p), nil
}

// finish keeps a last line that didn't end with a newline.
func (b *tailBuffer) finish() {
	if len(b.partial) > 0 {
		b.endLine()
	}
}

func (b *tailBuffer) endLine() {
	if b.skipping {
		b.skipping = false
		return
	}
	b.lines = append(b.lines, b.partial)
	b.partial = nil
	if len(b.lines) > b.limit {
		b.dropOldest()
	}
}

func (b *tailBuffer) enforceSize() {
	for b.size > maxTailBytes && len(b.lines) > 0 {
		b.dropOldest()
	}
	if b.size > maxTailBytes {
		// The line is too long by itself, so leave all of it out.
		b.partial = nil
		b.size = 0
		b.skipping = true
		b.truncated = true
	}
}

func (b *tailBuffer) dropOldest() {
	b.size -= len(b.lines[0])
	b.lines[0] = nil // the backing array would keep it in memory
	b.lines = b.lines[1:]
	b.truncated = true
}
