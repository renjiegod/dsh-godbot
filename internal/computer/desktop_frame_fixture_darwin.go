//go:build darwin && cgo && godbot_mac_frame_fixture

package computer

/*
#include <CoreMedia/CoreMedia.h>
#include <CoreVideo/CoreVideo.h>
#include <stdlib.h>

static void gbReleaseFixturePixels(void *unused, const void *bytes) {
	free((void *)bytes);
}

static void *gbCreateFixtureSample(size_t width, size_t height, OSType pixelFormat, size_t stride, void *bytes) {
	CVPixelBufferRef pixel = NULL;
	if (CVPixelBufferCreateWithBytes(kCFAllocatorDefault, width, height, pixelFormat,
		bytes, stride, gbReleaseFixturePixels, NULL, NULL, &pixel) != kCVReturnSuccess) {
		free(bytes);
		return NULL;
	}
	CMVideoFormatDescriptionRef format = NULL;
	CMSampleBufferRef sample = NULL;
	if (CMVideoFormatDescriptionCreateForImageBuffer(kCFAllocatorDefault, pixel, &format) == noErr) {
		CMSampleTimingInfo timing = {.duration = CMTimeMake(1, 15),
			.presentationTimeStamp = kCMTimeZero, .decodeTimeStamp = kCMTimeInvalid};
		if (CMSampleBufferCreateReadyWithImageBuffer(kCFAllocatorDefault, pixel, format, &timing, &sample) != noErr) {
			sample = NULL;
		}
		CFRelease(format);
	}
	CFRelease(pixel);
	return (void *)sample;
}

static void gbReleaseFixtureSample(void *value) { CFRelease((CMSampleBufferRef)value); }
static void gbInvalidateFixtureSample(void *value) { CMSampleBufferInvalidate((CMSampleBufferRef)value); }
*/
import "C"
import "unsafe"

const (
	macFixtureBGRA = C.kCVPixelFormatType_32BGRA
	macFixtureARGB = C.kCVPixelFormatType_32ARGB
)

func makeMacFixtureSample(width, height, format, stride int, pixels []byte) unsafe.Pointer {
	return C.gbCreateFixtureSample(C.size_t(width), C.size_t(height), C.OSType(format), C.size_t(stride), C.CBytes(pixels))
}

func releaseMacFixtureSample(sample unsafe.Pointer) { C.gbReleaseFixtureSample(sample) }

func invalidateMacFixtureSample(sample unsafe.Pointer) { C.gbInvalidateFixtureSample(sample) }
