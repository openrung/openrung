// SPDX-License-Identifier: GPL-3.0-or-later

package engine

import (
	"context"
	"strings"

	"openrung/internal/relay"
	"openrung/internal/relayruntime"
)

// clientLimits resolves ClientMaxTCP, ClientNewDestRate and
// ClientNewDestBurst: zero is the default, negative is off.
func (c Config) clientLimits() relayruntime.ClientLimits {
	limit := func(n, def int) int {
		switch {
		case n == 0:
			return def
		case n < 0:
			return 0
		default:
			return n
		}
	}
	limits := relayruntime.ClientLimits{
		MaxTCP:      limit(c.ClientMaxTCP, relayruntime.DefaultClientMaxTCP),
		NewDestRate: limit(c.ClientNewDestRate, relayruntime.DefaultClientNewDestRate),
	}
	if limits.NewDestRate > 0 {
		limits.NewDestBurst = limit(c.ClientNewDestBurst, relayruntime.DefaultClientNewDestBurst)
	}
	return limits
}

// limitedUsers sends every lease credential's traffic through the session's
// egress gate. A lease's outbound and routing rule go in before its user and
// come out after it. The session's xray drops a lease user's traffic that no
// rule routes (relayruntime.XrayConfigInput.GatedLeases), so neither a lease
// whose egress is not in yet nor a connection that outlives its removed
// lease egresses ungated.
type limitedUsers struct {
	relayruntime.XrayUserManager
	egress relayruntime.ClientEgressManager
	gate   relayruntime.EgressGateEndpoint
}

func (u *limitedUsers) AddUser(ctx context.Context, credential relayruntime.Credential) error {
	if strings.HasPrefix(credential.Email, relay.LeaseEmailPrefix) {
		if err := u.egress.AddClientEgress(ctx, credential.Email, u.gate); err != nil {
			return err
		}
	}
	return u.XrayUserManager.AddUser(ctx, credential)
}

func (u *limitedUsers) RemoveUser(ctx context.Context, email string) error {
	if err := u.XrayUserManager.RemoveUser(ctx, email); err != nil {
		return err
	}
	if strings.HasPrefix(email, relay.LeaseEmailPrefix) {
		return u.egress.RemoveClientEgress(ctx, email)
	}
	return nil
}
