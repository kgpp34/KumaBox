//go:build linux

package tap

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"

	"github.com/cilium/ebpf"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kumabox/kumabox/internal/types"
)

//go:generate sh -c "clang -O2 -g -target bpfel -I/usr/include/$(uname -m)-linux-gnu -c bpf/datapath.c -o bpf/datapath_bpfel.o"

//go:embed bpf/datapath_bpfel.o
var datapathObject []byte

// endpoint mirrors the C map value. Addresses are byte arrays so the ABI is
// independent of host endianness; keys, Enabled, and PolicyID use native byte order.
type endpoint struct {
	Guest, Host, Gateway, Pool, Mask [4]byte
	Enabled                          uint32
	PolicyID                         uint32
	GuestMAC, HostMAC                [6]byte
}

type datapath struct {
	endpoints       *ebpf.Map
	egressLPM       *ebpf.Map
	ingress, egress *ebpf.Program
}

// datapathState owns one descriptor set per Provider. Borrowers hold a read
// lock through their final map/program access; Close takes the write lock.
// Initialization runs outside that lock so waiting requests can cancel and a
// failed first attempt remains retryable. The opening channel also lets Close
// wait for an initializer without holding the lock it needs to publish.
type datapathState struct {
	mu        sync.RWMutex
	current   *datapath
	opening   chan struct{}
	closed    bool
	closeOnce sync.Once
	closeErr  error
}

func (s *datapathState) acquire(ctx context.Context, open func(context.Context) (*datapath, error)) (*datapath, func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		s.mu.RLock()
		if s.closed {
			s.mu.RUnlock()
			return nil, nil, os.ErrClosed
		}
		if s.current != nil {
			return s.current, s.mu.RUnlock, nil
		}
		opening := s.opening
		s.mu.RUnlock()
		if opening != nil {
			select {
			case <-opening:
				continue
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		s.mu.Lock()
		if s.closed || s.current != nil || s.opening != nil {
			s.mu.Unlock()
			continue
		}
		opening = make(chan struct{})
		s.opening = opening
		s.mu.Unlock()

		d, err := open(ctx)
		s.mu.Lock()
		if err == nil {
			s.current = d
		}
		s.opening = nil
		close(opening)
		s.mu.Unlock()
		if err != nil {
			return nil, nil, err
		}
	}
}

func (s *datapathState) close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		opening := s.opening
		s.mu.Unlock()
		if opening != nil {
			<-opening
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.current != nil {
			s.closeErr = s.current.close()
			s.current = nil
		}
	})
	return s.closeErr
}

func (d *datapath) close() error {
	return errors.Join(d.endpoints.Close(), d.egressLPM.Close(), d.ingress.Close(), d.egress.Close())
}

// openDatapath is called under the installation lock. Pins keep shared programs
// alive after CLI exit. A schema directory prevents reusing incompatible maps.
func (p *Provider) openDatapath() (*datapath, error) {
	directory := filepath.Join(p.options.PinDir, "v2")
	var fs unix.Statfs_t
	if err := unix.Statfs(filepath.Dir(p.options.PinDir), &fs); err != nil {
		return nil, fmt.Errorf("find bpffs mount: %w", err)
	}
	if fs.Type != unix.BPF_FS_MAGIC {
		return nil, errors.New("eBPF pin directory must be on bpffs")
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, err
	}
	revision := sha256.Sum256(datapathObject)
	programDir := filepath.Join(directory, fmt.Sprintf("%x", revision[:8]))
	mapPath := filepath.Join(directory, "endpoints")
	lpmPath := filepath.Join(directory, "egress_lpm")
	mapping, err := ebpf.LoadPinnedMap(mapPath, nil)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	lpmMap, lpmErr := ebpf.LoadPinnedMap(lpmPath, nil)
	if lpmErr != nil && !errors.Is(lpmErr, os.ErrNotExist) {
		if mapping != nil {
			_ = mapping.Close()
		}
		return nil, lpmErr
	}
	if mapping != nil && lpmMap != nil {
		ingress, inErr := ebpf.LoadPinnedProgram(filepath.Join(programDir, "from_guest"), nil)
		if inErr == nil {
			egress, outErr := ebpf.LoadPinnedProgram(filepath.Join(programDir, "to_guest"), nil)
			if outErr == nil {
				return &datapath{mapping, lpmMap, ingress, egress}, nil
			}
			_ = ingress.Close()
			if !errors.Is(outErr, os.ErrNotExist) {
				return nil, errors.Join(outErr, mapping.Close(), lpmMap.Close())
			}
		} else if !errors.Is(inErr, os.ErrNotExist) {
			return nil, errors.Join(inErr, mapping.Close(), lpmMap.Close())
		}
	}
	if mapping != nil {
		defer mapping.Close() //nolint:errcheck // collection replacements clone this descriptor
	}
	if lpmMap != nil {
		defer lpmMap.Close() //nolint:errcheck // collection replacements clone this descriptor
	}
	spec, err := ebpf.LoadCollectionSpecFromReader(bytes.NewReader(datapathObject))
	if err != nil {
		return nil, err
	}
	options := ebpf.CollectionOptions{}
	if mapping != nil || lpmMap != nil {
		options.MapReplacements = make(map[string]*ebpf.Map, 2)
		if mapping != nil {
			options.MapReplacements["endpoints"] = mapping
		}
		if lpmMap != nil {
			options.MapReplacements["egress_lpm"] = lpmMap
		}
	}
	objects, err := ebpf.NewCollectionWithOptions(spec, options)
	if err != nil {
		return nil, fmt.Errorf("load TAP data plane: %w", err)
	}
	defer objects.Close()
	// Program revisions share the schema-compatible maps. A new binary
	// loads its own programs; Verify/Recover replaces old TAP filters safely.
	if err := os.MkdirAll(programDir, 0o700); err != nil {
		return nil, err
	}
	for _, name := range []string{"from_guest", "to_guest"} {
		path := filepath.Join(programDir, name)
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err := objects.Programs[name].Pin(path); err != nil {
			return nil, err
		}
	}
	if mapping == nil {
		if err := objects.Maps["endpoints"].Pin(mapPath); err != nil {
			return nil, err
		}
	}
	if lpmMap == nil {
		if err := objects.Maps["egress_lpm"].Pin(lpmPath); err != nil {
			return nil, err
		}
	}
	clonedEndpoints, err := objects.Maps["endpoints"].Clone()
	if err != nil {
		return nil, err
	}
	clonedLPM, err := objects.Maps["egress_lpm"].Clone()
	if err != nil {
		return nil, errors.Join(err, clonedEndpoints.Close())
	}
	ingress, err := objects.Programs["from_guest"].Clone()
	if err != nil {
		return nil, errors.Join(err, clonedEndpoints.Close(), clonedLPM.Close())
	}
	egress, err := objects.Programs["to_guest"].Clone()
	if err != nil {
		return nil, errors.Join(err, clonedEndpoints.Close(), clonedLPM.Close(), ingress.Close())
	}
	return &datapath{clonedEndpoints, clonedLPM, ingress, egress}, nil
}

func (p *Provider) endpoint(item types.NetworkInterface, enabled bool, policyID uint32) (endpoint, error) {
	var result endpoint
	if err := item.Validate(); err != nil {
		return result, err
	}
	if item.AddressMode != types.AddressModeFixed {
		return result, errors.New("TAP endpoint requires fixed addressing")
	}
	if item.Index >= types.MaxSandboxNICs {
		return result, errors.New("fixed NIC slot exceeds the supported layout")
	}
	copy(result.Guest[:], net.ParseIP(item.IPv4.Address).To4())
	copy(result.Host[:], net.ParseIP(item.HostAddress).To4())
	copy(result.Pool[:], p.pool.Addr().AsSlice())
	copy(result.Mask[:], net.CIDRMask(p.pool.Bits(), 32))
	// Each slot has a local host gateway, even when it has no default route.
	result.Gateway = [4]byte{169, 254, 240, byte(item.Index*4 + 1)} //nolint:gosec // bounded NIC slot maps inside one /24
	mac, _ := net.ParseMAC(item.MAC)
	copy(result.GuestMAC[:], mac)
	result.HostMAC = [6]byte{2, 0x4b, 0x42, 0, byte(item.Index), 1} //nolint:gosec // NIC slot is below MaxSandboxNICs
	if enabled {
		result.Enabled = 1
	}
	result.PolicyID = policyID
	return result, nil
}

func attachFilters(link netlink.Link, d *datapath) error {
	qdisc := &netlink.Clsact{QdiscAttrs: netlink.QdiscAttrs{LinkIndex: link.Attrs().Index, Handle: netlink.MakeHandle(0xffff, 0), Parent: netlink.HANDLE_CLSACT}}
	if err := netlink.QdiscAdd(qdisc); err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	for _, direction := range []struct {
		parent  uint32
		program *ebpf.Program
		name    string
	}{
		{netlink.HANDLE_MIN_INGRESS, d.ingress, "kb_from_guest"}, {netlink.HANDLE_MIN_EGRESS, d.egress, "kb_to_guest"},
	} {
		filter := &netlink.BpfFilter{FilterAttrs: netlink.FilterAttrs{
			LinkIndex: link.Attrs().Index, Parent: direction.parent, Handle: 1, Priority: 1, Protocol: unix.ETH_P_ALL,
		}, Fd: direction.program.FD(), Name: direction.name, DirectAction: true}
		if err := netlink.FilterReplace(filter); err != nil {
			return fmt.Errorf("attach %s: %w", direction.name, err)
		}
	}
	return nil
}
