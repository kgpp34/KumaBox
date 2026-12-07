//go:build !linux

package tap

import (
	"context"

	"github.com/kumabox/kumabox/internal/network"
	"github.com/kumabox/kumabox/internal/types"
)

var _ network.PolicyUpdater = (*Provider)(nil)

type policyState struct{}

func (*policyState) validate(policy *types.NetworkPolicy, dnsServers []string) error {
	_, err := compileNetworkPolicy(policy, dnsServers)
	return err
}

// SetPolicy validates the policy before rejecting eBPF data-plane operations on non-Linux hosts.
func (p *Provider) SetPolicy(_ context.Context, _ types.SandboxID, _ []types.NetworkInterface, policy *types.NetworkPolicy) error {
	if err := p.policies.validate(policy, p.options.DNSServers); err != nil {
		return err
	}
	return ErrUnsupported
}
