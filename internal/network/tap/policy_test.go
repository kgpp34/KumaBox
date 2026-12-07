package tap

import (
	"testing"

	"github.com/kumabox/kumabox/internal/types"
)

func TestCompileNetworkPolicyE2BAllowDenyAndPrivateBlock(t *testing.T) {
	policy := &types.NetworkPolicy{
		DenyOut:      []string{"0.0.0.0/0"},
		AllowOut:     []string{"172.67.0.0/16"},
		BlockPrivate: true,
		AllowDNS:     true,
		EgressRules: []types.NetworkPolicyRule{
			{Action: types.PolicyActionAllow, CIDR: "10.0.1.5/32", Protocol: types.PolicyProtocolTCP, PortStart: 5432},
		},
	}
	compiled, err := compileNetworkPolicy(policy, []string{"8.8.8.8", "1.1.1.1"})
	if err != nil {
		t.Fatalf("compileNetworkPolicy() failed: %v", err)
	}
	if compiled.Empty {
		t.Fatal("expected non-empty compiled policy")
	}

	cases := []struct {
		name   string
		ip     string
		proto  types.PolicyProtocol
		port   uint16
		isFrag bool
		allow  bool
	}{
		{"allowed CIDR", "172.67.10.20", types.PolicyProtocolTCP, 443, false, true},
		{"blocked default internet", "93.184.216.34", types.PolicyProtocolTCP, 443, false, false},
		{"blocked cloud metadata SSRF", "169.254.169.254", types.PolicyProtocolTCP, 80, false, false},
		{"blocked private RFC1918", "10.0.1.6", types.PolicyProtocolTCP, 5432, false, false},
		{"allowed specific private DB port", "10.0.1.5", types.PolicyProtocolTCP, 5432, false, true},
		{"blocked other port on DB host", "10.0.1.5", types.PolicyProtocolTCP, 22, false, false},
		{"fragment cannot bypass DB port rule", "10.0.1.5", types.PolicyProtocolTCP, 5432, true, false},
		{"allowed DNS UDP 53", "8.8.8.8", types.PolicyProtocolUDP, 53, false, true},
		{"allowed DNS TCP 53", "1.1.1.1", types.PolicyProtocolTCP, 53, false, true},
		{"blocked HTTPS to DNS server", "8.8.8.8", types.PolicyProtocolTCP, 443, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := evaluateCompiled(compiled, tc.ip, tc.proto, tc.port, tc.isFrag); got != tc.allow {
				t.Fatalf("evaluate(%s %s:%d frag=%t) = %t, want %t", tc.ip, tc.proto, tc.port, tc.isFrag, got, tc.allow)
			}
		})
	}
}

func TestCompileNetworkPolicyImplicitDefaultsAndDeterministicHash(t *testing.T) {
	// BlockPrivate alone allows public internet and blocks private ranges.
	privateOnly, err := compileNetworkPolicy(&types.NetworkPolicy{BlockPrivate: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !evaluateCompiled(privateOnly, "1.1.1.1", types.PolicyProtocolTCP, 443, false) {
		t.Fatal("BlockPrivate should still allow public internet")
	}
	if evaluateCompiled(privateOnly, "169.254.169.254", types.PolicyProtocolTCP, 80, false) {
		t.Fatal("BlockPrivate must deny link-local metadata")
	}

	// AllowOut alone defaults 0.0.0.0/0 to deny (fail-closed allowlist).
	allowOnly, err := compileNetworkPolicy(&types.NetworkPolicy{AllowOut: []string{"1.1.1.1/32"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !evaluateCompiled(allowOnly, "1.1.1.1", types.PolicyProtocolTCP, 443, false) {
		t.Fatal("AllowOut host should be permitted")
	}
	if evaluateCompiled(allowOnly, "8.8.8.8", types.PolicyProtocolTCP, 443, false) {
		t.Fatal("AllowOut-only policy must deny non-listed destinations")
	}

	// Identical logical policies in different order produce identical hashes for kernel sharing.
	first, err := compileNetworkPolicy(&types.NetworkPolicy{AllowOut: []string{"1.1.1.1/32", "8.8.8.8/32"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := compileNetworkPolicy(&types.NetworkPolicy{AllowOut: []string{"8.8.8.8", "1.1.1.1"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if first.Hash != second.Hash {
		t.Fatal("equivalent policies produced different deduplication hashes")
	}
}
