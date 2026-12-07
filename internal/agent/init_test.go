package agent

import (
	"bytes"
	"errors"
	"net"
	"strings"
	"testing"
)

func TestInitGuestExchangesSingleCombinedFrame(t *testing.T) {
	host, guest := net.Pipe()
	t.Cleanup(func() { _ = host.Close(); _ = guest.Close() })
	done := make(chan error, 1)
	go func() {
		message, err := NewDecoder(guest).Decode()
		if err != nil {
			done <- err
			return
		}
		if message.Type != MessageInitGuest || len(message.Data) != reseedEntropyBytes ||
			!message.RegenMachineID || !message.SkipMachineIDSync ||
			message.Network == nil || message.Network.Hostname != "clone-box" {
			done <- errors.New("combined init frame was malformed")
			return
		}
		done <- NewEncoder(guest).Encode(Message{Type: MessageExit})
	}()
	reseedErr, err := InitGuest(t.Context(), host, bytes.Repeat([]byte{9}, reseedEntropyBytes), ReseedOptions{
		RegenerateMachineID: true, SkipMachineIDSync: true,
	}, testNetworkConfig())
	if err != nil || reseedErr != nil {
		t.Fatalf("InitGuest() = (%v, %v), want (nil, nil)", reseedErr, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestInitGuestReportsNonFatalReseedFailure(t *testing.T) {
	host, guest := net.Pipe()
	t.Cleanup(func() { _ = host.Close(); _ = guest.Close() })
	go func() {
		_, _ = NewDecoder(guest).Decode()
		_ = NewEncoder(guest).Encode(Message{Type: MessageExit, Code: CodeReseedFailed, Message: "entropy ioctl failed"})
	}()
	reseedErr, err := InitGuest(t.Context(), host, bytes.Repeat([]byte{9}, reseedEntropyBytes), ReseedOptions{RegenerateMachineID: true}, testNetworkConfig())
	if err != nil {
		t.Fatalf("unexpected fatal error: %v", err)
	}
	if reseedErr == nil || !strings.Contains(reseedErr.Error(), "entropy ioctl failed") {
		t.Fatalf("reseedErr = %v, want entropy failure", reseedErr)
	}
}

func TestInitGuestIdentifiesOldAgent(t *testing.T) {
	host, guest := net.Pipe()
	t.Cleanup(func() { _ = host.Close(); _ = guest.Close() })
	go func() {
		_, _ = NewDecoder(guest).Decode()
		_ = NewEncoder(guest).Encode(Message{Type: MessageError, Message: `expected first frame type "exec", got "init_guest"`})
	}()
	_, err := InitGuest(t.Context(), host, bytes.Repeat([]byte{9}, reseedEntropyBytes), ReseedOptions{RegenerateMachineID: true}, testNetworkConfig())
	if !errors.Is(err, ErrInitGuestUnsupported) {
		t.Fatalf("old agent response = %v, want ErrInitGuestUnsupported", err)
	}
}

func TestInitGuestRejectsInvalidInputsBeforeSending(t *testing.T) {
	host, guest := net.Pipe()
	t.Cleanup(func() { _ = host.Close(); _ = guest.Close() })
	if _, err := InitGuest(t.Context(), host, []byte("short"), ReseedOptions{}, testNetworkConfig()); err == nil {
		t.Fatal("accepted short entropy")
	}
	invalid := testNetworkConfig()
	invalid.Hostname = "bad'host"
	if _, err := InitGuest(t.Context(), host, bytes.Repeat([]byte{1}, reseedEntropyBytes), ReseedOptions{}, invalid); err == nil {
		t.Fatal("accepted invalid network config")
	}
}
