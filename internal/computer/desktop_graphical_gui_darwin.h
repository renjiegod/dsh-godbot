#ifndef GBBOT_MAC_GRAPHICAL_GUI_H
#define GBBOT_MAC_GRAPHICAL_GUI_H

#include <stdint.h>

enum {
    GBGraphicalCancel = 1,
    GBGraphicalStop = 2,
    GBGraphicalQuit = 4,
    GBGraphicalAccessibility = 1,
    GBGraphicalScreenRecording = 2,
};

int gbMacGraphicalIdentity(uint8_t *digest);
int gbMacGraphicalLinkPeer(int fd, int pid, const char *identity, uint8_t *digest);
int gbMacGraphicalConfirmPrivacy(int pane);
int gbMacGraphicalOpenPrivacy(int pane, int requestAccess);
void *gbMacGraphicalLoopCreate(void);
int gbMacGraphicalLoopRun(void *handle, uintptr_t token);
void gbMacGraphicalLoopExit(void *handle);
void gbMacGraphicalLoopRelease(void *handle);

#endif
