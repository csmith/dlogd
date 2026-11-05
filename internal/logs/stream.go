package logs

import (
	"context"
	"io"
	"strings"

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
	tty  bool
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

func (s *Stream) CopyTo(w io.Writer) error {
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
