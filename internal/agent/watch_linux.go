//go:build linux

package agent

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kumabox/kumabox/internal/types"
)

const (
	maxFileWatchDescriptors = 256
	fileWatchMask           = unix.IN_CREATE | unix.IN_MODIFY | unix.IN_CLOSE_WRITE |
		unix.IN_DELETE | unix.IN_DELETE_SELF |
		unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_MOVE_SELF |
		unix.IN_ATTRIB
)

var errWatchLimit = errors.New("guest file watch descriptor limit reached")

func serveFileWatch(parent context.Context, connection net.Conn, decoder *Decoder, encoder *Encoder, request Message) error {
	if err := validateFileRequest(request); err != nil {
		return err
	}
	info, err := os.Lstat(request.Path)
	if err != nil {
		return err
	}
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return fmt.Errorf("init inotify: %w", err)
	}
	inotifyFile := os.NewFile(uintptr(fd), "inotify")
	defer func() { _ = inotifyFile.Close() }()

	watches := make(map[int32]string)
	addWatch := func(target string) error {
		if len(watches) >= maxFileWatchDescriptors {
			return errWatchLimit
		}
		wd, watchErr := unix.InotifyAddWatch(fd, target, fileWatchMask)
		if watchErr != nil {
			return watchErr
		}
		watches[int32(wd)] = target //nolint:gosec // Linux inotify watch descriptors are small positive int32 values
		return nil
	}

	if info.IsDir() && request.Recursive {
		err = filepath.WalkDir(request.Path, func(p string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if !entry.IsDir() {
				return nil
			}
			return addWatch(p)
		})
		if err != nil {
			return err
		}
	} else {
		if err := addWatch(request.Path); err != nil {
			return err
		}
	}

	if err := encoder.Encode(Message{Type: MessageFileReady}); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		_, _ = decoder.Decode() // EOF or any client frame cancels the watch stream
		cancel()
	}()
	stop := context.AfterFunc(ctx, func() {
		_ = inotifyFile.Close()
		_ = connection.SetWriteDeadline(time.Now())
	})
	defer func() {
		stop()
		cancel()
		_ = connection.SetReadDeadline(time.Now())
		<-watchDone
	}()

	buf := make([]byte, 32*1024)
	for {
		n, readErr := inotifyFile.Read(buf)
		if n > 0 {
			if err := dispatchInotifyBuffer(buf[:n], watches, request.Recursive, addWatch, encoder); err != nil {
				return err
			}
			if len(watches) == 0 {
				return encoder.Encode(Message{Type: MessageDone})
			}
		}
		if readErr != nil {
			if ctx.Err() != nil || errors.Is(readErr, os.ErrClosed) {
				return nil
			}
			return readErr
		}
	}
}

func dispatchInotifyBuffer(data []byte, watches map[int32]string, recursive bool, addWatch func(string) error, encoder *Encoder) error {
	const headerSize = unix.SizeofInotifyEvent
	offset := 0
	for offset+headerSize <= len(data) {
		wd := int32(binary.NativeEndian.Uint32(data[offset : offset+4])) //nolint:gosec // Linux inotify_event.wd is signed int32
		mask := binary.NativeEndian.Uint32(data[offset+4 : offset+8])
		nameLen := int(binary.NativeEndian.Uint32(data[offset+12 : offset+16]))
		offset += headerSize
		if nameLen < 0 || offset+nameLen > len(data) {
			break
		}
		rawName := data[offset : offset+nameLen]
		offset += nameLen
		name := strings.TrimRight(string(rawName), "\x00")

		base, ok := watches[wd]
		if !ok {
			continue
		}
		if mask&unix.IN_IGNORED != 0 {
			delete(watches, wd)
			continue
		}
		fullPath := base
		if name != "" {
			fullPath = path.Join(base, name)
		}
		isDir := mask&unix.IN_ISDIR != 0
		if recursive && isDir && mask&(unix.IN_CREATE|unix.IN_MOVED_TO) != 0 {
			_ = addWatch(fullPath)
		}
		op, emit := inotifyOperation(mask)
		if !emit {
			continue
		}
		ev := types.FileWatchEvent{Path: fullPath, Operation: op, IsDir: isDir}
		if err := encoder.Encode(Message{Type: MessageFileEvent, FileEvent: &ev}); err != nil {
			return err
		}
	}
	return nil
}

func inotifyOperation(mask uint32) (types.FileWatchOperation, bool) {
	switch {
	case mask&unix.IN_CREATE != 0:
		return types.FileWatchCreate, true
	case mask&(unix.IN_DELETE|unix.IN_DELETE_SELF) != 0:
		return types.FileWatchRemove, true
	case mask&(unix.IN_MOVED_FROM|unix.IN_MOVED_TO|unix.IN_MOVE_SELF) != 0:
		return types.FileWatchRename, true
	case mask&(unix.IN_CLOSE_WRITE|unix.IN_MODIFY) != 0:
		return types.FileWatchWrite, true
	case mask&unix.IN_ATTRIB != 0:
		return types.FileWatchChmod, true
	default:
		return "", false
	}
}
