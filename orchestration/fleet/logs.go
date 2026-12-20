package fleet

import (
	"context"
	"errors"

	"github.com/docker/docker/client"

	"csfleet/orchestrator/server"
)

// ErrNoServer means the fleet has no worker for the name (no such server, or
// discovery hasn't spawned one yet).
var ErrNoServer = errors.New("no such server")

// LogSource is where a server's console output can be read right now: its live
// container, or the tail captured when its last container went down.
// ContainerID identifies which container the lines belong to, so a viewer can
// tell a reconnect to the same container from a restart into a new one. It is
// empty when the server has never had a container go down since the
// orchestrator started.
type LogSource struct {
	ContainerID string
	Live        bool

	captured []server.LogLine // set when !Live
	inst     *server.Instance // set when Live
	cli      *client.Client
}

// ServerLogs reports where name's console output can be read.
func (m *Manager) ServerLogs(name string) (LogSource, error) {
	m.mu.Lock()
	w, ok := m.workers[name]
	m.mu.Unlock()
	if !ok {
		return LogSource{}, ErrNoServer
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.inst != nil {
		return LogSource{ContainerID: w.inst.ContainerID, Live: true, inst: w.inst, cli: m.cli}, nil
	}
	return LogSource{ContainerID: w.lastLogContainer, captured: w.lastLog}, nil
}

// Follow delivers the source's lines to emit in order. A live source sends the
// last tail lines and then follows until the container exits (returns nil) or
// ctx is cancelled (returns ctx's error). A captured source sends what was
// saved and returns.
func (src LogSource) Follow(ctx context.Context, tail int, emit func(server.LogLine)) error {
	if !src.Live {
		lines := src.captured
		if tail > 0 && len(lines) > tail {
			lines = lines[len(lines)-tail:]
		}
		for _, l := range lines {
			emit(l)
		}
		return nil
	}
	return src.inst.Logs(ctx, src.cli, tail, true, emit)
}
