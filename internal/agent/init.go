package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ErrInitGuestUnsupported means the guest agent predates the combined
// initialization frame. Callers should fall back to separate reseed and
// configure_network requests.
var ErrInitGuestUnsupported = errors.New("guest agent does not support combined initialization")

// InitGuest performs guest reseed and network configuration in one round-trip
// over an already connected transport. A non-nil reseedErr with a nil err means
// network configuration succeeded while reseed reported a non-fatal failure.
func InitGuest(ctx context.Context, connection io.ReadWriteCloser, entropy []byte, options ReseedOptions, configuration NetworkConfig) (reseedErr, err error) {
	if len(entropy) != reseedEntropyBytes {
		return nil, fmt.Errorf("reseed needs %d entropy bytes", reseedEntropyBytes)
	}
	if err := configuration.Validate(); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
	defer stop()
	if err := NewEncoder(connection).Encode(Message{
		Type:              MessageInitGuest,
		Data:              entropy,
		RegenMachineID:    options.RegenerateMachineID,
		SkipMachineIDSync: options.SkipMachineIDSync,
		Network:           &configuration,
	}); err != nil {
		return nil, fmt.Errorf("send guest initialization: %w", err)
	}
	response, err := NewDecoder(connection).Decode()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("read guest initialization response: %w", err)
	}
	switch response.Type {
	case MessageExit:
		if response.ExitCode != 0 {
			return nil, fmt.Errorf("guest initialization exited with status %d", response.ExitCode)
		}
		if response.Code == CodeReseedFailed {
			return fmt.Errorf("guest agent: %s", response.Message), nil
		}
		return nil, nil
	case MessageError:
		if strings.HasPrefix(response.Message, "expected first frame type ") {
			return nil, ErrInitGuestUnsupported
		}
		return nil, fmt.Errorf("guest agent: %s", response.Message)
	default:
		return nil, fmt.Errorf("unexpected guest initialization response %q", response.Type)
	}
}
