package host

import (
	"context"
	"runtime"
	"slices"
	"strings"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// prompts is agent.Prompts over the team: the Bot a session belongs to, from its
// record (core/prompt.js reads the same fields).
type prompts struct{ r *Runtime }

var _ agent.Prompts = prompts{}

func (p prompts) Persona(sessionID string) (agent.Persona, bool) {
	var persona agent.Persona
	var ok bool
	p.r.read(func(st *teamState) {
		owner := st.idx.owners[sessionID]
		if owner.Kind == turns.PastPart || (owner.BotID == "" && owner.RoomID == "") {
			return
		}
		if owner.BotID == "" {
			persona, ok = agent.Persona{Name: str(st.room(owner.RoomID)["name"]), Relay: true}, true
			return
		}
		bot := st.bot(owner.BotID)
		if bot == nil {
			return
		}
		model := firstString(bot["model"], bot["appliedModel"])
		persona = agent.Persona{
			Name: str(bot["name"]), Role: str(bot["role"]), Instructions: strings.TrimSpace(str(bot["instructions"])),
			Main: st.isMain(owner.BotID), LocalAgent: strings.HasPrefix(model, "local-"),
		}
		for _, room := range st.all("rooms") {
			if slices.Contains(strs(room["members"]), owner.BotID) {
				persona.InGroup = true
				break
			}
		}
		ok = true
	})
	return persona, ok
}

// Memory is the frozen memory section of a Bot session (core/memory.js
// sectionFor, order 645).
func (p prompts) Memory(sessionID string) string { return p.r.memory.sectionFor(sessionID) }

func (p prompts) Cwd(sessionID string) string { return parts(p).Cwd(sessionID) }

// MCPServers is the MCP section of a session's system prompt: the mounted
// connectors are every session's, as dsh registered them globally.
func (p prompts) MCPServers(string) string {
	if p.r.connectors == nil {
		return ""
	}
	return p.r.connectors.promptSection()
}

// platformFact is the runtime fact "Platform", as Node spells the OS.
func platformFact() string {
	switch runtime.GOOS {
	case "darwin", "linux", "freebsd", "openbsd":
		return runtime.GOOS
	case "windows":
		return "win32"
	}
	return runtime.GOOS
}

// files resolves the attachments a request carries through the home's store.
type files struct{ r *Runtime }

var _ agent.Attachments = files{}

func (f files) Image(_ context.Context, ref session.ImageRef) (llm.Image, error) {
	data, err := f.r.files.ReadImage(ref)
	if err != nil {
		return llm.Image{}, err
	}
	return llm.Image{MediaType: ref.MediaType, Data: data, Width: ref.Width, Height: ref.Height}, nil
}

func (f files) FilePath(ref session.FileRef) string {
	path, err := f.r.files.FilePath(ref)
	if err != nil {
		return ""
	}
	return path
}

func (f files) ImagePath(ref session.ImageRef) string {
	path, err := f.r.files.ImagePath(ref)
	if err != nil {
		return ""
	}
	return path
}
