package team

import "github.com/renjiegod/godbot/internal/cli"

const agentRoutesCollection = "agent-routes"

// The session record also stores the host's private dispatch recovery fields.
// Publish only the fields clients use to identify and change the route.
func agentRouteView(row object) object {
	if row == nil {
		return nil
	}
	view := selectKeys(row, "profileId", "name", "model", "status", "reason", "generation", "pinnedProfileId")
	if attempts := objects(row["attempted"]); len(attempts) > 0 {
		public := make([]object, 0, len(attempts))
		for _, attempt := range attempts {
			public = append(public, selectKeys(attempt, "profileId", "name", "status", "reason"))
		}
		view["attempted"] = public
	}
	return view
}

func (v *readView) agentRoutes() object {
	routes := object{}
	for _, row := range v.records(agentRoutesCollection) {
		if id := str(row["sessionId"]); id != "" {
			routes[id] = agentRouteView(row)
		}
	}
	return routes
}

func (v *readView) markRoutingModels(catalog []object) {
	var custom []cli.CustomAgent
	for _, row := range objects(obj(v.workspace().fields["localAgents"])["custom"]) {
		custom = append(custom, cli.CustomAgent{ID: str(row["id"]), Name: str(row["name"]), Command: str(row["command"])})
	}
	for _, row := range catalog {
		delete(row, "agentRoutingEligible")
		if definition, ok := cli.Lookup(str(row["provider"]), custom); ok && definition.Kind == cli.KindACP {
			row["agentRoutingEligible"] = true
		}
	}
}
