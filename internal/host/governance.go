package host

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/tools"
	"github.com/renjiegod/godbot/internal/turns"
)

const (
	policyField = "executionPolicies"
	policyAudit = "tool-governance-audit"
)

var policyTool = regexp.MustCompile(`^[a-zA-Z0-9_.:@/-]{1,120}\*?$`)

func (r *Runtime) toolGovernance() *tools.Governance {
	return &tools.Governance{
		Rules: r.executionPolicies,
		Origin: func(id string) turns.Origin {
			return r.engine.CurrentOrigin(id)
		},
		Audit: func(entry tools.AuditEntry) error {
			return r.home.Write(r.ctx, func(w *store.WriteTx) error {
				return w.PutRecord(policyAudit, entry.ID, mustJSON(entry))
			})
		},
		Redact: r.redactStored,
		Now:    r.cfg.Now,
		NewID:  r.cfg.NewID,
	}
}

func (st *teamState) executionPolicies() []tools.Rule {
	rules := []tools.Rule{}
	_ = json.Unmarshal(mustJSON(st.fields[policyField]), &rules)
	if rules == nil {
		return []tools.Rule{}
	}
	return rules
}

func (r *Runtime) executionPolicies() []tools.Rule {
	var rules []tools.Rule
	r.read(func(st *teamState) { rules = st.executionPolicies() })
	return rules
}

func policyToken(value any, limit int) string {
	s := strings.TrimSpace(str(value))
	if utf16Length(s) > limit {
		return ""
	}
	return s
}

func (r *Runtime) cleanExecutionRule(input object) (tools.Rule, error) {
	rule := tools.Rule{
		Name: policyToken(input["name"], 100), Tool: policyToken(input["tool"], 160),
		BotID: policyToken(input["botId"], 160), Target: policyToken(input["target"], 512),
		Origin: str(input["origin"]), Effect: str(input["effect"]), Enabled: input["enabled"] != false,
	}
	if input["tool"] == nil || input["tool"] == "" {
		rule.Tool = "*"
	}
	if rule.Name == "" || rule.Effect != "deny" && rule.Effect != "ask" ||
		rule.Tool != "*" && !policyTool.MatchString(rule.Tool) ||
		rule.Target == "" && input["target"] != nil && input["target"] != "" ||
		rule.BotID == "" && input["botId"] != nil && input["botId"] != "" ||
		rule.Origin != "any" && rule.Origin != "unattended" && !slices.Contains(turns.OriginKinds(), rule.Origin) {
		return tools.Rule{}, refused("请输入有效的规则名称、来源、工具及决定")
	}
	if rule.Target != "" && r.redactStored(rule.Target) != rule.Target {
		return tools.Rule{}, refused("规则目标包含已保存的凭据")
	}
	return rule, nil
}

func (r *Runtime) changeExecutionRule(ctx context.Context, req object) error {
	action, id := str(req["action"]), str(req["id"])
	var rule tools.Rule
	if action == "governance.save" {
		var err error
		if rule, err = r.cleanExecutionRule(obj(req["rule"])); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.st
	rules := st.executionPolicies()
	at := slices.IndexFunc(rules, func(row tools.Rule) bool { return row.ID == id })
	if _, specified := req["id"]; specified && (id == "" || at < 0) {
		return refused("该执行策略已不存在")
	}
	switch {
	case action == "governance.save" && at >= 0:
		rule.ID = rules[at].ID
		rules[at] = rule
	case action == "governance.save":
		if len(rules) >= 100 {
			return refused("执行策略目录已满")
		}
		rule.ID = r.cfg.NewID()
		rules = append(rules, rule)
	case action == "governance.remove" && at >= 0:
		rules = slices.Delete(rules, at, at+1)
	default:
		return refused("未知的执行策略操作")
	}
	if rule.BotID != "" && st.bot(rule.BotID) == nil {
		return refused("请输入有效的规则名称、来源、工具及决定")
	}
	previous, present := st.fields[policyField]
	wasDirty := st.dirtyFields[policyField]
	st.fields[policyField] = rules
	st.touch(policyField)
	if err := r.saveLocked(ctx); err != nil {
		if present {
			st.fields[policyField] = previous
		} else {
			delete(st.fields, policyField)
		}
		if !wasDirty {
			delete(st.dirtyFields, policyField)
		}
		return err
	}
	return nil
}

func (r *Runtime) executionAudit(ctx context.Context, req object, limit int) ([]json.RawMessage, error) {
	query := `SELECT data FROM records WHERE collection = ?`
	args := []any{policyAudit}
	if decision := policyToken(req["decision"], 160); decision != "" {
		query += ` AND json_extract(data, '$.decision') = ?`
		args = append(args, decision)
	}
	if botID := policyToken(req["botId"], 160); botID != "" {
		query += ` AND json_extract(data, '$.botId') = ?`
		args = append(args, botID)
	}
	switch origin := policyToken(req["origin"], 160); origin {
	case "":
	case "unattended":
		query += ` AND json_extract(data, '$.origin.unattended') = 1`
	default:
		query += ` AND (json_extract(data, '$.origin.kind') = ? OR json_extract(data, '$.origin.rootKind') = ?)`
		args = append(args, origin, origin)
	}
	rows, err := r.home.Main.QueryContext(ctx, query+` ORDER BY seq DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	audit := []json.RawMessage{}
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			return nil, err
		}
		audit = append(audit, json.RawMessage(row))
	}
	return audit, rows.Err()
}

func (r *Runtime) governanceDispatch(ctx context.Context, req object) (any, error) {
	action := str(req["action"])
	origins := turns.OriginKinds()
	switch action {
	case "governance.preview":
		kind := str(req["origin"])
		if !slices.Contains(origins, kind) {
			kind = "unknown"
		}
		name := firstString(policyToken(req["tool"], 160), "unknown")
		origin := turns.Origin{Kind: kind, Actor: "owner", Unattended: kind != "person" && kind != "workflow"}
		return tools.Decide(r.executionPolicies(), tools.Action{Name: name, ReadOnly: tools.IsReadTool(name, nil),
			BotID: str(req["botId"]), Target: policyToken(req["target"], 512), Origin: origin}), nil
	case "governance.export":
		audit, err := r.executionAudit(ctx, req, 5000)
		return object{"version": 1, "audit": audit}, err
	case "governance.save", "governance.remove":
		if err := r.changeExecutionRule(ctx, req); err != nil {
			return nil, err
		}
	case "governance.view":
	default:
		return nil, refused("未知的执行策略操作")
	}
	audit, err := r.executionAudit(ctx, req, 100)
	return object{"version": 1, "rules": r.executionPolicies(), "audit": audit, "origins": origins}, err
}
