package agent

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/turns"
)

// The journal keeps the receipt. Only the adjacent model request gets the
// image, and a restart or a new turn cannot recover it from the history.
type nextToolImages struct {
	turn, step      int64
	provider, model string
	byMessage       map[string]*ToolImage
}

func (x *Executor) keepToolImages(ctx context.Context, step *turns.Step, route Route, images *nextToolImages) {
	if images == nil {
		return
	}
	images.turn, images.step = step.Turn, step.Number+1
	images.provider, images.model = route.Provider, route.Model
	sid := step.SessionID
	x.mu.Lock()
	if x.toolImages == nil {
		x.toolImages = map[string]*nextToolImages{}
	}
	x.toolImages[sid].discard()
	x.toolImages[sid] = images
	x.mu.Unlock()
	context.AfterFunc(ctx, func() {
		x.mu.Lock()
		defer x.mu.Unlock()
		if x.toolImages[sid] == images {
			delete(x.toolImages, sid)
			images.discard()
		}
	})
}

func (x *Executor) takeToolImages(step *turns.Step) *nextToolImages {
	x.mu.Lock()
	images := x.toolImages[step.SessionID]
	delete(x.toolImages, step.SessionID)
	x.mu.Unlock()
	if images != nil && (images.turn != step.Turn || images.step != step.Number) {
		images.discard()
		return nil
	}
	return images
}

func (images *nextToolImages) discard() {
	if images != nil {
		for _, image := range images.byMessage {
			clear(image.Data)
		}
	}
}

func (images *nextToolImages) allowed() bool {
	for _, image := range images.byMessage {
		if image.Allowed == nil || !image.Allowed() {
			return false
		}
	}
	return true
}

func (images *nextToolImages) apply(req *llm.Request) bool {
	if images == nil || req.Provider != images.provider || req.Model != images.model {
		return false
	}
	resolved := map[string]*ToolImage{}
	for i, message := range req.Messages {
		image := images.byMessage[message.ID]
		if image == nil || message.Role != llm.RoleTool || image.Allowed == nil || !image.Allowed() {
			continue
		}
		ref := mustJSON("godbot:tool-image:" + message.ID)
		resolved[string(ref)] = image
		req.Messages[i].Content = append(slices.Clone(message.Content), llm.Block{Type: llm.BlockImage, Attachment: ref})
	}
	if len(resolved) == 0 {
		return false
	}
	req.PinModel = true
	req.Tools = nil
	resolve := req.ResolveImage
	req.ResolveImage = func(ctx context.Context, ref json.RawMessage) (llm.Image, error) {
		if image := resolved[string(ref)]; image != nil {
			if !image.Allowed() {
				return llm.Image{}, context.Canceled
			}
			return image.Image, nil
		}
		return resolve(ctx, ref)
	}
	return true
}
