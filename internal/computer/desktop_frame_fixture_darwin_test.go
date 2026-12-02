//go:build darwin && cgo && godbot_mac_frame_fixture

package computer

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"testing"
)

func TestMacWindowFrameCopiesOnlySyntheticSelectedPixels(t *testing.T) {
	selected := macFrameWindow{id: 213, generation: 5, width: 3, height: 2}
	first := []byte{0x31, 0x72, 0xd3, 0xff, 0x05, 0x53, 0x08, 0xff, 0xf1, 0x25, 0x9c, 0xff}
	second := []byte{0x61, 0x22, 0x92, 0xff, 0x13, 0x83, 0x56, 0x80, 0x21, 0x05, 0x39, 0xff}
	padded := make([]byte, 40)
	for i := range padded {
		padded[i] = 0xee
	}
	copy(padded, first)
	copy(padded[20:], second)
	sample := makeMacFixtureSample(3, 2, macFixtureBGRA, 20, padded)
	if sample == nil {
		t.Fatal("could not allocate synthetic CoreMedia sample")
	}
	other := selected
	other.id++
	stale := selected
	stale.generation--
	for _, test := range []struct {
		name   string
		source macFrameWindow
	}{
		{"other synthetic window", other},
		{"stale synthetic stream", stale},
	} {
		t.Run(test.name, func(t *testing.T) {
			frame, err := copyMacWindowFrame(t.Context(), selected, test.source, true, sample)
			if frame.bgra != nil || !errors.Is(err, errMacFrameWindow) {
				t.Fatalf("unselected window exposed synthetic pixels: %v", err)
			}
		})
	}
	frame, err := copyMacWindowFrame(t.Context(), selected, selected, true, sample)
	releaseMacFixtureSample(sample)
	want := append(bytes.Clone(first), second...)
	if frame.window != selected || err != nil || !bytes.Equal(frame.bgra, want) {
		t.Fatalf("unexpected copied BGRA data after releasing sample: %x %v", frame.bgra, err)
	}
	t.Logf("synthetic window %d revision %d %dx%d BGRA SHA-256 %x",
		selected.id, selected.generation, frame.window.width, frame.window.height, sha256.Sum256(frame.bgra))

	for _, test := range []struct {
		name          string
		width, format int
		invalidate    bool
	}{
		{"incorrect dimensions", 4, macFixtureBGRA, false},
		{"incorrect pixel order", 3, macFixtureARGB, false},
		{"invalidated sample", 3, macFixtureBGRA, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			sample := makeMacFixtureSample(test.width, 2, test.format, 20, padded)
			if sample == nil {
				t.Fatal("could not allocate synthetic sample")
			}
			defer releaseMacFixtureSample(sample)
			if test.invalidate {
				invalidateMacFixtureSample(sample)
			}
			frame, err := copyMacWindowFrame(t.Context(), selected, selected, true, sample)
			if frame.bgra != nil || !errors.Is(err, errMacFrameData) {
				t.Fatalf("invalid native sample was accepted: %v", err)
			}
		})
	}
}
