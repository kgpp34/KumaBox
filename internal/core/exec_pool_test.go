package core

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/kumabox/kumabox/internal/agent"
	"github.com/kumabox/kumabox/internal/types"
	"github.com/kumabox/kumabox/internal/vmm"
)

func TestExecReuseFencesProcessAndNeverReplays(t *testing.T) {
	s, _ := newTestSandboxService(t, nil)
	s.dependencies.execPool = newExecPool(time.Minute)
	defer s.dependencies.execPool.close()
	c := s.dependencies.catalog.(*fakeCatalog)
	c.record = types.Sandbox{ID: fixedID, VMM: types.VMMCloudHypervisor, State: types.SandboxStateRunning, Generation: 4}
	r := testRuntime(t, s)
	r.observation = vmm.Observation{State: vmm.ProcessRunning, Process: vmm.Process{SandboxID: fixedID, PID: 42, Generation: 3}}
	dials := 0
	r.vsockFactory = func() io.ReadWriteCloser {
		dials++
		host, guest := net.Pipe()
		go func() {
			defer func() { _ = guest.Close() }()
			d := agent.NewDecoder(guest)
			for range 2 {
				m, err := d.Decode()
				if err != nil || !m.Reuse {
					return
				}
				if _, err := d.Decode(); err != nil {
					return
				}
				if agent.NewEncoder(guest).Encode(agent.Message{Type: agent.MessageExit, Reuse: true}) != nil {
					return
				}
			}
		}()
		return host
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	run := func() error {
		_, err := s.WithReporter(nil).Exec(ctx, fixedID.String(), types.Command{Args: []string{"true"}}, nil, nil, nil)
		return err
	}
	for range 2 {
		if err := run(); err != nil {
			t.Fatal(err)
		}
	}
	if err := run(); err == nil || dials != 1 {
		t.Fatalf("unexpected replay: %v, dials %d", err, dials)
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	r.observation.Process.StartTicks++
	if err := run(); err != nil || dials != 3 {
		t.Fatalf("identity fence: %v, dials %d", err, dials)
	}
}

func TestExecPoolExpiresAndRejectsLateReturns(t *testing.T) {
	p := newExecPool(10 * time.Millisecond)
	defer p.close()
	for _, drop := range []bool{false, true} {
		slot, _ := p.take(vmm.Process{SandboxID: fixedID})
		if slot == nil {
			t.Fatal("slot unavailable")
		}
		if drop {
			p.drop(fixedID, nil)
		}
		host, peer := net.Pipe()
		_ = peer.SetReadDeadline(time.Now().Add(time.Second))
		p.put(slot, host, true)
		_, err := peer.Read(make([]byte, 1))
		_ = peer.Close()
		if err != io.EOF {
			t.Fatalf("expected connection close, got %v", err)
		}
	}
}
