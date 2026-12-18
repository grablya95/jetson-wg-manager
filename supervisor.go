package main

import (
	"context"
	"net/netip"
	"time"
)

type linkSupervisor interface {
	ensureLink(context.Context) error
	ensureKeepalive(snapshot) error
}

// Only a successful lookup or a definite unreachable result is authoritative.
type endpointRoute struct {
	Index           int
	Gateway, Source netip.Addr
}
type routeChecker interface {
	routeTo(snapshot) (endpointRoute, bool)
}

// Never issue overlapping start jobs or tear down an existing interface.
// wg-quick is a oneshot: ActiveState=active can outlive a deleted link.
func recoveryAction(state string, exists, up, owned bool) string {
	if exists {
		if state == "active" && !up && owned {
			return "up"
		}
		return ""
	}
	switch state {
	case "inactive", "failed":
		return "start"
	case "active":
		return "restart"
	}
	return ""
}

const supervisorTimeout = 8 * time.Second
