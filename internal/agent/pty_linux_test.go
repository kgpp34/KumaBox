//go:build linux

package agent

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/kumabox/kumabox/internal/types"
)

func TestSpawnPTYInteractiveWriteResizeAndExit(t *testing.T) {
	server := processServer(t)
	script := `stty size; read first; stty size; echo "GOT:$first"`
	info := spawnProcess(t, server, types.Command{
		Args: []string{"sh", "-c", script},
		PTY:  true,
		Cols: 90,
		Rows: 30,
	})
	if !info.PTY || !info.Stdin {
		t.Fatalf("spawn info = %+v, want PTY=true Stdin=true", info)
	}
	// Wait until the initial stty size output appears before resizing.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var buf bytes.Buffer
		_, err := ProcessLogs(t.Context(), processConnection(t, server), info.ID, types.ProcessOutputOptions{}, &buf, &buf)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(buf.String(), "30 90") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := ResizeProcess(t.Context(), processConnection(t, server), info.ID, types.ProcessResize{Cols: 120, Rows: 40}); err != nil {
		t.Fatal(err)
	}
	if err := WriteProcessStdin(t.Context(), processConnection(t, server), info.ID, types.ProcessStdinInput{Close: true}); err == nil {
		t.Fatal("closing stdin on a PTY process unexpectedly succeeded")
	}
	if err := WriteProcessStdin(t.Context(), processConnection(t, server), info.ID, types.ProcessStdinInput{Data: []byte("hello-pty\n")}); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	result, err := AttachProcess(t.Context(), processConnection(t, server), info.ID, types.ProcessOutputOptions{}, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if result.ExitCode == nil || *result.ExitCode != 0 {
		t.Fatalf("pty exit = %+v, stdout=%q stderr=%q", result, stdout.String(), stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"30 90", "40 120", "GOT:hello-pty"} {
		if !strings.Contains(out, want) {
			t.Fatalf("pty output %q missing %q", out, want)
		}
	}
}
