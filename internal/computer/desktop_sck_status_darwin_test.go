//go:build darwin && cgo && godbot_mac_capture_native && godbot_mac_frame_fixture

package computer

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
)

func TestMacScreenCaptureKitSampleGate(t *testing.T) {
	selected := macCaptureFixtureSelection()
	data := []byte{0x19, 0x44, 0x82, 0xff, 0x0b, 0x1f, 0x2f, 0xff}
	for _, test := range []struct {
		name               string
		status             int
		delivered, stopped bool
	}{
		{"complete", 0, true, false},
		{"idle", 1, false, false},
		{"started", 2, false, false},
		{"blank", 3, false, true},
		{"suspended", 4, false, true},
		{"stopped", 5, false, true},
		{"unknown", 6, false, false},
		{"malformed type", -1, false, false},
		{"missing metadata", -2, false, false},
		{"fractional status", -3, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			grant := macCaptureGrant{selected, time.Now().Add(time.Minute)}
			source := newMacCaptureFixture()
			close(source.allow)
			capture, err := beginMacWindowCapture(t.Context(), selected, func() macCaptureGrant { return grant }, source)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = capture.stop(context.Background()) })
			waitMacCaptureStarted(t, capture)
			output := macScreenCaptureKitOutput(selected.window, source.received, source.failed)
			sample := makeMacFixtureSample(2, 1, macFixtureBGRA, 8, data)
			if sample == nil {
				t.Fatal("could not allocate a synthetic CoreMedia sample")
			}
			defer releaseMacFixtureSample(sample)
			if test.stopped {
				if !setMacSCKFixtureStatus(sample, 0) {
					t.Fatal("could not attach the complete status to a queued frame")
				}
				output(sample)
			}
			if test.status != -2 && !setMacSCKFixtureStatus(sample, test.status) {
				t.Fatal("could not attach ScreenCaptureKit frame status to the synthetic sample")
			}
			output(sample)
			if test.stopped {
				waitMacCapture(t, capture.done)
				if frame, err := capture.take(); !errors.Is(err, errMacCaptureSuspended) || len(frame.bgra) != 0 {
					t.Fatalf("ScreenCaptureKit source suspension did not halt the lease: %v", err)
				}
				return
			}
			if frame, err := capture.take(); err != nil || test.delivered != bytes.Equal(frame.bgra, data) {
				t.Fatalf("unexpected sample admission: %t %v", len(frame.bgra) != 0, err)
			}
		})
	}
}
