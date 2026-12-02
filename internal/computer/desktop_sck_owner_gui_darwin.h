#ifndef GBBOT_MAC_SCK_OWNER_GUI_H
#define GBBOT_MAC_SCK_OWNER_GUI_H

#include "desktop_sck_stream_darwin.h"

enum {
    GBOwnerPickCancelled = 1,
    GBOwnerPickChanged,
    GBOwnerPickUnavailable,
};

// parent is a retained NSWindow supplied by an explicit local owner action.
// Cocoa owns its main loop. The Go worker waits for the asynchronous sheet.
void *gbMacOwnerPickOpen(uintptr_t token, void *parent, const char *bot);
void gbMacOwnerPickClose(void *handle);
void gbMacOwnerPickRelease(void *handle);

#endif
