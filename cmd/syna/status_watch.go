package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"time"

	"syna/internal/common/protocol"
)

func watchStatus(ctx context.Context, out io.Writer, interval time.Duration, read func(context.Context) protocol.WorkspaceStatus) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var previous []byte
	for {
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		status := read(probe)
		cancel()
		data, err := json.Marshal(status)
		if err != nil {
			return err
		}
		if !bytes.Equal(previous, data) {
			if _, err := out.Write(append(data, '\n')); err != nil {
				return err
			}
			previous = data
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
