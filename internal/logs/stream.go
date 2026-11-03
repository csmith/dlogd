package logs

import (
	"context"
	"io"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stdcopy"
)

type Client interface {
	ContainerInspect(ctx context.Context, containerID string) (container.InspectResponse, error)
	ContainerLogs(ctx context.Context, containerID string, options container.LogsOptions) (io.ReadCloser, error)
}

type Stream struct {
	io.ReadCloser
	ID   string
	Name string
	tty  bool
}

func Open(ctx context.Context, docker Client, ref string, options container.LogsOptions) (*Stream, error) {
	inspect, err := docker.ContainerInspect(ctx, ref)
	if err != nil {
		return nil, err
	}

	logs, err := docker.ContainerLogs(ctx, inspect.ID, options)
	if err != nil {
		return nil, err
	}

	return &Stream{
		ReadCloser: logs,
		ID:         inspect.ID,
		Name:       strings.TrimPrefix(inspect.Name, "/"),
		tty:        inspect.Config != nil && inspect.Config.Tty,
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
