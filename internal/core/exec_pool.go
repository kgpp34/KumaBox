package core

import (
	"context"
	"io"
	"sync"
	"time"

	"github.com/kumabox/kumabox/internal/agent"
	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/types"
	"github.com/kumabox/kumabox/internal/vmm"
)

// One exclusive slot per sandbox. A different slot pointer fences a late
// expiry or return after a stop, snapshot or a change in process identity.
type execPool struct {
	mu    sync.Mutex
	ttl   time.Duration
	slots map[types.SandboxID]*execSlot
}

type execSlot struct {
	process vmm.Process
	idle    io.ReadWriteCloser
	timer   *time.Timer
}

func newExecPool(ttl time.Duration) *execPool {
	if ttl <= 0 {
		return nil
	}
	return &execPool{ttl: ttl, slots: make(map[types.SandboxID]*execSlot)}
}

func (p *execPool) take(process vmm.Process) (*execSlot, io.ReadWriteCloser) {
	p.mu.Lock()
	id := process.SandboxID
	prev := p.slots[id]
	if p.slots == nil || (prev == nil && len(p.slots) >= 256) || (prev != nil && prev.idle == nil) {
		p.mu.Unlock()
		return nil, nil
	}
	next := &execSlot{process: process}
	p.slots[id] = next
	p.mu.Unlock()
	if prev == nil {
		return next, nil
	}
	prev.timer.Stop()
	if prev.process != process {
		_ = prev.idle.Close()
		return next, nil
	}
	return next, prev.idle
}

func (p *execPool) put(slot *execSlot, conn io.ReadWriteCloser, keep bool) {
	id := slot.process.SandboxID
	p.mu.Lock()
	if p.slots[id] == slot {
		if keep {
			slot.idle = conn
			slot.timer = time.AfterFunc(p.ttl, func() { p.drop(id, slot) })
			p.mu.Unlock()
			return
		}
		delete(p.slots, id)
	}
	p.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

func (p *execPool) drop(id types.SandboxID, expected *execSlot) {
	if p == nil {
		return
	}
	p.mu.Lock()
	slot := p.slots[id]
	if slot == nil || expected != nil && expected != slot {
		p.mu.Unlock()
		return
	}
	delete(p.slots, id)
	p.mu.Unlock()
	closeIdle(slot)
}

func closeIdle(slot *execSlot) {
	if slot.idle != nil {
		slot.timer.Stop()
		_ = slot.idle.Close()
	}
}

func (p *execPool) close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	slots := p.slots
	p.slots = nil
	p.mu.Unlock()
	for _, slot := range slots {
		closeIdle(slot)
	}
}

func (s *SandboxService) execWithoutInput(ctx context.Context, ref string, command types.Command, stdout, stderr io.Writer) (int, error) {
	const operation = "execute sandbox command"
	backend, process, err := s.locateRunning(ctx, ref, operation)
	if err != nil {
		return 0, err
	}
	p := s.dependencies.execPool
	slot, conn := p.take(process)
	keep := false
	if slot != nil {
		defer func() { p.put(slot, conn, keep) }()
	}
	if conn == nil {
		conn, err = backend.DialVsock(ctx, process, agent.Port)
		if err != nil {
			return 0, errdefs.WithContext(err, errdefs.ContextInfo{Operation: operation, Entity: ref, Phase: "connect guest agent", Action: "inspect the guest agent"})
		}
	}
	var code int
	if slot == nil {
		defer func() { _ = conn.Close() }()
		code, err = agent.Run(ctx, conn, command, nil, stdout, stderr)
	} else {
		code, keep, err = agent.RunReusable(ctx, conn, command, stdout, stderr)
	}
	// No retry: the guest may already have executed a side effect.
	return code, guestOperationError(err, ref, operation)
}
