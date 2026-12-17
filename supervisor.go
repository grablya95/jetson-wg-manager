package main

import (
	"context"
	"time"
)

type linkSupervisor interface {
	ensureLink(context.Context) error
	ensureKeepalive(snapshot) error
}

type routeChecker interface {
	hasRoute(snapshot) bool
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
