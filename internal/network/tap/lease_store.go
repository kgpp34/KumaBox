package tap

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"

	"github.com/kumabox/kumabox/internal/metadata"
	"github.com/kumabox/kumabox/internal/network"
	"github.com/kumabox/kumabox/internal/types"
)

const (
	collectionLeases        metadata.Collection = "ebpf_leases"
	collectionSandboxLeases metadata.Collection = "ebpf_sandbox_leases"
)

// Collections declares the metadata store collections owned by eBPF IPAM leases.
func Collections() []metadata.Collection {
	return []metadata.Collection{collectionLeases, collectionSandboxLeases}
}

func sandboxLeaseKey(id types.SandboxID, index int) string {
	return id.String() + "/" + strconv.Itoa(index)
}

func decodeLease(raw []byte, expectedAddress string) (lease, error) {
	var item lease
	if err := json.Unmarshal(raw, &item); err != nil {
		return lease{}, fmt.Errorf("read eBPF address reservation: %w", err)
	}
	if _, err := types.ParseSandboxID(item.Sandbox.String()); err != nil {
		return lease{}, err
	}
	if err := item.Interface.Validate(); err != nil {
		return lease{}, err
	}
	if item.Interface.AddressMode != types.AddressModeFixed || item.Interface.Network != "ebpf" {
		return lease{}, errors.New("invalid eBPF allocation contract")
	}
	if expectedAddress != "" && item.Interface.HostAddress != expectedAddress {
		return lease{}, errors.New("eBPF reservation key differs from its address")
	}
	return item, nil
}

func encodeLease(item lease) ([]byte, error) {
	raw, err := json.Marshal(item)
	if err != nil {
		return nil, fmt.Errorf("encode eBPF address reservation: %w", err)
	}
	return raw, nil
}

func (p *Provider) readIndexedLease(ctx context.Context, id types.SandboxID, index int) (lease, error) {
	if p.options.Store == nil {
		return p.readLease(p.indexPath(id, index))
	}
	var item lease
	found := false
	err := p.options.Store.View(ctx, func(tx metadata.Reader) error {
		raw, ok, err := tx.Get(ctx, collectionSandboxLeases, sandboxLeaseKey(id, index))
		if err != nil || !ok {
			return err
		}
		parsed, err := decodeLease(raw, "")
		if err != nil {
			return err
		}
		item, found = parsed, true
		return nil
	})
	if err != nil {
		return lease{}, err
	}
	if !found {
		return lease{}, os.ErrNotExist
	}
	return item, nil
}

// migrateFileLeases imports any legacy file-backed reservations into SQLite
// once at startup so upgrades from file-backed state remain lossless.
func (p *Provider) migrateFileLeases(ctx context.Context) error {
	entries, err := os.ReadDir(p.addressDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var legacy []lease
	var legacyPaths []string
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		path := filepath.Join(p.addressDir(), entry.Name())
		item, err := p.readLease(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		legacy = append(legacy, item)
		legacyPaths = append(legacyPaths, path)
	}
	if len(legacy) == 0 {
		return nil
	}
	if err := p.options.Store.Update(ctx, func(tx metadata.Writer) error {
		for _, item := range legacy {
			_, exists, err := tx.Get(ctx, collectionLeases, item.Interface.HostAddress)
			if err != nil {
				return err
			}
			if exists {
				continue
			}
			raw, err := encodeLease(item)
			if err != nil {
				return err
			}
			if err := tx.Put(ctx, collectionLeases, item.Interface.HostAddress, raw); err != nil {
				return err
			}
			if item.ReuseAfter.IsZero() {
				if err := tx.Put(ctx, collectionSandboxLeases, sandboxLeaseKey(item.Sandbox, item.Interface.Index), raw); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for i, path := range legacyPaths {
		_ = os.Remove(path)
		if legacy[i].ReuseAfter.IsZero() {
			_ = os.Remove(p.indexPath(legacy[i].Sandbox, legacy[i].Interface.Index))
		}
	}
	return nil
}

func (p *Provider) loadExistingStoreLease(ctx context.Context, tx metadata.Reader, id types.SandboxID, spec network.AddSpec) (lease, bool, error) {
	raw, ok, err := tx.Get(ctx, collectionSandboxLeases, sandboxLeaseKey(id, spec.Index))
	if err != nil || !ok {
		return lease{}, false, err
	}
	prior, err := decodeLease(raw, "")
	if err != nil {
		return lease{}, false, err
	}
	if prior.Sandbox != id || prior.Interface.Index != spec.Index {
		return lease{}, false, errors.New("eBPF lease index ownership mismatch")
	}
	if spec.Existing != nil && (prior.Interface.HostAddress != spec.Existing.HostAddress || prior.Interface.TAP != spec.Existing.TAP) {
		return lease{}, false, errors.New("persisted eBPF host address differs from lease")
	}
	addrRaw, addrOK, err := tx.Get(ctx, collectionLeases, prior.Interface.HostAddress)
	if err != nil {
		return lease{}, false, err
	}
	if !addrOK {
		return lease{}, false, os.ErrNotExist
	}
	address, err := decodeLease(addrRaw, prior.Interface.HostAddress)
	if err != nil {
		return lease{}, false, err
	}
	if address.Sandbox != id || address.Interface.Index != spec.Index || address.Epoch != prior.Epoch || address.Interface.TAP != prior.Interface.TAP {
		return lease{}, false, errors.New("eBPF address ownership differs from sandbox index")
	}
	if !address.ReuseAfter.IsZero() {
		return lease{}, false, errors.New("sandbox index points to a retired eBPF address")
	}
	return prior, true, nil
}

func (p *Provider) reserveWithStore(ctx context.Context, id types.SandboxID, spec network.AddSpec, bind func() (tapBinding, error)) (lease, error) {
	if _, err := types.ParseSandboxID(id.String()); err != nil {
		return lease{}, err
	}
	if spec.DHCP {
		return lease{}, errors.New("eBPF TAP networking requires fixed guest addressing")
	}
	if err := p.RecoverLeases(ctx); err != nil {
		return lease{}, err
	}
	mac, ipv4, err := guestIdentity(spec.Index)
	if err != nil {
		return lease{}, err
	}
	name := p.tapName(id, spec.Index)
	if spec.Existing != nil {
		existing := spec.Existing
		if existing.Index != spec.Index || existing.MAC != mac || existing.IPv4 == nil || *existing.IPv4 != *ipv4 || existing.AddressMode != types.AddressModeFixed || existing.Network != "ebpf" {
			return lease{}, errors.New("eBPF recovery must preserve the fixed network contract")
		}
	}
	queues := network.ResolveQueues(spec.Queues, 1)
	if queues < 2 || queues%2 != 0 {
		return lease{}, errors.New("TAP queue count must be even and at least two")
	}

	// Fast read-only check avoids borrowing a pooled TAP when this slot is already reserved.
	var foundExisting lease
	hasExisting := false
	if err := p.options.Store.View(ctx, func(tx metadata.Reader) error {
		prior, ok, err := p.loadExistingStoreLease(ctx, tx, id, spec)
		if err != nil || !ok {
			return err
		}
		foundExisting, hasExisting = prior, true
		return nil
	}); err != nil {
		return lease{}, err
	}
	if hasExisting {
		return foundExisting, nil
	}

	item := lease{Sandbox: id, Interface: types.NetworkInterface{
		Index: spec.Index, Name: "eth" + strconv.Itoa(spec.Index), TAP: name, MAC: mac,
		Queues: queues, QueueSize: network.DefaultQueueSize, Network: "ebpf",
		IPv4: ipv4, AddressMode: types.AddressModeFixed,
	}}
	switch {
	case spec.Existing != nil:
		if spec.Existing.TAP != name {
			return lease{}, errors.New("pooled TAP recovery requires its durable address reservation")
		}
		item.Interface = *spec.Existing
	case bind != nil:
		binding, err := bind()
		if err != nil {
			return lease{}, err
		}
		item.Interface.TAP, item.Epoch = binding.name, binding.epoch
	}

	base := binary.BigEndian.Uint32(p.pool.Addr().AsSlice())
	count := uint32(1) << (32 - p.pool.Bits())
	digest := sha256.Sum256([]byte(id.String() + "/" + strconv.Itoa(spec.Index)))
	start := binary.BigEndian.Uint32(digest[:4]) % (count - 2)

	var committed lease
	if err := p.options.Store.Update(ctx, func(tx metadata.Writer) error {
		if prior, ok, err := p.loadExistingStoreLease(ctx, tx, id, spec); err != nil {
			return err
		} else if ok {
			committed = prior
			return nil
		}
		attempts := count - 2
		if spec.Existing != nil {
			attempts = 1
		}
		for attempt := uint32(0); attempt < attempts; attempt++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			candidate := item
			if spec.Existing == nil {
				address := base + 1 + (start+attempt)%(count-2)
				var raw [4]byte
				binary.BigEndian.PutUint32(raw[:], address)
				candidate.Interface.HostAddress = netip.AddrFrom4(raw).String()
			}
			if err := candidate.Interface.Validate(); err != nil {
				return err
			}
			host, err := netip.ParseAddr(candidate.Interface.HostAddress)
			if err != nil || !p.pool.Contains(host) {
				return errors.New("recovery address is outside eBPF subnet")
			}
			rawPrior, exists, err := tx.Get(ctx, collectionLeases, candidate.Interface.HostAddress)
			if err != nil {
				return err
			}
			if exists {
				prior, err := decodeLease(rawPrior, candidate.Interface.HostAddress)
				if err != nil {
					return err
				}
				if !prior.ReuseAfter.IsZero() {
					if p.now().Before(prior.ReuseAfter) {
						if spec.Existing != nil {
							return errors.New("persisted host address is still cooling down")
						}
						continue
					}
				} else {
					if prior.Sandbox != id || prior.Interface.Index != spec.Index {
						if spec.Existing != nil {
							return errors.New("recovery address is already reserved")
						}
						continue
					}
					candidate = prior
				}
			}
			encoded, err := encodeLease(candidate)
			if err != nil {
				return err
			}
			if err := tx.Put(ctx, collectionLeases, candidate.Interface.HostAddress, encoded); err != nil {
				return err
			}
			if err := tx.Put(ctx, collectionSandboxLeases, sandboxLeaseKey(id, spec.Index), encoded); err != nil {
				return err
			}
			committed = candidate
			return nil
		}
		return errors.New("eBPF host address pool is exhausted")
	}); err != nil {
		return lease{}, err
	}
	return committed, nil
}

func (p *Provider) retireLeaseStore(ctx context.Context, item lease) error {
	return p.options.Store.Update(ctx, func(tx metadata.Writer) error {
		raw, exists, err := tx.Get(ctx, collectionLeases, item.Interface.HostAddress)
		if err != nil {
			return err
		}
		if !exists {
			return os.ErrNotExist
		}
		prior, err := decodeLease(raw, item.Interface.HostAddress)
		if err != nil {
			return err
		}
		if prior.Sandbox != item.Sandbox || prior.Interface.Index != item.Interface.Index || prior.Epoch != item.Epoch || prior.Interface.TAP != item.Interface.TAP {
			return errors.New("refuse to retire another endpoint owner's address")
		}
		retired := item
		retired.ReuseAfter = p.now().UTC().Add(p.options.ReuseDelay)
		encoded, err := encodeLease(retired)
		if err != nil {
			return err
		}
		if err := tx.Delete(ctx, collectionSandboxLeases, sandboxLeaseKey(item.Sandbox, item.Interface.Index)); err != nil {
			return err
		}
		return tx.Put(ctx, collectionLeases, item.Interface.HostAddress, encoded)
	})
}

func (p *Provider) indexedLeasesStore(ctx context.Context, id types.SandboxID) ([]lease, error) {
	if _, err := types.ParseSandboxID(id.String()); err != nil {
		return nil, err
	}
	var result []lease
	err := p.options.Store.View(ctx, func(tx metadata.Reader) error {
		for index := range types.MaxSandboxNICs {
			raw, ok, err := tx.Get(ctx, collectionSandboxLeases, sandboxLeaseKey(id, index))
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			item, err := decodeLease(raw, "")
			if err != nil {
				return err
			}
			if item.Sandbox != id {
				return errors.New("eBPF indexed lease has another owner")
			}
			addrRaw, addrOK, err := tx.Get(ctx, collectionLeases, item.Interface.HostAddress)
			if err != nil {
				return err
			}
			if !addrOK {
				return os.ErrNotExist
			}
			current, err := decodeLease(addrRaw, item.Interface.HostAddress)
			if err != nil {
				return err
			}
			if current.Sandbox != id || current.Interface.Index != item.Interface.Index || current.Epoch != item.Epoch || current.Interface.TAP != item.Interface.TAP || !current.ReuseAfter.IsZero() {
				return errors.New("eBPF indexed address ownership mismatch")
			}
			result = append(result, current)
		}
		return nil
	})
	return result, err
}

func (p *Provider) scanLeasesStore(ctx context.Context) ([]lease, error) {
	var result []lease
	err := p.options.Store.View(ctx, func(tx metadata.Reader) error {
		return tx.Scan(ctx, collectionLeases, func(key string, raw []byte) error {
			item, err := decodeLease(raw, key)
			if err != nil {
				return err
			}
			if !item.ReuseAfter.IsZero() {
				return nil
			}
			result = append(result, item)
			return nil
		})
	})
	return result, err
}
