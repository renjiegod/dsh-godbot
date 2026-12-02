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
enum { GBGraphicalCodeDirectoryBytes = 20 };
int gbMacGraphicalLinkPeer(int fd, int pid, const char *identity, uint8_t *digest, uint8_t *seal);
int gbMacGraphicalObservationSeal(const char *bundle, uint8_t *seal);
int gbMacGraphicalObservationLaunch(const char *bundle, const char *socket, const char *nonce, int hostPID);
int gbMacGraphicalConfirmPrivacy(int pane);
int gbMacGraphicalOpenPrivacy(int pane, int requestAccess);
void *gbMacGraphicalLoopCreate(void);
int gbMacGraphicalLoopRun(void *handle, uintptr_t token);
int gbMacGraphicalObservationRun(void *handle, uintptr_t token);
void gbMacGraphicalShowObservation(void *handle, const char *bot);
void gbMacGraphicalReleaseReviewedWindow(void *window);
void gbMacGraphicalLoopExit(void *handle);
void gbMacGraphicalLoopRelease(void *handle);

#endif
