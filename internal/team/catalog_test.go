package team

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestDeepSeekModelKeyMatchesFrozenReasoning(t *testing.T) {
	home, root := storeFixture(t)
	s := NewService(NewRepository(home, root), Config{
		KeyPresent: func(ref string) bool { return ref == "DEEPSEEK_API_KEY" },
	})
	const unused = `["deepseek-official/deepseek-flash",false,null,["text","image"],null],` +
		`["deepseek-official/deepseek-v4-pro",false,null,["text"],null]|deepseek-official/deepseek-flash`
	const selected = `["deepseek-official/deepseek-flash",false,{"efforts":[` +
		`{"id":"off","name":"Off","description":"Use for simple tasks that do not need reasoning."},` +
		`{"id":"low","name":"Low","description":"Prefer for routine or latency-sensitive tasks."},` +
		`{"id":"high","name":"High","description":"The default balance for most tasks."},` +
		`{"id":"max","name":"Max","description":"Reserve for the hardest quality-first tasks."}],"defaultEffort":"high"},["text","image"],null],` +
		`["deepseek-official/deepseek-v4-pro",false,null,["text"],null]|deepseek-official/deepseek-flash`
	assertKey := func(want string) {
		t.Helper()
		for _, endpoint := range []string{"models", "state"} {
			result := obj(value(t, call(t, s, BrowserOwner, endpoint, object{})))
			if got := str(result["modelsKey"]); got != want {
				t.Fatalf("%s modelsKey = %s, want %s", endpoint, got, want)
			}
		}
	}
	assertKey(unused)
	seed(t, home, `INSERT INTO entities(kind,id,position,data) VALUES
		('bots','fixture',0,'{"id":"fixture","model":"deepseek-official/deepseek-flash"}')`)
	assertKey(selected)
	seed(t, home, `UPDATE entities SET data='{"id":"fixture","model":"elsewhere/unavailable","appliedModel":"deepseek-official/deepseek-flash"}'
		WHERE kind = 'bots' AND id = 'fixture'`)
	assertKey(selected)
}

func TestDeepSeekReasoningHonorsProviderSettings(t *testing.T) {
	for _, tc := range []struct {
		name, config, defaultEffort string
		efforts                     []string
	}{
		{"configured default", `{"reasoningEffort":"max"}`, "max", []string{"off", "low", "high", "max"}},
		{"thinking disabled", `{"thinking":"disabled","reasoningEffort":"max"}`, "off", []string{"off"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, root := storeFixture(t)
			seed(t, home, `INSERT INTO model_config(id,data) VALUES ('llm-deepseek','`+tc.config+`')`,
				`INSERT INTO entities(kind,id,position,data) VALUES
				('bots','fixture',0,'{"id":"fixture","model":"deepseek-official/deepseek-flash"}')`)
			s := NewService(NewRepository(home, root), Config{})
			state := obj(value(t, call(t, s, PhoneOwner, "state", object{})))
			models := objects(state["models"])
			if len(models) != 2 || models[1]["reasoning"] != nil {
				t.Fatalf("the unused entry unexpectedly has reasoning metadata: %+v", models)
			}
			for _, result := range []any{models[0]["reasoning"],
				value(t, call(t, s, PhoneOwner, "efforts", object{"ref": "deepseek-official/deepseek-flash"})),
				value(t, call(t, s, PhoneOwner, "efforts", object{"ref": "deepseek-official/deepseek-v4-pro"})),
			} {
				var reasoning catalogReasoning
				if err := json.Unmarshal(encodeJSJSON(result), &reasoning); err != nil {
					t.Fatal(err)
				}
				ids := make([]string, 0, len(reasoning.Efforts))
				for _, effort := range reasoning.Efforts {
					ids = append(ids, effort.ID)
				}
				if reasoning.DefaultEffort != tc.defaultEffort || !slices.Equal(ids, tc.efforts) {
					t.Fatalf("default effort %q and levels %v, want %q and %v", reasoning.DefaultEffort, ids, tc.defaultEffort, tc.efforts)
				}
			}
		})
	}
}
