package types

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

const (
	// MaxNetworkPolicyPrefixes bounds the number of distinct CIDR prefixes in one
	// sandbox egress policy to keep kernel LPM map usage bounded.
	MaxNetworkPolicyPrefixes = 512
	// MaxNetworkPolicyL4RulesPerPrefix matches the kernel BPF LPM value slot cap.
	MaxNetworkPolicyL4RulesPerPrefix = 8
)

// PolicyAction controls whether matched egress traffic is permitted or dropped.
type PolicyAction string

const (
	// PolicyActionAllow permits matched packets.
	PolicyActionAllow PolicyAction = "allow"
	// PolicyActionDeny drops matched packets.
	PolicyActionDeny PolicyAction = "deny"
)

// Validate rejects unknown policy actions.
func (a PolicyAction) Validate() error {
	switch a {
	case PolicyActionAllow, PolicyActionDeny:
		return nil
	default:
		return fmt.Errorf("invalid network policy action %q: use allow or deny", a)
	}
}

// PolicyProtocol selects the IPv4 transport matched by one L4 policy rule.
type PolicyProtocol string

const (
	// PolicyProtocolAny matches TCP, UDP, and ICMP.
	PolicyProtocolAny PolicyProtocol = "any"
	// PolicyProtocolTCP matches IPv4 TCP traffic.
	PolicyProtocolTCP PolicyProtocol = "tcp"
	// PolicyProtocolUDP matches IPv4 UDP traffic.
	PolicyProtocolUDP PolicyProtocol = "udp"
	// PolicyProtocolICMP matches IPv4 ICMP traffic.
	PolicyProtocolICMP PolicyProtocol = "icmp"
)

// Validate accepts empty (normalized to any) and supported IPv4 protocols.
func (p PolicyProtocol) Validate() error {
	switch p {
	case "", PolicyProtocolAny, PolicyProtocolTCP, PolicyProtocolUDP, PolicyProtocolICMP:
		return nil
	default:
		return fmt.Errorf("invalid network policy protocol %q: use any, tcp, udp, or icmp", p)
	}
}

// Normalized returns PolicyProtocolAny when empty.
func (p PolicyProtocol) Normalized() PolicyProtocol {
	if p == "" {
		return PolicyProtocolAny
	}
	return p
}

// NetworkPolicyRule defines one CIDR + optional L4 protocol/port egress rule.
type NetworkPolicyRule struct {
	Action    PolicyAction   `json:"action"`
	CIDR      string         `json:"cidr"`
	Protocol  PolicyProtocol `json:"protocol,omitempty"`
	PortStart uint16         `json:"port_start,omitempty"`
	PortEnd   uint16         `json:"port_end,omitempty"`
}

// Validate checks action, IPv4 CIDR, protocol, and port bounds.
func (r NetworkPolicyRule) Validate() error {
	if err := r.Action.Validate(); err != nil {
		return err
	}
	if _, err := ParseIPv4CIDR(r.CIDR); err != nil {
		return err
	}
	if err := r.Protocol.Validate(); err != nil {
		return err
	}
	proto := r.Protocol.Normalized()
	if r.PortStart == 0 && r.PortEnd != 0 {
		return errors.New("network policy port_end requires port_start")
	}
	if r.PortStart > 0 {
		if proto != PolicyProtocolTCP && proto != PolicyProtocolUDP {
			return fmt.Errorf("network policy ports require tcp or udp protocol, got %q", proto)
		}
		if r.PortEnd != 0 && r.PortEnd < r.PortStart {
			return fmt.Errorf("network policy port range %d-%d is inverted", r.PortStart, r.PortEnd)
		}
	}
	return nil
}

// NetworkPolicy defines per-sandbox IPv4 egress rules enforced in the host eBPF
// data plane. AllowOut and DenyOut match the E2B / CubeSandbox CIDR semantics
// (longest prefix wins); EgressRules adds optional protocol/port refinement.
type NetworkPolicy struct {
	// AllowOut permits outbound IPv4 traffic to the listed CIDRs.
	AllowOut []string `json:"allow_out,omitempty"`
	// DenyOut blocks outbound IPv4 traffic to the listed CIDRs.
	DenyOut []string `json:"deny_out,omitempty"`
	// BlockPrivate injects deny rules for RFC1918, link-local/metadata, CGNAT,
	// and loopback CIDRs. More specific AllowOut entries override them via LPM.
	BlockPrivate bool `json:"block_private,omitempty"`
	// AllowDNS permits UDP and TCP port 53 to the node's configured IPv4 DNS servers.
	AllowDNS bool `json:"allow_dns,omitempty"`
	// EgressRules specifies optional L4 protocol/port rules per IPv4 CIDR.
	EgressRules []NetworkPolicyRule `json:"egress_rules,omitempty"`
}

// IsEmpty reports whether p imposes no custom egress restrictions.
func (p *NetworkPolicy) IsEmpty() bool {
	if p == nil {
		return true
	}
	return len(p.AllowOut) == 0 && len(p.DenyOut) == 0 && !p.BlockPrivate && !p.AllowDNS && len(p.EgressRules) == 0
}

// Clone returns an independent deep copy of p.
func (p *NetworkPolicy) Clone() *NetworkPolicy {
	if p == nil {
		return nil
	}
	return &NetworkPolicy{
		AllowOut:     slices.Clone(p.AllowOut),
		DenyOut:      slices.Clone(p.DenyOut),
		BlockPrivate: p.BlockPrivate,
		AllowDNS:     p.AllowDNS,
		EgressRules:  slices.Clone(p.EgressRules),
	}
}

// Validate rejects malformed CIDRs, conflicting exact allow/deny entries, and
// rule counts exceeding kernel eBPF map bounds.
func (p *NetworkPolicy) Validate() error {
	if p.IsEmpty() {
		return nil
	}
	prefixes := make(map[netip.Prefix]PolicyAction, len(p.AllowOut)+len(p.DenyOut))
	for _, raw := range p.AllowOut {
		prefix, err := ParseIPv4CIDR(raw)
		if err != nil {
			return fmt.Errorf("allow_out: %w", err)
		}
		prefixes[prefix] = PolicyActionAllow
	}
	for _, raw := range p.DenyOut {
		prefix, err := ParseIPv4CIDR(raw)
		if err != nil {
			return fmt.Errorf("deny_out: %w", err)
		}
		if existing, exists := prefixes[prefix]; exists && existing == PolicyActionAllow {
			return fmt.Errorf("CIDR %s cannot appear in both allow_out and deny_out", prefix)
		}
		prefixes[prefix] = PolicyActionDeny
	}
	l4Counts := make(map[netip.Prefix]int)
	for index, rule := range p.EgressRules {
		if err := rule.Validate(); err != nil {
			return fmt.Errorf("egress_rules[%d]: %w", index, err)
		}
		prefix, _ := ParseIPv4CIDR(rule.CIDR)
		if rule.Protocol.Normalized() == PolicyProtocolAny && rule.PortStart == 0 {
			if existing, exists := prefixes[prefix]; exists && existing != rule.Action {
				return fmt.Errorf("conflicting actions for CIDR %s", prefix)
			}
			prefixes[prefix] = rule.Action
			continue
		}
		if _, exists := prefixes[prefix]; !exists {
			prefixes[prefix] = ""
		}
		l4Counts[prefix]++
		if l4Counts[prefix] > MaxNetworkPolicyL4RulesPerPrefix {
			return fmt.Errorf("CIDR %s has %d L4 rules, maximum is %d", prefix, l4Counts[prefix], MaxNetworkPolicyL4RulesPerPrefix)
		}
	}
	if len(prefixes) > MaxNetworkPolicyPrefixes {
		return fmt.Errorf("network policy defines %d distinct prefixes, maximum is %d", len(prefixes), MaxNetworkPolicyPrefixes)
	}
	return nil
}

// ParseIPv4CIDR parses an IPv4 CIDR (or bare IPv4 host address as /32) and
// returns its canonical masked prefix.
func ParseIPv4CIDR(raw string) (netip.Prefix, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return netip.Prefix{}, errors.New("CIDR must not be empty")
	}
	if !strings.Contains(trimmed, "/") {
		addr, err := netip.ParseAddr(trimmed)
		if err != nil || !addr.Is4() {
			return netip.Prefix{}, fmt.Errorf("invalid IPv4 address or CIDR %q", raw)
		}
		return netip.PrefixFrom(addr, 32), nil
	}
	prefix, err := netip.ParsePrefix(trimmed)
	if err != nil || !prefix.Addr().Is4() {
		return netip.Prefix{}, fmt.Errorf("invalid IPv4 CIDR %q", raw)
	}
	return prefix.Masked(), nil
}

// ParseNetworkPolicyRule parses CLI rule expressions of the form
// "<allow|deny>:<cidr>[:<any|tcp|udp|icmp>[:<port[-port]>]]".
func ParseNetworkPolicyRule(spec string) (NetworkPolicyRule, error) {
	parts := strings.Split(strings.TrimSpace(spec), ":")
	if len(parts) < 2 || len(parts) > 4 {
		return NetworkPolicyRule{}, fmt.Errorf("invalid rule %q: use <allow|deny>:<cidr>[:<proto>[:<port[-port]>]]", spec)
	}
	prefix, err := ParseIPv4CIDR(parts[1])
	if err != nil {
		return NetworkPolicyRule{}, err
	}
	rule := NetworkPolicyRule{
		Action:   PolicyAction(strings.ToLower(strings.TrimSpace(parts[0]))),
		CIDR:     prefix.String(),
		Protocol: PolicyProtocolAny,
	}
	if len(parts) >= 3 && strings.TrimSpace(parts[2]) != "" {
		rule.Protocol = PolicyProtocol(strings.ToLower(strings.TrimSpace(parts[2])))
	}
	if len(parts) == 4 && strings.TrimSpace(parts[3]) != "" {
		startText, endText, hasRange := strings.Cut(strings.TrimSpace(parts[3]), "-")
		start, err := strconv.ParseUint(startText, 10, 16)
		if err != nil || start == 0 {
			return NetworkPolicyRule{}, fmt.Errorf("invalid port %q in rule %q", parts[3], spec)
		}
		rule.PortStart = uint16(start)
		if hasRange {
			end, err := strconv.ParseUint(endText, 10, 16)
			if err != nil || end == 0 {
				return NetworkPolicyRule{}, fmt.Errorf("invalid port range %q in rule %q", parts[3], spec)
			}
			rule.PortEnd = uint16(end)
		}
	}
	if err := rule.Validate(); err != nil {
		return NetworkPolicyRule{}, err
	}
	return rule, nil
}
