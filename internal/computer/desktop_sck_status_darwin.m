//go:build darwin && cgo && godbot_mac_capture_native

#import <CoreMedia/CoreMedia.h>
#import <ScreenCaptureKit/SCStream.h>
#include "desktop_sck_status_darwin.h"

int gbMacSCKFrameStatus(void *value) {
    CMSampleBufferRef sample = (CMSampleBufferRef)value;
    if (!sample || CFGetTypeID(sample) != CMSampleBufferGetTypeID() ||
        !CMSampleBufferIsValid(sample)) {
        return GBSCKDropFrame;
    }
    if (@available(macOS 12.3, *)) {
        CFArrayRef attachments = CMSampleBufferGetSampleAttachmentsArray(sample, false);
        if (!attachments || CFArrayGetCount(attachments) != 1) {
            return GBSCKDropFrame;
        }
        CFDictionaryRef entry = CFArrayGetValueAtIndex(attachments, 0);
        if (!entry || CFGetTypeID(entry) != CFDictionaryGetTypeID()) {
            return GBSCKDropFrame;
        }
        CFNumberRef status = CFDictionaryGetValue(entry, (__bridge CFStringRef)SCStreamFrameInfoStatus);
        int32_t frameStatus;
        if (!status || CFGetTypeID(status) != CFNumberGetTypeID() ||
            CFNumberIsFloatType(status) ||
            !CFNumberGetValue(status, kCFNumberSInt32Type, &frameStatus)) {
            return GBSCKDropFrame;
        }
        switch (frameStatus) {
        case SCFrameStatusComplete:
            return GBSCKCompleteFrame;
        case SCFrameStatusBlank:
        case SCFrameStatusSuspended:
        case SCFrameStatusStopped:
            return GBSCKStoppedFrame;
        default:
            break;
        }
    }
    return GBSCKDropFrame;
}
