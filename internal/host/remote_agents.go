package host

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/renjiegod/godbot/internal/agui"
	"github.com/renjiegod/godbot/internal/llm"
)

const (
	remoteAgentField = "remoteAgents"
	remoteProvider   = "ag-ui-"
	remoteModel      = "default"
)

type remoteAgent struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Endpoint     string `json:"endpoint"`
	UsesToken    bool   `json:"usesToken"`
	CredentialID string `json:"credentialId,omitempty"`
}

func (a remoteAgent) provider() string { return remoteProvider + a.ID }
func (a remoteAgent) ref() string      { return a.provider() + "/" + remoteModel }

func remoteRef(ref string) bool {
	return strings.HasPrefix(ref, remoteProvider) || strings.HasPrefix(ref, "remote-agent/")
}

func (a remoteAgent) secret() string {
	return "GODBOT_REMOTE_" + strings.ToUpper(firstString(a.CredentialID, a.ID))
}

func (st *teamState) remoteAgents() []remoteAgent {
	var agents []remoteAgent
	_ = json.Unmarshal(mustJSON(st.fields[remoteAgentField]), &agents)
	return agents
}

func (st *teamState) modelStillAvailable(ref string) bool {
	return !remoteRef(ref) || slices.ContainsFunc(st.remoteAgents(), func(entry remoteAgent) bool { return entry.ref() == ref })
}

func (r *Runtime) remoteEntry(provider string) (remoteAgent, bool) {
	var selected remoteAgent
	r.read(func(st *teamState) {
		for _, entry := range st.remoteAgents() {
			if entry.provider() == provider {
				selected = entry
				return
			}
		}
	})
	return selected, selected.ID != ""
}

func (r *Runtime) remoteAgentsView() object {
	agents := []object{}
	r.read(func(st *teamState) {
		for _, entry := range st.remoteAgents() {
			agents = append(agents, object{
				"id": entry.ID, "name": entry.Name, "endpoint": entry.Endpoint,
				"usesToken": entry.UsesToken, "route": entry.ref(),
			})
		}
	})
	return object{"version": 1, "agents": agents}
}

func (r *Runtime) remoteDispatch(ctx context.Context, req object) (any, error) {
	switch str(req["action"]) {
	case "remote-agents.events":
		if _, ok := (teamView{r}).Bot(r.botOfSession(str(req["sessionId"]))); !ok {
			return nil, refused("未知的 Bot 会话")
		}
		return r.remoteEvents(ctx, req)
	case "remote-agents.list":
		return r.remoteAgentsView(), nil
	case "remote-agents.save", "remote-agents.remove":
		r.remoteMu.Lock()
		defer r.remoteMu.Unlock()
		if err := r.changeRemoteAgent(ctx, req); err != nil {
			return nil, err
		}
		return r.remoteAgentsView(), nil
	default:
		return nil, refused("未知的远程 Agent 操作")
	}
}

func (r *Runtime) changeRemoteAgent(ctx context.Context, req object) error {
	var agents []remoteAgent
	r.read(func(st *teamState) { agents = st.remoteAgents() })
	id := str(req["id"])
	at := slices.IndexFunc(agents, func(agent remoteAgent) bool { return agent.ID == id })
	if id != "" && at < 0 {
		return refused("远程 Agent 已不存在")
	}
	var previous remoteAgent
	if at >= 0 {
		previous = agents[at]
	}
	if str(req["action"]) == "remote-agents.remove" {
		if at < 0 {
			return refused("请选择远程 Agent")
		}
		if err := r.saveRemoteAgents(ctx, slices.Delete(agents, at, at+1), previous.ref()); err != nil {
			return err
		}
		if previous.UsesToken {
			_ = r.deleteSecret(ctx, previous.secret())
		}
		return nil
	}
	if at < 0 && len(agents) >= 80 {
		return refused("远程 Agent 目录已满")
	}
	name := policyToken(req["name"], 100)
	if name == "" {
		return refused("请输入 1 至 100 字的远程 Agent 名称")
	}
	endpoint, err := agui.ParseEndpoint(str(req["endpoint"]), r.cfg.RemotePrivateOrigins)
	if err != nil {
		return refused(err.Error())
	}
	input, tokenSupplied := req["token"]
	token, validToken := input.(string)
	if tokenSupplied && (!validToken || utf16Length(token) > 4096 ||
		strings.IndexFunc(token, func(char rune) bool { return char < 0x20 || char == 0x7f }) >= 0) {
		return refused("无效的远程 Agent 凭据")
	}
	if previous.UsesToken && previous.Endpoint != endpoint.String() && !tokenSupplied {
		return refused("变更执行地址时请重新填写凭据，或明确选择清除")
	}
	entry := previous
	if at < 0 {
		entry.ID = strings.ReplaceAll(r.cfg.NewID(), "-", "")
	}
	entry.Name, entry.Endpoint = name, endpoint.String()
	if tokenSupplied {
		entry.UsesToken = token != ""
		entry.CredentialID = ""
		if entry.UsesToken {
			entry.CredentialID = strings.ReplaceAll(r.cfg.NewID(), "-", "")
			if err := r.setSecret(ctx, entry.secret(), token, "远程 Agent · "+name); err != nil {
				return err
			}
		}
	}
	if at < 0 {
		agents = append(agents, entry)
	} else {
		agents[at] = entry
	}
	if err := r.saveRemoteAgents(ctx, agents, ""); err != nil {
		if token != "" {
			_ = r.deleteSecret(context.WithoutCancel(ctx), entry.secret())
		}
		return err
	}
	if tokenSupplied && previous.UsesToken {
		_ = r.deleteSecret(context.WithoutCancel(ctx), previous.secret())
	}
	return nil
}

func (r *Runtime) saveRemoteAgents(ctx context.Context, agents []remoteAgent, removingRef string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if removingRef != "" {
		for _, bot := range r.st.all("bots") {
			if bot["model"] == removingRef || bot["appliedModel"] == removingRef {
				return refused("请先更换使用此远程 Agent 的 Bot")
			}
		}
	}
	if agents == nil {
		agents = []remoteAgent{}
	}
	return r.replaceTeamFieldLocked(ctx, remoteAgentField, agents)
}

func remoteModelInfo(provider, model string, entry remoteAgent) llm.ModelInfo {
	return llm.ModelInfo{Provider: provider, ID: model, Name: entry.Name, InputModalities: []string{"text"}}
}
