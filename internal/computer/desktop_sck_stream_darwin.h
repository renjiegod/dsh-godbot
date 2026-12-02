#ifndef GBBOT_MAC_SCK_STREAM_H
#define GBBOT_MAC_SCK_STREAM_H

#include <stdint.h>

enum {
    GBSCKDenied = 1,
    GBSCKWindowUnavailable,
    GBSCKStartupFailed,
    GBSCKNativeStopped,
    GBSCKLocalStop,
    GBSCKConsoleChanged,
    GBSCKUnsupported,
};

// The retained stream is dispatched on a running Cocoa main queue. It has
// drained all callbacks using the Go token before reporting completion.
int gbMacSCKSupported(void);
void *gbMacSCKBegin(uintptr_t token, uint32_t window, int32_t owner, int width, int height);
void gbMacSCKEnd(void *stream);
void gbMacSCKRelease(void *stream);

#endif
