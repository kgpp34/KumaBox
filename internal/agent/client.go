package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/kumabox/kumabox/internal/types"
)

var errMissingExit = errors.New("agent connection closed before an exit frame")

// Run executes a command over an already connected transport. Nil stdin
// closes the guest process input immediately; nil output writers discard their
// streams.
func Run(ctx context.Context, connection io.ReadWriteCloser, command types.Command, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	return run(ctx, connection, command, stdin, stdout, stderr, nil)
}

// RunReusable executes one non-interactive command. Only an explicit exit
// acknowledgement transfers ownership of the open connection back to the caller.
// Older agents ignore the optional request field and still run exactly once.
func RunReusable(ctx context.Context, connection io.ReadWriteCloser, command types.Command, stdout, stderr io.Writer) (int, bool, error) {
	var reusable bool
	code, err := run(ctx, connection, command, nil, stdout, stderr, &reusable)
	return code, reusable, err
}

func run(ctx context.Context, connection io.ReadWriteCloser, command types.Command, stdin io.Reader, stdout, stderr io.Writer, reuse *bool) (int, error) {
	if err := command.Validate(); err != nil {
		return 0, fmt.Errorf("validate agent command: %w", err)
	}
	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopClose := context.AfterFunc(sessionCtx, func() { _ = connection.Close() })

	encoder := NewEncoder(connection)
	decoder := NewDecoder(connection)
	kind := MessageExec
	if command.Cwd != "" || command.User != "" {
		kind = MessageExecV2
	}
	if err := encoder.Encode(Message{Type: kind, Reuse: reuse != nil, Argv: command.Args, Env: command.Env, Cwd: command.Cwd, User: command.User}); err != nil {
		return 0, fmt.Errorf("send exec frame: %w", err)
	}

	var inputError atomic.Pointer[error]
	if stdin == nil {
		// Read responses concurrently: a validation/start failure can arrive
		// before the guest begins reading stdin, even on an unbuffered transport.
		inputDone := make(chan error, 1)
		go func() {
			inputDone <- encoder.Encode(Message{Type: MessageStdinClose})
		}()
		defer func() {
			if reuse != nil && *reuse {
				// Keep cancellation armed through the final write. An early
				// exit from a faulty peer must not strand the sender or allow
				// a partially written input frame into the next session.
				select {
				case err := <-inputDone:
					*reuse = err == nil && ctx.Err() == nil && stopClose()
					return
				case <-ctx.Done():
				case <-time.After(time.Second):
				}
				*reuse = false
			}
			_ = connection.Close()
			<-inputDone
		}()
	} else {
		go sendInput(stdin, encoder, &inputError, cancel)
	}

	for {
		message, err := decoder.Decode()
		if err != nil {
			if inputErr := storedInputError(&inputError); inputErr != nil {
				return 0, inputErr
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return 0, ctxErr
			}
			if errors.Is(err, io.EOF) {
				return 0, errMissingExit
			}
			return 0, err
		}
		switch message.Type {
		case MessageStarted:
		case MessageStdout:
			if stdout != nil {
				if _, err := stdout.Write(message.Data); err != nil {
					return 0, fmt.Errorf("write command stdout: %w", err)
				}
			}
		case MessageStderr:
			if stderr != nil {
				if _, err := stderr.Write(message.Data); err != nil {
					return 0, fmt.Errorf("write command stderr: %w", err)
				}
			}
		case MessageExit:
			if inputErr := storedInputError(&inputError); inputErr != nil {
				return 0, inputErr
			}
			if reuse != nil && message.Reuse && ctx.Err() == nil {
				*reuse = true
			}
			return message.ExitCode, nil
		case MessageError:
			return 0, fmt.Errorf("guest agent: %s", message.Message)
		default:
			// Clients ignore unknown response messages so a
			// newer agent can add optional progress or capability frames.
		}
	}
}

func sendInput(reader io.Reader, encoder *Encoder, result *atomic.Pointer[error], cancel context.CancelFunc) {
	buffer := make([]byte, streamChunkSize)
	for {
		length, err := reader.Read(buffer)
		if length > 0 {
			if encodeErr := encoder.Encode(Message{Type: MessageStdin, Data: buffer[:length]}); encodeErr != nil {
				return
			}
		}
		if err == nil {
			continue
		}
		if !errors.Is(err, io.EOF) {
			errorCopy := err
			result.Store(&errorCopy)
			cancel()
		}
		_ = encoder.Encode(Message{Type: MessageStdinClose})
		return
	}
}

func storedInputError(result *atomic.Pointer[error]) error {
	if err := result.Load(); err != nil {
		return fmt.Errorf("read command stdin: %w", *err)
	}
	return nil
}
