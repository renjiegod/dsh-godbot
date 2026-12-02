//go:build darwin && cgo

package computer

/*
#cgo LDFLAGS: -framework CoreFoundation -framework CoreMedia -framework CoreVideo
#include <CoreMedia/CoreMedia.h>
#include <CoreVideo/CoreVideo.h>
#include <stdint.h>

typedef struct {
	CVPixelBufferRef pixel;
	const uint8_t *base;
	size_t stride;
	size_t size;
} GBMacLockedFrame;

static int gbLockWindowFrame(void *value, size_t width, size_t height, GBMacLockedFrame *out) {
	CMSampleBufferRef sample = (CMSampleBufferRef)value;
	if (!sample || CFGetTypeID(sample) != CMSampleBufferGetTypeID() ||
		!CMSampleBufferIsValid(sample) || !CMSampleBufferDataIsReady(sample) ||
		CMSampleBufferGetNumSamples(sample) != 1) {
		return 0;
	}
	CVPixelBufferRef pixel = CMSampleBufferGetImageBuffer(sample);
	if (!pixel || CFGetTypeID(pixel) != CVPixelBufferGetTypeID() ||
		CVPixelBufferIsPlanar(pixel) || CVPixelBufferGetPixelFormatType(pixel) != kCVPixelFormatType_32BGRA ||
		CVPixelBufferGetWidth(pixel) != width || CVPixelBufferGetHeight(pixel) != height ||
		CVPixelBufferLockBaseAddress(pixel, kCVPixelBufferLock_ReadOnly) != kCVReturnSuccess) {
		return 0;
	}
	out->pixel = pixel;
	out->base = CVPixelBufferGetBaseAddress(pixel);
	out->stride = CVPixelBufferGetBytesPerRow(pixel);
	out->size = CVPixelBufferGetDataSize(pixel);
	return 1;
}

static void gbUnlockWindowFrame(GBMacLockedFrame *frame) {
	CVPixelBufferUnlockBaseAddress(frame->pixel, kCVPixelBufferLock_ReadOnly);
}
*/
import "C"

import (
	"context"
	"errors"
	"unsafe"
)

const (
	macFrameMaxSide       = 1920
	macFrameBytesPerPixel = 4
	macFrameMaxSource     = 16 << 20
)

var (
	errMacFrameWindow = errors.New("macOS frame does not match the selected window")
	errMacFrameData   = errors.New("invalid or incomplete macOS BGRA frame")
)

type macFrameWindow struct {
	id            uint32
	generation    uint64
	width, height int
}

type macWindowFrame struct {
	window macFrameWindow
	bgra   []byte
}

// copyMacWindowFrame copies a borrowed CMSampleBuffer into owned, dense BGRA
// bytes. The source identity is the immutable window and generation associated
// with the caller's selected stream. The sample itself provides no authority
// for selecting a window. Currently only offline synthetic tests call this.
func copyMacWindowFrame(ctx context.Context, selected, source macFrameWindow, complete bool, sample unsafe.Pointer) (macWindowFrame, error) {
	if err := ctx.Err(); err != nil {
		return macWindowFrame{}, err
	}
	if selected != source || selected.id == 0 || selected.generation == 0 {
		return macWindowFrame{}, errMacFrameWindow
	}
	if !complete || selected.width < 1 || selected.height < 1 ||
		selected.width > macFrameMaxSide || selected.height > macFrameMaxSide {
		return macWindowFrame{}, errMacFrameData
	}

	var locked C.GBMacLockedFrame
	if C.gbLockWindowFrame(sample, C.size_t(selected.width), C.size_t(selected.height), &locked) == 0 {
		return macWindowFrame{}, errMacFrameData
	}
	defer C.gbUnlockWindowFrame(&locked)
	rowSize := selected.width * macFrameBytesPerPixel
	span, err := macFrameSpan(rowSize, selected.height, uint64(locked.stride), uint64(locked.size))
	if err != nil || locked.base == nil {
		return macWindowFrame{}, errMacFrameData
	}
	if err := ctx.Err(); err != nil {
		return macWindowFrame{}, err
	}
	sourceBGRA := unsafe.Slice((*byte)(unsafe.Pointer(locked.base)), span)
	stride := int(locked.stride)
	bgra := make([]byte, rowSize*selected.height)
	for y := range selected.height {
		if err := ctx.Err(); err != nil {
			return macWindowFrame{}, err
		}
		copy(bgra[y*rowSize:(y+1)*rowSize], sourceBGRA[y*stride:y*stride+rowSize])
	}
	if err := ctx.Err(); err != nil {
		return macWindowFrame{}, err
	}
	return macWindowFrame{window: selected, bgra: bgra}, nil
}

func macFrameSpan(rowSize, height int, stride, size uint64) (int, error) {
	if stride < uint64(rowSize) || stride > macFrameMaxSource || size > macFrameMaxSource {
		return 0, errMacFrameData
	}
	required := uint64(height-1)*stride + uint64(rowSize)
	if required > size {
		return 0, errMacFrameData
	}
	return int(required), nil
}
