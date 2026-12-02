package telegram

import (
	"context"
	"encoding/json"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type Chat struct {
	Key   string
	Kind  string // "direct" or "group"
	Title string
}

type Sender struct {
	ID   string
	Name string
}

type Message struct {
	Chat      Chat
	Sender    Sender
	MessageID int64
	Text      string
	Mentioned bool
	HasMedia  bool // this adapter leaves media retrieval to its caller
}

type Action struct {
	Chat       Chat
	Sender     Sender
	MessageID  int64
	CallbackID string
	Data       string
}

type Update struct {
	ID      int64
	Message *Message
	Action  *Action
}

type Batch struct {
	Updates    []Update
	NextOffset int64
}

type chatWire struct {
	ID    int64
	Type  string
	Title *string
}

type userWire struct {
	ID        int64
	Username  string
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	IsBot     bool   `json:"is_bot"`
}

type replyWire struct{ From userWire }

type messageWire struct {
	ID        int64 `json:"message_id"`
	Chat      chatWire
	From      userWire
	Text      *string
	Caption   *string
	Reply     *replyWire `json:"reply_to_message"`
	Photo     []json.RawMessage
	Document  json.RawMessage
	Video     json.RawMessage
	VideoNote json.RawMessage `json:"video_note"`
	Animation json.RawMessage
	Voice     json.RawMessage
	Audio     json.RawMessage
}

type actionWire struct {
	ID      string
	From    userWire
	Message *messageWire
	Data    string
}

type updateWire struct {
	ID      *int64 `json:"update_id"`
	Message *messageWire
	Action  *actionWire `json:"callback_query"`
}

func userName(user userWire) string {
	if user.Username != "" {
		return "@" + user.Username
	}
	if name := strings.TrimSpace(user.FirstName + " " + user.LastName); name != "" {
		return name
	}
	return decimalID(user.ID)
}

func decimalID(id int64) string {
	if id == 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}

func address(chat chatWire, user userWire) (Chat, Sender) {
	kind := "group"
	if chat.Type == "private" {
		kind = "direct"
	}
	name := userName(user)
	title := name
	if chat.Title != nil {
		title = *chat.Title
	}
	return Chat{Key: decimalID(chat.ID), Kind: kind, Title: title}, Sender{ID: decimalID(user.ID), Name: name}
}

var groupCommand = regexp.MustCompile("^/\\w+@")

func mapMessage(w *messageWire, account Account) *Message {
	chat, from := address(w.Chat, w.From)
	text := ""
	switch {
	case w.Text != nil:
		text = *w.Text
	case w.Caption != nil:
		text = *w.Caption
	}
	mentioned := false
	if chat.Kind == "group" && account.Name != "" {
		// A valid mention entity contains the account's @name in the text.
		// Compare whole strings without slicing Telegram's UTF-16 offsets.
		mentioned = strings.Contains(text, account.Name) ||
			(w.Reply != nil && w.Reply.From.IsBot && "@"+w.Reply.From.Username == account.Name) ||
			(groupCommand.MatchString(text) && strings.Contains(strings.ToLower(text), strings.ToLower(account.Name)))
		text = strings.Join(strings.Fields(strings.ReplaceAll(text, account.Name, " ")), " ")
	}
	media := len(w.Photo) > 0
	for _, field := range []json.RawMessage{w.Document, w.Video, w.VideoNote, w.Animation, w.Voice, w.Audio} {
		media = media || len(field) > 0 && string(field) != "null"
	}
	return &Message{Chat: chat, Sender: from, MessageID: w.ID, Text: text, Mentioned: mentioned, HasMedia: media}
}

// Poll reads one batch and proposes a new cursor. The caller owns persistence
// and acknowledges the cursor by supplying it to a subsequent Poll. Duplicate
// and older IDs are ignored; a failed request never advances the cursor.
func (c *Client) Poll(ctx context.Context, offset int64, account Account) (Batch, error) {
	if offset < 0 {
		return Batch{}, ErrInvalid
	}
	input := map[string]any{"offset": offset, "timeout": pollSeconds, "allowed_updates": []string{"message", "callback_query"}}
	var response []updateWire
	if err := c.read(ctx, "getUpdates", input, pollTimeout, &response); err != nil {
		return Batch{NextOffset: offset}, err
	}
	for _, item := range response {
		if item.ID == nil || *item.ID < 0 || *item.ID == math.MaxInt64 {
			return Batch{NextOffset: offset}, &APIError{Method: "getUpdates"}
		}
	}
	slices.SortStableFunc(response, func(a, b updateWire) int {
		switch {
		case *a.ID < *b.ID:
			return -1
		case *a.ID > *b.ID:
			return 1
		default:
			return 0
		}
	})
	batch := Batch{NextOffset: offset}
	for _, item := range response {
		if *item.ID < batch.NextOffset {
			continue
		}
		next := Update{ID: *item.ID}
		batch.NextOffset = next.ID + 1
		switch {
		case item.Message != nil && item.Message.Chat.ID != 0:
			next.Message = mapMessage(item.Message, account)
		case item.Action != nil && item.Action.Message != nil && item.Action.Message.Chat.ID != 0:
			chat, from := address(item.Action.Message.Chat, item.Action.From)
			next.Action = &Action{Chat: chat, Sender: from, MessageID: item.Action.Message.ID,
				CallbackID: item.Action.ID, Data: item.Action.Data}
		default:
			continue
		}
		batch.Updates = append(batch.Updates, next)
	}
	return batch, nil
}
