package provision

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
)

func ensureImage(ctx context.Context, cli *client.Client) error {
	logf("pulling %s", cs2Image)

	reader, err := cli.ImagePull(ctx, cs2Image, image.PullOptions{})
	if err != nil {
		return fmt.Errorf("pull %s: %w", cs2Image, err)
	}
	defer reader.Close()

	dec := json.NewDecoder(reader)
	for {
		var msg struct {
			Status string `json:"status"`
			Error  string `json:"error"`
		}
		if err := dec.Decode(&msg); err != nil {
			if err == io.EOF {
				break
			}
			return fmt.Errorf("read pull output: %w", err)
		}
		if msg.Error != "" {
			return fmt.Errorf("pull: %s", msg.Error)
		}
		if msg.Status != "" && !isPullProgress(msg.Status) {
			logf("%s", msg.Status)
		}
	}
	return nil
}

// isPullProgress reports a per-chunk pull status. Docker sends one for every
// few hundred KB of every layer; logging them buries the milestones
// ("Pull complete", "Digest", "Status") under thousands of lines.
func isPullProgress(status string) bool {
	switch status {
	case "Downloading", "Extracting", "Waiting", "Verifying Checksum":
		return true
	}
	return false
}
