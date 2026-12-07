package types

import "testing"

func TestNetworkPolicyValidationAndRuleParsing(t *testing.T) {
	valid := &NetworkPolicy{
		AllowOut:     []string{"172.67.0.0/16", "1.1.1.1"},
		DenyOut:      []string{"0.0.0.0/0"},
		BlockPrivate: true,
		AllowDNS:     true,
		EgressRules: []NetworkPolicyRule{
			{Action: PolicyActionAllow, CIDR: "10.0.1.5/32", Protocol: PolicyProtocolTCP, PortStart: 5432},
		},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid policy rejected: %v", err)
	}
	if valid.IsEmpty() {
		t.Fatal("non-empty policy reported IsEmpty")
	}

	// Conflicting exact CIDR in allow_out and deny_out must fail.
	conflict := &NetworkPolicy{
		AllowOut: []string{"10.0.0.0/8"},
		DenyOut:  []string{"10.0.0.1/8"},
	}
	if err := conflict.Validate(); err == nil {
		t.Fatal("accepted conflicting allow_out and deny_out for same CIDR")
	}

	// Ports on non-TCP/UDP protocols must fail.
	badProto := &NetworkPolicy{
		EgressRules: []NetworkPolicyRule{
			{Action: PolicyActionAllow, CIDR: "0.0.0.0/0", Protocol: PolicyProtocolICMP, PortStart: 80},
		},
	}
	if err := badProto.Validate(); err == nil {
		t.Fatal("accepted port rule on ICMP")
	}

	rule, err := ParseNetworkPolicyRule("allow:1.1.1.1:tcp:8000-8080")
	if err != nil {
		t.Fatalf("ParseNetworkPolicyRule() failed: %v", err)
	}
	if rule.Action != PolicyActionAllow || rule.CIDR != "1.1.1.1/32" || rule.Protocol != PolicyProtocolTCP || rule.PortStart != 8000 || rule.PortEnd != 8080 {
		t.Fatalf("parsed rule = %+v", rule)
	}
	if _, err := ParseNetworkPolicyRule("allow:2001:db8::/32"); err == nil {
		t.Fatal("accepted IPv6 CIDR in IPv4 policy")
	}
}
