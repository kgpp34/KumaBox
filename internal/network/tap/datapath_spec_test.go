//go:build linux

package tap

import (
	"bytes"
	"testing"
	"unsafe"

	"github.com/cilium/ebpf"
)

func TestDatapathELFMatchesGoABI(t *testing.T) {
	spec, err := ebpf.LoadCollectionSpecFromReader(bytes.NewReader(datapathObject))
	if err != nil {
		t.Fatalf("LoadCollectionSpecFromReader() failed: %v", err)
	}
	for _, prog := range []string{"from_guest", "to_guest"} {
		if spec.Programs[prog] == nil {
			t.Fatalf("missing BPF program %q in datapath_bpfel.o", prog)
		}
	}
	endpointsMap := spec.Maps["endpoints"]
	if endpointsMap == nil {
		t.Fatal("missing endpoints map in datapath_bpfel.o")
	}
	if endpointsMap.KeySize != 4 || endpointsMap.ValueSize != uint32(unsafe.Sizeof(endpoint{})) {
		t.Fatalf("endpoints map key/val size = %d/%d, want 4/%d",
			endpointsMap.KeySize, endpointsMap.ValueSize, unsafe.Sizeof(endpoint{}))
	}
	lpmMap := spec.Maps["egress_lpm"]
	if lpmMap == nil {
		t.Fatal("missing egress_lpm map in datapath_bpfel.o")
	}
	if lpmMap.Type != ebpf.LPMTrie {
		t.Fatalf("egress_lpm type = %v, want LPMTrie", lpmMap.Type)
	}
	if lpmMap.KeySize != uint32(unsafe.Sizeof(policyLPMKey{})) || lpmMap.ValueSize != uint32(unsafe.Sizeof(lpmPolicyVal{})) {
		t.Fatalf("egress_lpm key/val size = %d/%d, want %d/%d",
			lpmMap.KeySize, lpmMap.ValueSize, unsafe.Sizeof(policyLPMKey{}), unsafe.Sizeof(lpmPolicyVal{}))
	}
}
