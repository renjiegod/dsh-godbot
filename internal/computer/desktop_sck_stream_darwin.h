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

typedef struct {
    uint32_t window;
    int32_t owner;
    double x, y, width, height;
} GBSCKWindowIdentity;

// The retained stream is dispatched on a running Cocoa main queue. It has
// drained all callbacks using the Go token before reporting completion.
int gbMacSCKSupported(void);
void *gbMacSCKBegin(uintptr_t token, GBSCKWindowIdentity selected, int width, int height, int botObservation);
void gbMacSCKEnd(void *stream);
void gbMacSCKRelease(void *stream);

#ifdef __OBJC__
@class NSDictionary;
int gbMacSCKWindowSnapshot(NSDictionary *window, GBSCKWindowIdentity *identity);
int gbMacSCKBotApplicationAllowed(int32_t owner);
#endif
int gbMacSCKReadWindow(uint32_t window, GBSCKWindowIdentity *identity);
int gbMacSCKSameWindow(GBSCKWindowIdentity first, GBSCKWindowIdentity second);

#endif
