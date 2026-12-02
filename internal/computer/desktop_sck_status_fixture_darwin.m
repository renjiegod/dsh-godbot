//go:build darwin && cgo && godbot_mac_capture_native && godbot_mac_frame_fixture

#import <CoreMedia/CoreMedia.h>
#import <ScreenCaptureKit/SCStream.h>

int gbMacSCKFixtureStatus(void *value, int fixtureStatus) {
    if (@available(macOS 12.3, *)) {
        CMSampleBufferRef sample = (CMSampleBufferRef)value;
        CFArrayRef attachments = CMSampleBufferGetSampleAttachmentsArray(sample, true);
        if (!attachments || CFArrayGetCount(attachments) != 1) {
            return 0;
        }
        CFMutableDictionaryRef entry = (CFMutableDictionaryRef)CFArrayGetValueAtIndex(attachments, 0);
        CFStringRef key = (__bridge CFStringRef)SCStreamFrameInfoStatus;
        if (fixtureStatus == -1) {
            CFDictionarySetValue(entry, key, CFSTR("synthetic invalid status"));
            return 1;
        }
        if (fixtureStatus == -3) {
            double fraction = 0.5;
            CFNumberRef value = CFNumberCreate(kCFAllocatorDefault, kCFNumberFloat64Type, &fraction);
            if (!value) {
                return 0;
            }
            CFDictionarySetValue(entry, key, value);
            CFRelease(value);
            return 1;
        }
        const int32_t statuses[] = {
            SCFrameStatusComplete, SCFrameStatusIdle, SCFrameStatusStarted,
            SCFrameStatusBlank, SCFrameStatusSuspended, SCFrameStatusStopped, 100,
        };
        if ((size_t)fixtureStatus >= sizeof(statuses) / sizeof(statuses[0])) {
            return 0;
        }
        CFNumberRef number = CFNumberCreate(kCFAllocatorDefault, kCFNumberSInt32Type, &statuses[fixtureStatus]);
        if (!number) {
            return 0;
        }
        CFDictionarySetValue(entry, key, number);
        CFRelease(number);
        return 1;
    }
    return 0;
}
