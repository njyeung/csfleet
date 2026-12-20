package provision

import (
	"bytes"
	"context"
	"fmt"
	"log"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

func logf(format string, args ...any) {
	log.Printf("[provision] "+format, args...)
}

// lineLogger is an io.Writer that sends each line written to it through the
// standard logger, so a provisioning container's output reaches the same
// places as the orchestrator's own log (stderr and the web UI) instead of
// bypassing it on stdout. Writes arrive in arbitrary chunks; a partial line is
// held until its newline, or until Flush.
type lineLogger struct {
	prefix  string
	partial []byte
}

func (l *lineLogger) Write(p []byte) (int, error) {
	data := append(l.partial, p...)
	for {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		l.print(data[:i])
		data = data[i+1:]
	}
	l.partial = append([]byte(nil), data...)
	return len(p), nil
}

// Flush logs a final line that never got its newline.
func (l *lineLogger) Flush() {
	if len(l.partial) > 0 {
		l.print(l.partial)
		l.partial = nil
	}
}

func (l *lineLogger) print(line []byte) {
	// SteamCMD redraws progress with carriage returns; keep the last redraw.
	line = bytes.TrimRight(line, "\r")
	if i := bytes.LastIndexByte(line, '\r'); i >= 0 {
		line = line[i+1:]
	}
	log.Print(l.prefix + string(line))
}

// runEphemeral creates, starts, streams output from, waits on, and removes
// a container — the SDK equivalent of `docker run --rm`.
func runEphemeral(ctx context.Context, cli *client.Client, cfg *container.Config, host *container.HostConfig, name string) error {
	cli.ContainerRemove(ctx, name, container.RemoveOptions{Force: true})

	resp, err := cli.ContainerCreate(ctx, cfg, host, nil, nil, name)
	if err != nil {
		return fmt.Errorf("create %s: %w", name, err)
	}
	defer cli.ContainerRemove(context.Background(), resp.ID, container.RemoveOptions{Force: true})

	waitCh, errCh := cli.ContainerWait(ctx, resp.ID, container.WaitConditionNotRunning)

	if err := cli.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		return fmt.Errorf("start %s: %w", name, err)
	}

	logs, err := cli.ContainerLogs(ctx, resp.ID, container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     true,
	})
	if err == nil {
		out := &lineLogger{prefix: "[provision/" + name + "] "}
		stdcopy.StdCopy(out, out, logs)
		out.Flush()
		logs.Close()
	}

	select {
	case result := <-waitCh:
		if result.StatusCode != 0 {
			return fmt.Errorf("%s exited %d", name, result.StatusCode)
		}
		return nil
	case err := <-errCh:
		return fmt.Errorf("wait %s: %w", name, err)
	}
}
