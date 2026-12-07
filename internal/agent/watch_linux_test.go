//go:build linux

package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kumabox/kumabox/internal/types"
)

func TestWatchFilesRecursiveEmitsCreateWriteRenameRemove(t *testing.T) {
	server := processServer(t)
	root := t.TempDir()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	events := make(chan types.FileWatchEvent, 32)
	watchErr := make(chan error, 1)
	go func() {
		watchErr <- WatchFiles(ctx, processConnection(t, server), root, types.FileWatchOptions{Recursive: true}, func(event types.FileWatchEvent) error {
			events <- event
			return nil
		})
	}()

	// Allow initial watch setup to complete before mutating.
	time.Sleep(50 * time.Millisecond)

	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	// Give the watcher a brief moment to register the new subdirectory watch.
	time.Sleep(50 * time.Millisecond)

	fileA := filepath.Join(sub, "a.txt")
	if err := os.WriteFile(fileA, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	fileB := filepath.Join(sub, "b.txt")
	if err := os.Rename(fileA, fileB); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(fileB); err != nil {
		t.Fatal(err)
	}

	seenCreateSub := false
	seenWriteA := false
	seenRenameB := false
	seenRemoveB := false

	deadline := time.After(3 * time.Second)
	for !seenCreateSub || !seenWriteA || !seenRenameB || !seenRemoveB {
		select {
		case ev := <-events:
			switch {
			case ev.Path == sub && ev.Operation == types.FileWatchCreate && ev.IsDir:
				seenCreateSub = true
			case ev.Path == fileA && (ev.Operation == types.FileWatchCreate || ev.Operation == types.FileWatchWrite):
				seenWriteA = true
			case ev.Path == fileB && ev.Operation == types.FileWatchRename:
				seenRenameB = true
			case ev.Path == fileB && ev.Operation == types.FileWatchRemove:
				seenRemoveB = true
			}
		case <-deadline:
			t.Fatalf("missing expected watch events: sub=%v writeA=%v renameB=%v removeB=%v", seenCreateSub, seenWriteA, seenRenameB, seenRemoveB)
		}
	}

	cancel()
	select {
	case err := <-watchErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("WatchFiles after cancel = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("WatchFiles did not stop on context cancel")
	}
}

func TestWatchFilesMissingPathReturnsNotFound(t *testing.T) {
	server := processServer(t)
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	var remote *RemoteError
	err := WatchFiles(t.Context(), processConnection(t, server), missing, types.FileWatchOptions{}, func(types.FileWatchEvent) error { return nil })
	if !errors.As(err, &remote) || remote.Code != "NOT_FOUND" {
		t.Fatalf("WatchFiles(missing) = %v, want NOT_FOUND RemoteError", err)
	}
}
