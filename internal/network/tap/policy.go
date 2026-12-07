package tap

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"net/netip"
	"slices"

	"github.com/kumabox/kumabox/internal/types"
)

const (
	bpfPolicyActionDeny  uint8 = 0
	bpfPolicyActionAllow uint8 = 1

	bpfProtoAny  uint8 = 0
	bpfProtoICMP uint8 = 1
	bpfProtoTCP  uint8 = 6
	bpfProtoUDP  uint8 = 17
)

var (
	allIPv4Prefix = netip.MustParsePrefix("0.0.0.0/0")
	privateCIDRs  = []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("127.0.0.0/8"),
	}
)

// l4Rule mirrors C struct l4_rule in bpf/datapath.c.
type l4Rule struct {
	PortStart uint16
	PortEnd   uint16
	Protocol  uint8
	Action    uint8
	Pad       uint16
}

// lpmPolicyVal mirrors C struct lpm_policy_val in bpf/datapath.c.
type lpmPolicyVal struct {
	DefaultAction uint8
	L4Count       uint8
	Pad           [2]uint8
	L4Rules       [types.MaxNetworkPolicyL4RulesPerPrefix]l4Rule
}

type lpmEntry struct {
	Prefix netip.Prefix
	Value  lpmPolicyVal
}

// compiledPolicy is the canonical, immutable LPM trie entry set ready for
// kernel installation. Identical policies hash identically so sandboxes share
// one policy_id inside the kernel LPM trie.
type compiledPolicy struct {
	Empty   bool
	Hash    [32]byte
	Entries []lpmEntry
}

type prefixBuilder struct {
	hasDefault    bool
	defaultAction uint8
	l4Rules       []l4Rule
}

// compileNetworkPolicy lowers a declarative NetworkPolicy into self-contained
// LPM trie entries. Child prefixes inherit their nearest ancestor's default
// action and L4 rules so a single kernel LPM lookup always yields the final
// verdict without falling through.
func compileNetworkPolicy(policy *types.NetworkPolicy, dnsServers []string) (compiledPolicy, error) {
	if policy.IsEmpty() {
		return compiledPolicy{Empty: true}, nil
	}
	if err := policy.Validate(); err != nil {
		return compiledPolicy{}, err
	}

	nodes := make(map[netip.Prefix]*prefixBuilder)
	getNode := func(prefix netip.Prefix) *prefixBuilder {
		node, exists := nodes[prefix]
		if !exists {
			node = &prefixBuilder{}
			nodes[prefix] = node
		}
		return node
	}

	hasAllow := false
	hasDeny := policy.BlockPrivate || len(policy.DenyOut) > 0

	for _, raw := range policy.AllowOut {
		prefix, err := types.ParseIPv4CIDR(raw)
		if err != nil {
			return compiledPolicy{}, err
		}
		node := getNode(prefix)
		node.hasDefault = true
		node.defaultAction = bpfPolicyActionAllow
		hasAllow = true
	}
	for _, raw := range policy.DenyOut {
		prefix, err := types.ParseIPv4CIDR(raw)
		if err != nil {
			return compiledPolicy{}, err
		}
		node := getNode(prefix)
		node.hasDefault = true
		node.defaultAction = bpfPolicyActionDeny
	}
	if policy.BlockPrivate {
		for _, prefix := range privateCIDRs {
			node := getNode(prefix)
			if !node.hasDefault {
				node.hasDefault = true
				node.defaultAction = bpfPolicyActionDeny
			}
		}
	}
	for _, rule := range policy.EgressRules {
		prefix, err := types.ParseIPv4CIDR(rule.CIDR)
		if err != nil {
			return compiledPolicy{}, err
		}
		action := policyActionCode(rule.Action)
		if action == bpfPolicyActionAllow {
			hasAllow = true
		} else {
			hasDeny = true
		}
		node := getNode(prefix)
		proto := policyProtocolCode(rule.Protocol)
		if proto == bpfProtoAny && rule.PortStart == 0 {
			node.hasDefault = true
			node.defaultAction = action
			continue
		}
		end := rule.PortEnd
		if rule.PortStart > 0 && end == 0 {
			end = rule.PortStart
		}
		node.l4Rules = append(node.l4Rules, l4Rule{
			PortStart: rule.PortStart,
			PortEnd:   end,
			Protocol:  proto,
			Action:    action,
		})
	}
	if policy.AllowDNS {
		for _, raw := range dnsServers {
			addr, err := netip.ParseAddr(raw)
			if err != nil || !addr.Is4() {
				continue
			}
			node := getNode(netip.PrefixFrom(addr, 32))
			node.l4Rules = append(node.l4Rules,
				l4Rule{PortStart: 53, PortEnd: 53, Protocol: bpfProtoUDP, Action: bpfPolicyActionAllow},
				l4Rule{PortStart: 53, PortEnd: 53, Protocol: bpfProtoTCP, Action: bpfPolicyActionAllow},
			)
		}
	}

	root := getNode(allIPv4Prefix)
	if !root.hasDefault {
		// E2B/CubeSandbox allowlist ergonomics: if only allow rules were given
		// (without deny_out/block_private), default 0.0.0.0/0 is fail-closed deny;
		// if deny rules or block_private were specified without an explicit 0.0.0.0/0
		// override, remaining public internet traffic defaults to allow.
		if hasAllow && !hasDeny {
			root.defaultAction = bpfPolicyActionDeny
		} else {
			root.defaultAction = bpfPolicyActionAllow
		}
		root.hasDefault = true
	}

	if len(nodes) > types.MaxNetworkPolicyPrefixes {
		return compiledPolicy{}, fmt.Errorf("compiled network policy has %d prefixes, maximum is %d", len(nodes), types.MaxNetworkPolicyPrefixes)
	}

	prefixes := make([]netip.Prefix, 0, len(nodes))
	for prefix := range nodes {
		prefixes = append(prefixes, prefix)
	}
	slices.SortFunc(prefixes, comparePrefixes)

	resolved := make(map[netip.Prefix]lpmPolicyVal, len(prefixes))
	entries := make([]lpmEntry, 0, len(prefixes))
	for _, prefix := range prefixes {
		node := nodes[prefix]
		parentVal, hasParent := findParentPolicy(prefix, resolved)
		var val lpmPolicyVal
		switch {
		case node.hasDefault:
			val.DefaultAction = node.defaultAction
		case hasParent:
			val.DefaultAction = parentVal.DefaultAction
		default:
			val.DefaultAction = bpfPolicyActionDeny
		}
		combined := make([]l4Rule, 0, len(node.l4Rules)+int(parentVal.L4Count))
		combined = appendUniqueL4Rules(combined, node.l4Rules)
		if hasParent && !node.hasDefault && parentVal.L4Count > 0 {
			combined = appendUniqueL4Rules(combined, parentVal.L4Rules[:parentVal.L4Count])
		}
		if len(combined) > types.MaxNetworkPolicyL4RulesPerPrefix {
			return compiledPolicy{}, fmt.Errorf("CIDR %s expands to %d L4 rules, maximum is %d", prefix, len(combined), types.MaxNetworkPolicyL4RulesPerPrefix)
		}
		val.L4Count = uint8(len(combined)) //nolint:gosec // bounded by MaxNetworkPolicyL4RulesPerPrefix (8)
		copy(val.L4Rules[:], combined)
		resolved[prefix] = val
		entries = append(entries, lpmEntry{Prefix: prefix, Value: val})
	}

	return compiledPolicy{
		Hash:    hashCompiledEntries(entries),
		Entries: entries,
	}, nil
}

func findParentPolicy(prefix netip.Prefix, resolved map[netip.Prefix]lpmPolicyVal) (lpmPolicyVal, bool) {
	addr := prefix.Addr()
	for bits := prefix.Bits() - 1; bits >= 0; bits-- {
		candidate := netip.PrefixFrom(addr, bits).Masked()
		if val, exists := resolved[candidate]; exists {
			return val, true
		}
	}
	return lpmPolicyVal{}, false
}

func appendUniqueL4Rules(dst, src []l4Rule) []l4Rule {
	for _, item := range src {
		if !slices.Contains(dst, item) {
			dst = append(dst, item)
		}
	}
	return dst
}

func comparePrefixes(left, right netip.Prefix) int {
	if left.Bits() != right.Bits() {
		return left.Bits() - right.Bits()
	}
	a := left.Addr().As4()
	b := right.Addr().As4()
	return bytes.Compare(a[:], b[:])
}

func hashCompiledEntries(entries []lpmEntry) [32]byte {
	hasher := sha256.New()
	for _, entry := range entries {
		addr := entry.Prefix.Addr().As4()
		_, _ = hasher.Write([]byte{byte(entry.Prefix.Bits())}) //nolint:gosec // IPv4 prefix length is 0..32
		_, _ = hasher.Write(addr[:])
		_, _ = hasher.Write([]byte{entry.Value.DefaultAction, entry.Value.L4Count})
		for i := range int(entry.Value.L4Count) {
			r := entry.Value.L4Rules[i]
			var raw [6]byte
			binary.BigEndian.PutUint16(raw[0:2], r.PortStart)
			binary.BigEndian.PutUint16(raw[2:4], r.PortEnd)
			raw[4] = r.Protocol
			raw[5] = r.Action
			_, _ = hasher.Write(raw[:])
		}
	}
	var sum [32]byte
	copy(sum[:], hasher.Sum(nil))
	return sum
}

func policyActionCode(action types.PolicyAction) uint8 {
	if action == types.PolicyActionAllow {
		return bpfPolicyActionAllow
	}
	return bpfPolicyActionDeny
}

func policyProtocolCode(proto types.PolicyProtocol) uint8 {
	switch proto.Normalized() {
	case types.PolicyProtocolTCP:
		return bpfProtoTCP
	case types.PolicyProtocolUDP:
		return bpfProtoUDP
	case types.PolicyProtocolICMP:
		return bpfProtoICMP
	default:
		return bpfProtoAny
	}
}

// evaluateCompiled mirrors the kernel BPF LPM + L4 evaluation for unit tests.
func evaluateCompiled(compiled compiledPolicy, dstIP string, proto types.PolicyProtocol, dstPort uint16, isFrag bool) bool {
	if compiled.Empty {
		return true
	}
	addr := netip.MustParseAddr(dstIP)
	var matched *lpmEntry
	for index := range compiled.Entries {
		entry := &compiled.Entries[index]
		if entry.Prefix.Contains(addr) {
			if matched == nil || entry.Prefix.Bits() > matched.Prefix.Bits() {
				matched = entry
			}
		}
	}
	if matched == nil {
		return false
	}
	val := matched.Value
	if val.L4Count == 0 {
		return val.DefaultAction == bpfPolicyActionAllow
	}
	protoCode := policyProtocolCode(proto)
	for i := range int(val.L4Count) {
		r := val.L4Rules[i]
		if r.Protocol != bpfProtoAny && r.Protocol != protoCode {
			continue
		}
		if r.PortStart != 0 {
			if isFrag {
				continue
			}
			if protoCode != bpfProtoTCP && protoCode != bpfProtoUDP {
				continue
			}
			if dstPort < r.PortStart || dstPort > r.PortEnd {
				continue
			}
		}
		return r.Action == bpfPolicyActionAllow
	}
	return val.DefaultAction == bpfPolicyActionAllow
}
