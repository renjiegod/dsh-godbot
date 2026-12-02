package team

import (
	_ "embed"
	"encoding/json"
	"sort"
	"strings"
)

//go:generate node ../../scripts/go-rewrite/generate-connector-catalog.mjs
//go:embed connector_catalog.json
var connectorCatalogJSON []byte

var connectorCatalog = func() []object {
	var entries []object
	if err := json.Unmarshal(connectorCatalogJSON, &entries); err != nil {
		panic(err)
	}
	return entries
}()

func learningAvailable(v *readView) object {
	settings := v.setting("host-features")
	skills := settings["learning"] != false && v.memoryEnabled()
	return object{"skills": skills, "agentsMd": skills && settings["agentsMd"] != false}
}

func learningViews(v *readView, ws *workspace) (pending, settled object) {
	pending, settled = object{}, object{}
	if !yes(learningAvailable(v)["skills"]) {
		return pending, settled
	}
	data, err := v.file("learning/state.json", 8<<20)
	if err != nil || !json.Valid(data) {
		return pending, settled
	}
	for _, row := range v.jsonRows("SELECT value FROM json_each(?,'$.proposals') ORDER BY id", string(data)) {
		bot := str(row["botId"])
		if entity := ws.entity("bots", bot); entity != nil {
			ref := firstString(entity["model"], entity["appliedModel"])
			if str(row["kind"]) != "agents" {
				if strings.HasPrefix(ref, "local-") {
					row["unreachable"] = "local"
				} else if strings.HasPrefix(ref, "ag-ui-") || strings.HasPrefix(ref, "remote-agent/") {
					row["unreachable"] = "remote"
				}
			}
			pending[bot] = append(objects(pending[bot]), row)
		}
	}
	for _, row := range v.jsonRows("SELECT value FROM json_each(?,'$.settled') ORDER BY id", string(data)) {
		bot := str(row["botId"])
		if entity := ws.entity("bots", bot); entity != nil && str(row["sessionId"]) == currentPart(entity) {
			settled[bot] = append(objects(settled[bot]), row)
		}
	}
	return pending, settled
}

func connectorView(v *readView, ws *workspace) object {
	saved := obj(ws.fields["connectors"])
	catalog := make([]object, 0, len(connectorCatalog)+len(saved))
	for _, entry := range connectorCatalog {
		if str(entry["id"]) == "github" && v.setting("host-features")["github"] == false {
			continue
		}
		catalog = append(catalog, entry)
	}
	ids := make([]string, 0, len(saved))
	for id := range saved {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if custom := obj(obj(saved[id])["custom"]); custom != nil {
			catalog = append(catalog, object{"id": id, "name": custom["name"], "category": "custom",
				"about": firstString(custom["url"], custom["command"]), "auth": object{"kind": "custom"}, "custom": true})
		}
	}
	for i, entry := range catalog {
		row := clone(entry)
		status := obj(saved[str(row["id"])])
		row["state"], row["tools"], row["offFor"] = "off", 0, nonNull(status["offFor"], []any{})
		row["account"] = status["account"]
		if row["id"] == "github" {
			row["account"] = nonNull(status["account"], status["login"])
		}
		catalog[i] = row
	}
	mail := obj(saved["mail"])
	accounts := []object{}
	mailAccounts := obj(mail["accounts"])
	for _, id := range jsKeys(mailAccounts, nil) {
		item := selectKeys(obj(mailAccounts[id]), "id", "address", "provider", "auth", "error")
		item["state"] = "off"
		accounts = append(accounts, item)
	}
	return object{"connectors": catalog, "mail": object{"accounts": accounts, "google": false,
		"offFor": nonNull(mail["offFor"], []any{}), "rulesAvailable": false,
		"allowedRecipients": nonNull(mail["allowedRecipients"], []any{}), "noDraftFor": nonNull(mail["noDraftFor"], []any{})}}
}
