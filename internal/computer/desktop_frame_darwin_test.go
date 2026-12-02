//go:build darwin && cgo

package computer

import (
	"context"
	"errors"
	"testing"
)

func TestMacWindowFrameRejectsUnselectedOrIncompleteSources(t *testing.T) {
	selected := macFrameWindow{id: 91, generation: 3, width: 3, height: 2}
	for _, test := range []struct {
		name             string
		selected, source macFrameWindow
		complete         bool
		err              error
	}{
		{"missing window", macFrameWindow{}, macFrameWindow{}, true, errMacFrameWindow},
		{"other window", selected, macFrameWindow{id: 92, generation: 3, width: 3, height: 2}, true, errMacFrameWindow},
		{"stale selection", selected, macFrameWindow{id: 91, generation: 2, width: 3, height: 2}, true, errMacFrameWindow},
		{"incomplete sample", selected, selected, false, errMacFrameData},
		{"absent sample", selected, selected, true, errMacFrameData},
		{"oversized selection", macFrameWindow{id: 91, generation: 3, width: macFrameMaxSide + 1, height: 1},
			macFrameWindow{id: 91, generation: 3, width: macFrameMaxSide + 1, height: 1}, true, errMacFrameData},
	} {
		t.Run(test.name, func(t *testing.T) {
			frame, err := copyMacWindowFrame(t.Context(), test.selected, test.source, test.complete, nil)
			if !errors.Is(err, test.err) || frame.bgra != nil {
				t.Fatalf("unexpected sample result: %v", err)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	frame, err := copyMacWindowFrame(ctx, selected, selected, true, nil)
	if !errors.Is(err, context.Canceled) || frame.bgra != nil {
		t.Fatalf("cancelled sample returned a frame: %v", err)
	}
}

func TestMacWindowFrameBoundsNativeStride(t *testing.T) {
	if span, err := macFrameSpan(12, 2, 20, 40); span != 32 || err != nil {
		t.Fatalf("unexpected padded BGRA span %d: %v", span, err)
	}
	for _, test := range []struct {
		name         string
		stride, size uint64
	}{
		{"short stride", 11, 40},
		{"short buffer", 20, 31},
		{"oversized stride", macFrameMaxSource + 1, macFrameMaxSource},
		{"oversized buffer", 20, macFrameMaxSource + 1},
		{"overflowing metadata", ^uint64(0), ^uint64(0)},
	} {
		t.Run(test.name, func(t *testing.T) {
			if span, err := macFrameSpan(12, 2, test.stride, test.size); span != 0 || !errors.Is(err, errMacFrameData) {
				t.Fatalf("unsafe row span accepted: %d %v", span, err)
			}
		})
	}
}
