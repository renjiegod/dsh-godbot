// Owner-published business components, adapted from Godbot 0.2.71
// src/host/team-runtime/core/components.js. See THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/turns"
)

const componentReceiptKind = "godbot-component-v1"

var (
	componentName        = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
	componentSlot        = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)
	componentPlaceholder = regexp.MustCompile(`\{\{([a-z][a-z0-9_]{0,39})\}\}`)
)

var componentFunctions = []object{
	{"id": "bot-status", "title": "当前 Bot 状态", "slots": object{"bot_name": "string", "bot_model": "string"}},
	{"id": "assigned-work", "title": "当前 Bot 的派工数量", "slots": object{"assigned_work": "number"}},
}

var componentExamples = object{"string": "示例", "number": float64(0), "boolean": false}

func componentFunction(id string) object {
	for _, entry := range componentFunctions {
		if entry["id"] == id {
			return entry
		}
	}
	return nil
}

func componentForbiddenKey(key string) bool {
	return key == "__proto__" || key == "constructor" || key == "prototype"
}

func componentRegistry(items []object) object {
	if items == nil {
		items = []object{}
	}
	return object{"version": 1, "components": items, "functions": componentFunctions}
}

func (r *Runtime) componentsDispatch(ctx context.Context, req object) (object, error) {
	switch str(req["action"]) {
	case "components.list":
		var records []object
		r.read(func(st *teamState) { records = objects(st.fields["components"]) })
		return componentRegistry(records), nil
	case "components.preview":
		clean, example, err := componentDescriptor(obj(req["template"]))
		if err != nil {
			return nil, err
		}
		return renderComponent(clean, example)
	}
	name := strings.TrimSpace(str(req["name"]))
	if !componentName.MatchString(name) {
		return nil, invalid("组件名称使用小写字母、数字和连字符")
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.st
	before := st.fields["components"]
	records := slices.Clone(objects(before))
	index := slices.IndexFunc(records, func(item object) bool { return item["name"] == name })
	next := object{"name": name, "bots": []any{}, "allowedFunctions": []any{}}
	if index >= 0 {
		next = cloneValue(records[index])
	}
	switch str(req["action"]) {
	case "components.save":
		clean, _, err := componentDescriptor(obj(req["template"]))
		if err != nil {
			return nil, err
		}
		next["draft"] = clean
	case "components.publish":
		if obj(next["draft"]) == nil {
			return nil, invalid("请先保存组件草稿")
		}
		revision := num(next["revision"]) + 1
		next["revision"] = revision
		next["published"] = object{"version": revision, "template": next["draft"], "at": r.now()}
	case "components.unpublish":
		if index < 0 {
			return nil, invalid("没有这个组件")
		}
		next["published"] = nil
	case "components.grants":
		bots, botsOK := req["bots"].([]any)
		functions, functionsOK := req["functions"].([]any)
		if index < 0 || !botsOK || !functionsOK ||
			slices.ContainsFunc(bots, func(value any) bool { return str(value) == "" || st.bot(str(value)) == nil }) ||
			slices.ContainsFunc(functions, func(value any) bool { return componentFunction(str(value)) == nil }) {
			return nil, invalid("组件授权无效")
		}
		next["bots"] = anyStrings(uniqueOrdered(strs(bots)))
		next["allowedFunctions"] = anyStrings(uniqueOrdered(strs(functions)))
	default:
		return nil, invalid("未知组件操作")
	}
	if index >= 0 {
		records[index] = next
	} else if len(records) < 100 {
		records = append(records, next)
	} else {
		return nil, invalid("组件目录已满")
	}
	st.fields["components"] = records
	st.touch("components")
	if err := r.saveLocked(ctx); err != nil {
		if before == nil {
			delete(st.fields, "components")
		} else {
			st.fields["components"] = before
		}
		return nil, err
	}
	return componentRegistry(records), nil
}

func componentDescriptor(input object) (object, object, error) {
	view := obj(input["view"])
	if input == nil || view == nil || utf16Length(jsStringify(input)) > 10_000 {
		return nil, nil, invalid("请输入小于 10 KB 的组件定义")
	}
	title := str(input["title"])
	if strings.TrimSpace(title) == "" || utf16Length(title) > 120 {
		return nil, nil, invalid("请输入 1 至 120 字的卡片标题")
	}
	params := object{}
	if input["parameters"] != nil {
		params = obj(input["parameters"])
	}
	if params == nil || len(params) > 16 {
		return nil, nil, invalid("组件参数或数据函数无效")
	}
	example := object{}
	for name, kind := range params {
		value, ok := componentExamples[str(kind)]
		if !componentSlot.MatchString(name) || !ok || componentForbiddenKey(name) {
			return nil, nil, invalid("参数需要名称及 string、number 或 boolean 类型")
		}
		example[name] = value
	}
	requested := []any{}
	if input["functions"] != nil {
		var ok bool
		if requested, ok = input["functions"].([]any); !ok {
			return nil, nil, invalid("组件参数或数据函数无效")
		}
	}
	functions := []any{}
	for _, value := range requested {
		id := str(value)
		fn := componentFunction(id)
		if fn == nil {
			return nil, nil, invalid("组件参数或数据函数无效")
		}
		if slices.Contains(functions, any(id)) {
			continue
		}
		functions = append(functions, id)
		for slot, kind := range obj(fn["slots"]) {
			if _, exists := example[slot]; exists {
				return nil, nil, invalid("组件参数与数据函数字段重名：" + slot)
			}
			example[slot] = componentExamples[str(kind)]
		}
	}
	clean := object{"title": strings.TrimSpace(title), "view": view, "parameters": params, "functions": functions}
	if _, err := renderComponent(clean, example); err != nil {
		return nil, nil, err
	}
	return clean, example, nil
}

func substituteComponent(value any, values object, key string, depth int) (any, error) {
	if depth > 20 {
		return nil, invalid("组件定义的嵌套层数过多")
	}
	switch item := value.(type) {
	case map[string]any:
		if item["type"] == "html" {
			return nil, invalid("已发布组件使用 Deep View 的声明式控件")
		}
		result := object{}
		for name, child := range item {
			if componentForbiddenKey(name) {
				return nil, invalid("组件字段无效")
			}
			mapped, err := substituteComponent(child, values, name, depth+1)
			if err != nil {
				return nil, err
			}
			result[name] = mapped
		}
		return result, nil
	case []any:
		result := make([]any, 0, len(item))
		for _, child := range item {
			mapped, err := substituteComponent(child, values, key, depth+1)
			if err != nil {
				return nil, err
			}
			result = append(result, mapped)
		}
		return result, nil
	case string:
		if !strings.Contains(item, "{{") {
			return item, nil
		}
		if !slices.Contains([]string{"title", "text", "label", "value", "caption", "percent", "valueLabel", "placeholder"}, key) {
			return nil, invalid("占位符只能用于组件的显示字段和表单值")
		}
		if match := componentPlaceholder.FindStringSubmatch(item); len(match) == 2 && match[0] == item {
			if provided, ok := values[match[1]]; ok {
				return provided, nil
			}
			return nil, invalid("未声明组件参数 " + match[1])
		}
		var missing string
		mapped := componentPlaceholder.ReplaceAllStringFunc(item, func(token string) string {
			name := token[2 : len(token)-2]
			if provided, ok := values[name]; ok {
				return fmt.Sprint(provided)
			}
			missing = name
			return ""
		})
		if missing != "" {
			return nil, invalid("未声明组件参数 " + missing)
		}
		return mapped, nil
	default:
		return value, nil
	}
}

func renderComponent(template, values object) (object, error) {
	title, err := substituteComponent(template["title"], values, "title", 0)
	if err != nil {
		return nil, err
	}
	view, err := substituteComponent(template["view"], values, "", 0)
	if err != nil {
		return nil, err
	}
	return checkComponentView(title, view)
}

func (r *Runtime) componentTool(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	owner := (teamView{r}).Owner(call.SessionID)
	if call.Name == "list_components" {
		visible := []object{}
		r.read(func(st *teamState) {
			for _, item := range objects(st.fields["components"]) {
				pub := obj(item["published"])
				template := obj(pub["template"])
				grants := strs(item["allowedFunctions"])
				if pub != nil && owner.BotID != "" && slices.Contains(strs(item["bots"]), owner.BotID) &&
					!slices.ContainsFunc(strs(template["functions"]), func(id string) bool { return !slices.Contains(grants, id) }) {
					visible = append(visible, object{"name": item["name"], "title": template["title"], "version": pub["version"], "parameters": template["parameters"]})
				}
			}
		})
		return agent.TextResult(jsStringify(visible)), nil
	}
	if owner.Kind != turns.PrivateChat {
		return agent.ToolResult{}, refused("组件卡片只能显示在 Bot 私聊")
	}
	var args object
	if json.Unmarshal(call.Arguments, &args) != nil {
		return agent.ToolResult{}, invalid("组件参数无效")
	}
	var shown object
	err := r.change(ctx, func(st *teamState) error {
		bot := st.bot(owner.BotID)
		var item object
		for _, record := range objects(st.fields["components"]) {
			if record["name"] == str(args["name"]) {
				item = record
				break
			}
		}
		pub := obj(item["published"])
		if bot == nil || pub == nil || !slices.Contains(strs(item["bots"]), owner.BotID) {
			return refused("该 Bot 没有此组件的发布授权")
		}
		template := obj(pub["template"])
		parameters := obj(template["parameters"])
		values := object{}
		if args["values"] != nil {
			given := obj(args["values"])
			if given == nil {
				return invalid("参数不在组件定义中")
			}
			for key, value := range given {
				if _, ok := parameters[key]; !ok {
					return invalid("参数不在组件定义中")
				}
				values[key] = value
			}
		}
		for key, kind := range parameters {
			value := values[key]
			if !validComponentValue(value, str(kind)) {
				return invalid("组件参数 " + key + " 需要类型 " + str(kind))
			}
			if text, ok := value.(string); ok && r.redactStored(text) != text {
				return refused("组件参数包含已保存的凭据")
			}
		}
		for _, id := range strs(template["functions"]) {
			if !slices.Contains(strs(item["allowedFunctions"]), id) {
				return refused("组件没有数据函数授权：" + id)
			}
			switch id {
			case "bot-status":
				values["bot_name"], values["bot_model"] = bot["name"], firstString(bot["model"], "默认模型")
			case "assigned-work":
				count := 0
				for _, value := range obj(st.fields["works"]) {
					row := obj(value)
					if str(row["botId"]) == owner.BotID || firstString(row["toId"], row["to"]) == owner.BotID {
						count++
					}
				}
				values["assigned_work"] = float64(count)
			}
		}
		var err error
		shown, err = renderComponent(template, values)
		if err != nil {
			return err
		}
		shown["kind"], shown["version"] = componentReceiptKind, pub["version"]
		if yes(shown["interactive"]) {
			r.queueView(st, call, shown)
		}
		return nil
	})
	if err != nil {
		return agent.ToolResult{}, err
	}
	return r.shownViewResult(call, owner.BotID, shown), nil
}

// A one-off view uses the same declarative validator and pending-card state as a
// published component. In particular the view cannot contain raw HTML.
func (r *Runtime) showViewTool(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	owner := (teamView{r}).Owner(call.SessionID)
	if owner.Kind != turns.PrivateChat || owner.BotID == "" {
		return agent.TextResult("View cards only work in your own chat. In a group, ask in your message instead."), nil
	}
	var args object
	if json.Unmarshal(call.Arguments, &args) != nil {
		return agent.TextResult("The view is not JSON data."), nil
	}
	title := args["title"]
	if title == nil {
		title = ""
	}
	shown, err := checkComponentView(title, args["view"])
	if err != nil {
		return agent.TextResult(err.Error()), nil
	}
	interactive := yes(shown["interactive"])
	if !interactive && args["await_reply"] == true {
		return agent.TextResult("This view has nothing to submit; call show_view with await_reply: false."), nil
	}
	if interactive && args["await_reply"] == false {
		return agent.TextResult("This view has controls to submit, so it waits for the user's answer; call show_view without await_reply: false."), nil
	}
	shown["kind"] = componentReceiptKind
	if interactive {
		if err := r.change(ctx, func(st *teamState) error {
			r.queueView(st, call, shown)
			return nil
		}); err != nil {
			return agent.ToolResult{}, err
		}
	}
	return r.shownViewResult(call, owner.BotID, shown), nil
}

func (r *Runtime) queueView(st *teamState, call agent.ToolCall, shown object) {
	card := object{"id": r.cfg.NewID(), "title": shown["title"], "view": shown["view"], "askedAt": r.now()}
	if call.CallID != "" {
		card["callId"] = call.CallID
	}
	st.objectField("views")[call.SessionID] = card
	st.touch("views")
}

func (r *Runtime) shownViewResult(call agent.ToolCall, botID string, shown object) agent.ToolResult {
	result := agent.TextResult(jsStringify(shown))
	if yes(shown["interactive"]) {
		r.botNotice(botID, object{"kind": "view", "sessionId": call.SessionID, "text": shown["title"]})
		result.ConcludesTurn = true
	}
	return result
}

func validComponentValue(value any, kind string) bool {
	switch kind {
	case "string":
		text, ok := value.(string)
		return ok && utf16Length(text) <= 600
	case "number":
		n, ok := value.(float64)
		return ok && !math.IsNaN(n) && !math.IsInf(n, 0)
	case "boolean":
		_, ok := value.(bool)
		return ok
	default:
		return false
	}
}

// answerComponentView claims the displayed card before handing its answer back.
func (r *Runtime) answerComponentView(ctx context.Context, body object) error {
	ref, id := str(body["sessionId"]), str(body["viewId"])
	if ref == "" || id == "" {
		return invalid("Nothing to send")
	}
	part, err := r.target(ref)
	if err != nil {
		return err
	}
	var pending, reply object
	err = r.change(ctx, func(st *teamState) error {
		views := obj(st.fields["views"])
		pending = obj(views[part])
		if pending == nil || pending["id"] != id {
			return refusal{"bot/stale", "This view is no longer open"}
		}
		action := str(body["action"])
		values, err := validateComponentAnswer(obj(pending["view"]), action, obj(body["values"]))
		if err != nil {
			return err
		}
		callID := firstString(pending["callId"], pending["id"])
		reply = object{"kind": "answer_to_pending_view", "tool": "show_view", "callId": callID,
			"views":   []object{{"id": id, "title": pending["title"], "view": pending["view"]}},
			"answers": []object{{"id": id, "action": action, "values": values}}}
		delete(views, part)
		st.touch("views")
		return nil
	})
	if err != nil {
		return err
	}
	source := object{"kind": turns.KindQuestionReply, "callId": reply["callId"], "outcome": "answered"}
	message := llm.Message{ID: r.cfg.NewID(), Role: llm.RoleUser, Content: []llm.Block{llm.Text(jsStringify(reply))}, Source: mustJSON(source)}
	if err := r.engine.Followup(ctx, part, message); err != nil {
		_ = r.change(context.WithoutCancel(ctx), func(st *teamState) error {
			views := st.objectField("views")
			if views[part] == nil {
				views[part] = pending
				st.touch("views")
			}
			return nil
		})
		return err
	}
	return nil
}

func (r *Runtime) dismissComponentView(ctx context.Context, part string) error {
	return r.change(ctx, func(st *teamState) error {
		views := obj(st.fields["views"])
		card := obj(views[part])
		if card == nil {
			return nil
		}
		closeComponentView(st, part, card, "dismissed")
		delete(views, part)
		st.touch("views")
		return nil
	})
}

func closeComponentView(st *teamState, part string, card object, outcome string) {
	closed := st.objectField("closedCards")
	if obj(closed[part]) == nil {
		closed[part] = object{}
	}
	obj(closed[part])[firstString(card["callId"], card["id"])] = outcome
	st.touch("closedCards")
}
