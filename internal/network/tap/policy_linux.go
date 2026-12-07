//go:build linux

package tap

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"sync"

	"github.com/cilium/ebpf"

	"github.com/kumabox/kumabox/internal/network"
	"github.com/kumabox/kumabox/internal/types"
)

var _ network.PolicyUpdater = (*Provider)(nil)

// policyLPMKey mirrors C struct policy_lpm_key in bpf/datapath.c.
type policyLPMKey struct {
	PrefixLen uint32
	PolicyID  [4]byte // big-endian policy_id
	Addr      [4]byte // network-order IPv4 address
}

type sharedPolicy struct {
	id       uint32
	refs     int
	prefixes []netip.Prefix
}

type activeSandboxPolicy struct {
	id   uint32
	hash [32]byte
}

type policyState struct {
	mu          sync.Mutex
	initialized bool
	nextID      uint32
	bySandbox   map[types.SandboxID]activeSandboxPolicy
	byHash      map[[32]byte]*sharedPolicy
}

func makePolicyLPMKey(policyID uint32, prefix netip.Prefix) policyLPMKey {
	var key policyLPMKey
	key.PrefixLen = uint32(32 + prefix.Bits()) //nolint:gosec // IPv4 prefix bits are 0..32
	binary.BigEndian.PutUint32(key.PolicyID[:], policyID)
	key.Addr = prefix.Masked().Addr().As4()
	return key
}

func (s *policyState) initLocked(d *datapath) {
	if s.initialized {
		return
	}
	s.bySandbox = make(map[types.SandboxID]activeSandboxPolicy)
	s.byHash = make(map[[32]byte]*sharedPolicy)
	var maxID uint32
	if d != nil && d.egressLPM != nil {
		var key policyLPMKey
		var val lpmPolicyVal
		iter := d.egressLPM.Iterate()
		for iter.Next(&key, &val) {
			id := binary.BigEndian.Uint32(key.PolicyID[:])
			if id > maxID {
				maxID = id
			}
		}
	}
	s.nextID = maxID + 1
	if s.nextID == 0 {
		s.nextID = 1
	}
	s.initialized = true
}

func (s *policyState) currentPolicyID(id types.SandboxID) uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bySandbox == nil {
		return 0
	}
	return s.bySandbox[id].id
}

// stagePolicy ensures compiled entries are present in egress_lpm and returns a
// policy_id ready to be referenced atomically by endpoint updates.
func (s *policyState) stagePolicy(d *datapath, compiled compiledPolicy) (uint32, error) {
	if compiled.Empty {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initLocked(d)

	if existing, ok := s.byHash[compiled.Hash]; ok {
		existing.refs++
		return existing.id, nil
	}

	policyID := s.nextID
	s.nextID++
	if s.nextID == 0 {
		s.nextID = 1
	}
	prefixes := make([]netip.Prefix, 0, len(compiled.Entries))
	for _, entry := range compiled.Entries {
		key := makePolicyLPMKey(policyID, entry.Prefix)
		if err := d.egressLPM.Update(key, entry.Value, ebpf.UpdateAny); err != nil {
			for _, written := range prefixes {
				_ = d.egressLPM.Delete(makePolicyLPMKey(policyID, written))
			}
			return 0, fmt.Errorf("install egress policy prefix %s: %w", entry.Prefix, err)
		}
		prefixes = append(prefixes, entry.Prefix)
	}
	s.byHash[compiled.Hash] = &sharedPolicy{id: policyID, refs: 1, prefixes: prefixes}
	return policyID, nil
}

// rollbackStaged releases a staged policy_id that was never committed to a sandbox.
func (s *policyState) rollbackStaged(d *datapath, hash [32]byte, policyID uint32) {
	if policyID == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.decrementHashLocked(d, hash)
}

// commitSandbox binds sandboxID to the newly staged policy_id and garbage-collects
// any superseded policy_id once its reference count reaches zero.
func (s *policyState) commitSandbox(d *datapath, sandboxID types.SandboxID, hash [32]byte, policyID uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initLocked(d)
	prev, hadPrev := s.bySandbox[sandboxID]
	if policyID == 0 {
		delete(s.bySandbox, sandboxID)
	} else {
		s.bySandbox[sandboxID] = activeSandboxPolicy{id: policyID, hash: hash}
	}
	if hadPrev {
		s.decrementHashLocked(d, prev.hash)
	}
}

// releaseSandbox detaches sandboxID from its active policy and deletes unused
// LPM entries once no sandbox references that policy_id.
func (s *policyState) releaseSandbox(d *datapath, sandboxID types.SandboxID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bySandbox == nil {
		return
	}
	prev, ok := s.bySandbox[sandboxID]
	if !ok {
		return
	}
	delete(s.bySandbox, sandboxID)
	s.decrementHashLocked(d, prev.hash)
}

func (s *policyState) decrementHashLocked(d *datapath, hash [32]byte) {
	entry, ok := s.byHash[hash]
	if !ok {
		return
	}
	entry.refs--
	if entry.refs > 0 {
		return
	}
	delete(s.byHash, hash)
	if d == nil || d.egressLPM == nil {
		return
	}
	for _, prefix := range entry.prefixes {
		_ = d.egressLPM.Delete(makePolicyLPMKey(entry.id, prefix))
	}
}

// SetPolicy atomically updates per-sandbox L3/L4 egress rules on every live or
// prepared TAP belonging to sandboxID without dropping valid in-flight packets.
func (p *Provider) SetPolicy(ctx context.Context, id types.SandboxID, expected []types.NetworkInterface, policy *types.NetworkPolicy) error {
	compiled, err := compileNetworkPolicy(policy, p.options.DNSServers)
	if err != nil {
		return err
	}
	if len(expected) == 0 {
		return nil
	}
	d, release, err := p.dataPlane(ctx)
	if err != nil {
		return err
	}
	defer release()

	policyID, err := p.policies.stagePolicy(d, compiled)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			p.policies.rollbackStaged(d, compiled.Hash, policyID)
		}
	}()

	for _, device := range expected {
		link, err := p.ownedLink(lease{Sandbox: id, Interface: device})
		if err != nil {
			return err
		}
		key := uint32(link.Attrs().Index) //nolint:gosec // kernel interface index
		var current endpoint
		enabled := true
		if err := d.endpoints.Lookup(key, &current); err == nil {
			enabled = current.Enabled != 0
		} else if !errors.Is(err, ebpf.ErrKeyNotExist) {
			return err
		}
		value, err := p.endpoint(device, enabled, policyID)
		if err != nil {
			return err
		}
		if err := d.endpoints.Update(key, value, ebpf.UpdateAny); err != nil {
			return err
		}
	}
	p.policies.commitSandbox(d, id, compiled.Hash, policyID)
	committed = true
	return nil
}
