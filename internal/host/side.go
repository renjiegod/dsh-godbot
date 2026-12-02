package host

import (
	"context"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/turns"
)

type sideRuntime struct {
	mu           sync.Mutex
	flights      map[string]context.CancelFunc
	jobs         sync.WaitGroup
	lastActivity time.Time
	stopped      bool
}

func (s *sideRuntime) close() {
	s.mu.Lock()
	s.stopped = true
	for _, cancel := range s.flights {
		cancel()
	}
	s.mu.Unlock()
	s.jobs.Wait()
}

var sideFileID = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func (r *Runtime) sideList(st *teamState, botID string) []object {
	if value, ok := obj(st.fields["sideChats"])[botID]; ok {
		return objects(value)
	}
	if !sideFileID.MatchString(botID) {
		return nil
	}
	root, err := os.OpenRoot(r.home.Dir)
	if err != nil {
		return nil
	}
	defer root.Close()
	f, err := root.Open("side/" + botID + ".json")
	if err != nil {
		return nil
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() > 8<<20 {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(f, 8<<20))
	var chats []object
	if err == nil && decode(raw, &chats) == nil {
		for _, chat := range chats {
			if chat == nil {
				continue
			}
			if chat["entries"] == nil {
				chat["entries"] = []object{}
			}
			for _, entry := range objects(chat["entries"]) {
				if entry["status"] == "answering" {
					entry["status"], entry["error"], entry["finishedAt"] = "failed", "Godbot restarted while answering.", r.now()
				}
			}
		}
	}
	return slices.DeleteFunc(chats, func(chat object) bool { return chat == nil })
}

func (r *Runtime) recoverSideChats(ctx context.Context) error {
	return r.change(ctx, func(st *teamState) error {
		for _, value := range obj(st.fields["sideChats"]) {
			for _, chat := range objects(value) {
				for _, entry := range objects(chat["entries"]) {
					if entry["status"] == "answering" {
						entry["status"], entry["error"], entry["finishedAt"] = "failed", "Godbot restarted while answering.", r.now()
						st.touch("sideChats")
					}
				}
			}
		}
		return nil
	})
}

func (r *Runtime) sideEndpoint(ctx context.Context, caller team.Caller, endpoint string, body object) team.Reply {
	if !caller.IsOwner() {
		return team.Failure("bot/refused", "Side chats require the profile owner.")
	}
	s := &r.sides
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return reply(nil, errHostStopping)
	}
	switch endpoint {
	case "side-new", "side-ask":
		if str(body["sessionId"]) == "" {
			return team.Failure("bot/invalid", "Choose a Bot.")
		}
		return r.openSideChat(ctx, endpoint == "side-ask", body)
	default:
		if str(body["chatId"]) == "" || endpoint == "side-cancel" && str(body["entryId"]) == "" {
			return team.Failure("bot/invalid", "Choose a side chat and question.")
		}
		return r.endSideChat(ctx, endpoint == "side-close", str(body["chatId"]), str(body["entryId"]))
	}
}

func (r *Runtime) openSideChat(ctx context.Context, ask bool, body object) team.Reply {
	ref, question := str(body["sessionId"]), strings.TrimSpace(str(body["text"]))
	if ask && question == "" {
		return team.Failure("bot/invalid", "Write a question.")
	}
	chatID, entryID := str(body["chatId"]), r.cfg.NewID()
	botID, part := "", ""
	r.read(func(st *teamState) {
		owner := st.idx.owners[ref]
		if st.bot(ref) != nil {
			owner = turns.Owner{Kind: turns.PrivateChat, BotID: ref}
		}
		bot := st.bot(owner.BotID)
		if bot != nil && (owner.Kind == turns.PrivateChat || owner.Kind == turns.PastPart && owner.RoomID == "") {
			botID, part = owner.BotID, ref
			if st.bot(ref) != nil || owner.Kind == turns.PastPart {
				part = currentPart(bot)
			}
		}
	})
	if botID == "" {
		return team.Failure("bot/refused", "Side chat is only available in a Bot's private chat.")
	}
	var request llm.Request
	if ask {
		var err error
		request, err = r.loop.SideRequest(ctx, part)
		if err != nil {
			return team.Failure("bot/refused", r.redactStored(err.Error()))
		}
	}
	var prior []llm.Message
	err := r.change(ctx, func(st *teamState) error {
		if st.bot(botID) == nil {
			return refused("This Bot is no longer here.")
		}

		chats := r.sideList(st, botID)
		var selected object
		if ask && chatID != "" {
			for _, chat := range chats {
				if chat["id"] == chatID {
					selected = chat
					break
				}
			}
			if selected == nil {
				return refused("This side chat is no longer here.")
			}
		} else if ask && yes(body["recent"]) {
			for _, chat := range chats {
				if slices.ContainsFunc(objects(chat["entries"]), sideAnswering) {
					continue
				}
				if selected == nil || num(chat["updatedAt"]) > num(selected["updatedAt"]) {
					selected = chat
				}
			}
		}
		if selected == nil {
			selected = object{"id": r.cfg.NewID(), "botId": botID, "createdAt": r.now(), "updatedAt": r.now(), "entries": []object{}}
			chats = append(chats, selected)
		}
		chatID = str(selected["id"])
		if ask {
			entries := objects(selected["entries"])
			if slices.ContainsFunc(entries, sideAnswering) {
				return refused("Wait for the answer, or cancel it.")
			}
			for _, entry := range entries {
				if entry["status"] == "done" {
					prior = append(prior, llm.Message{Role: llm.RoleUser, Content: []llm.Block{llm.Text(str(entry["question"]))}},
						llm.Message{Role: llm.RoleAssistant, Content: []llm.Block{llm.Text(str(entry["answer"]))}})
				}
			}
			selected["entries"] = append(entries, object{"id": entryID, "status": "answering", "question": question, "answer": "", "createdAt": r.now()})
			selected["updatedAt"] = r.now()
		}
		st.objectField("sideChats")[botID] = chats
		st.touch("sideChats")
		return nil
	})
	if err != nil {
		return reply(nil, err)
	}
	result := object{"chatId": chatID}
	if ask {
		result["entryId"] = entryID
		r.runSideChat(botID, chatID, entryID, request, prior, question)
	}
	return team.Success(result)
}

func sideAnswering(item object) bool { return item["status"] == "answering" }

func (r *Runtime) runSideChat(botID, chatID, entryID string, request llm.Request, prior []llm.Message, question string) {
	s := &r.sides
	ctx, cancel := context.WithCancel(r.ctx)
	if s.flights == nil {
		s.flights = map[string]context.CancelFunc{}
	}
	s.flights[entryID] = cancel
	s.lastActivity = r.cfg.Now()
	s.jobs.Add(1)
	go func() {
		defer cancel()
		defer s.jobs.Done()
		text, err := r.loop.AnswerSide(ctx, request, prior, question)
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.flights, entryID)
		s.lastActivity = r.cfg.Now()
		if ctx.Err() != nil || s.stopped {
			return
		}
		answer := r.redactStored(text)
		var failure string
		if err != nil {
			failure = r.redactStored(err.Error())
		}
		_ = r.change(ctx, func(st *teamState) error {
			if st.bot(botID) == nil {
				return nil
			}
			for _, chat := range objects(obj(st.fields["sideChats"])[botID]) {
				if chat["id"] != chatID {
					continue
				}
				for _, entry := range objects(chat["entries"]) {
					if entry["id"] != entryID || !sideAnswering(entry) {
						continue
					}
					entry["status"], entry["answer"], entry["finishedAt"] = "done", answer, r.now()
					if err != nil {
						entry["status"], entry["error"] = "failed", failure
					}
					chat["updatedAt"] = r.now()
					st.touch("sideChats")
					return nil
				}
			}
			return nil
		})
	}()
}

func (r *Runtime) endSideChat(ctx context.Context, closeChat bool, chatID, entryID string) team.Reply {
	var cancellations []string
	err := r.change(ctx, func(st *teamState) error {
		for _, bot := range st.all("bots") {
			botID := str(bot["id"])
			chats := r.sideList(st, botID)
			for i, chat := range chats {
				if chat["id"] != chatID {
					continue
				}
				if closeChat {
					for _, entry := range objects(chat["entries"]) {
						if sideAnswering(entry) {
							cancellations = append(cancellations, str(entry["id"]))
						}
					}
					st.objectField("sideChats")[botID] = slices.Delete(chats, i, i+1)
					st.touch("sideChats")
					return nil
				}
				for _, entry := range objects(chat["entries"]) {
					if entry["id"] != entryID {
						continue
					}
					if sideAnswering(entry) {
						entry["status"], entry["finishedAt"] = "cancelled", r.now()
						chat["updatedAt"] = r.now()
						cancellations = append(cancellations, entryID)
						st.objectField("sideChats")[botID] = chats
						st.touch("sideChats")
					}
					return nil
				}
				return refused("This side question is no longer here.")
			}
		}
		if closeChat {
			return nil
		}
		return refused("This side chat is no longer here.")
	})
	if err != nil {
		return reply(nil, err)
	}
	for _, id := range cancellations {
		if cancel := r.sides.flights[id]; cancel != nil {
			cancel()
		}
	}
	if closeChat {
		return team.Success(object{})
	}
	return team.Success(object{"answering": len(cancellations) > 0})
}
