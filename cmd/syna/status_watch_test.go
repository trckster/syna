package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	commoncfg "syna/internal/common/config"
	"syna/internal/common/protocol"
)

func TestWatchStatusDeduplicatesAndReportsRecovery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	var out bytes.Buffer
	err := watchStatus(ctx, &out, time.Millisecond, func(probe context.Context) protocol.WorkspaceStatus {
		if _, ok := probe.Deadline(); !ok {
			t.Fatal("probe has no deadline")
		}
		calls++
		if calls <= 2 {
			return protocol.WorkspaceStatus{Connection: "daemon_unavailable"}
		}
		cancel()
		return protocol.WorkspaceStatus{Connection: protocol.ConnectionLive, Activity: &protocol.SyncActivity{}}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("watch: %v", err)
	}
	var got []protocol.WorkspaceStatus
	dec := json.NewDecoder(&out)
	for {
		var status protocol.WorkspaceStatus
		if err := dec.Decode(&status); err != nil {
			if err != io.EOF {
				t.Fatal(err)
			}
			break
		}
		got = append(got, status)
	}
	if len(got) != 2 || got[0].Connection != "daemon_unavailable" || got[1].Connection != protocol.ConnectionLive {
		t.Fatalf("updates: %+v", got)
	}
}

func TestStatusWatchDoesNotCreateClientStateOrStartDaemon(t *testing.T) {
	bin := buildSynaBinary(t)
	home := shortTempDir(t, "watch")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "status", "--watch")
	cmd.Env = clientEnv(t, home)
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	var status protocol.WorkspaceStatus
	if err := json.NewDecoder(output).Decode(&status); err != nil {
		t.Fatal(err)
	}
	if status.Connection != "daemon_unavailable" || status.LastErrorKind != protocol.IssueSocket {
		t.Fatalf("status: %+v", status)
	}
	paths := clientPaths(home)
	for _, path := range []string{paths.SocketFile, paths.ConfigDir, paths.StateDir, paths.UnitFile} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("watch created %s: %v", path, err)
		}
	}
}

func TestStatusRejectsUnknownOptions(t *testing.T) {
	if err := statusCommand(commoncfg.ClientPaths{}, []string{"--watc"}); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Fatalf("error: %v", err)
	}
}
