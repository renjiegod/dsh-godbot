//go:build darwin && cgo && godbot_mac_capture_native

#import <AppKit/AppKit.h>
#import <Carbon/Carbon.h>
#import <CoreGraphics/CoreGraphics.h>
#include "_cgo_export.h"

API_AVAILABLE(macos(14.2))
@interface GBMacOwnerPickSheet : NSObject
@property(nonatomic) uintptr_t token;
@property(nonatomic, strong) NSWindow *owner;
@property(nonatomic, strong) NSAlert *alert;
@property(nonatomic, strong) NSPopUpButton *choices;
@property(nonatomic, strong) NSButton *confirm;
@property(nonatomic, copy) NSString *bot;
@property(nonatomic) BOOL closing;
- (void)open;
- (void)close;
@end

@implementation GBMacOwnerPickSheet

- (BOOL)canPick {
    return self.token && !self.closing && NSApp.isActive && self.owner.isVisible &&
        !IsSecureEventInputEnabled() && goGBSCKOwnerCanPick(self.token);
}

- (NSPopUpButton *)windowChoices {
    CFArrayRef raw = CGWindowListCopyWindowInfo(kCGWindowListOptionOnScreenOnly | kCGWindowListExcludeDesktopElements,
        kCGNullWindowID);
    NSArray<NSDictionary *> *windows = CFBridgingRelease(raw);
    NSPopUpButton *options = [[NSPopUpButton alloc] initWithFrame:NSMakeRect(0, 0, 380, 30) pullsDown:NO];
    [options addItemWithTitle:@"Choose a window"];
    NSInteger ownerWindow = self.owner.windowNumber;
    for (NSDictionary *window in windows) {
        GBSCKWindowIdentity selected;
        if (!gbMacSCKWindowSnapshot(window, &selected) || selected.window == ownerWindow ||
            (self.bot && !gbMacSCKBotApplicationAllowed(selected.owner))) {
            continue;
        }
        NSString *app = window[(__bridge NSString *)kCGWindowOwnerName] ?: @"Application";
        NSString *title = window[(__bridge NSString *)kCGWindowName];
        NSString *label = title.length ? [NSString stringWithFormat:@"%@ — %@", app, title] : app;
        label = [[label componentsSeparatedByCharactersInSet:NSCharacterSet.controlCharacterSet] componentsJoinedByString:@" "];
        if (label.length > 120) {
            label = [label substringWithRange:[label rangeOfComposedCharacterSequencesForRange:NSMakeRange(0, 120)]];
        }
        NSString *entry = [NSString stringWithFormat:@"%@ (%u)", label, selected.window];
        [options addItemWithTitle:entry];
        [options lastItem].representedObject = [NSValue valueWithBytes:&selected objCType:@encode(GBSCKWindowIdentity)];
        if (options.numberOfItems >= 129) {
            break;
        }
    }
    [options selectItemAtIndex:0];
    options.target = self;
    options.action = @selector(selectionChanged:);
    return options;
}

- (void)selectionChanged:(id)sender {
    self.confirm.enabled = self.choices.selectedItem.representedObject != nil;
}

- (void)ownerClosed:(NSNotification *)note {
    if (!NSThread.isMainThread) {
        dispatch_async(dispatch_get_main_queue(), ^{ [self ownerClosed:note]; });
        return;
    }
    [self close];
}

- (void)open {
    if (!NSApp.isRunning || !NSApp.isActive || self.owner.attachedSheet || ![self canPick]) {
        [self deny:GBOwnerPickUnavailable];
        return;
    }
    self.choices = [self windowChoices];
    if (self.choices.numberOfItems <= 1 || ![self canPick]) {
        [self deny:GBOwnerPickUnavailable];
        return;
    }

    NSAlert *alert = [[NSAlert alloc] init];
    self.alert = alert;
    if (self.bot) {
        alert.messageText = @"Allow one window observation?";
        alert.informativeText = [NSString stringWithFormat:
            @"Bot %@ can read one image of the selected window. The Bot cannot use the keyboard or pointer.", self.bot];
    } else {
        alert.messageText = @"Share one window?";
        alert.informativeText = @"The paired controller can view the selected window. Keyboard and pointer control are disabled.";
    }
    alert.accessoryView = self.choices;
    self.confirm = [alert addButtonWithTitle:self.bot ? @"Allow Once" : @"Share Window"];
    self.confirm.enabled = NO;
    [alert addButtonWithTitle:@"Cancel"];
    [NSNotificationCenter.defaultCenter addObserver:self selector:@selector(ownerClosed:)
                                               name:NSWindowWillCloseNotification object:self.owner];
    [NSWorkspace.sharedWorkspace.notificationCenter addObserver:self selector:@selector(ownerClosed:)
                                                           name:NSWorkspaceSessionDidResignActiveNotification object:nil];
    [alert beginSheetModalForWindow:self.owner completionHandler:^(NSModalResponse response) {
        [self handleResponse:response];
    }];
}

- (void)handleResponse:(NSModalResponse)response {
    if (!self.token) {
        return;
    }
    if (response != NSAlertFirstButtonReturn || self.closing) {
        [self deny:GBOwnerPickCancelled];
        return;
    }
    NSValue *choice = self.choices.selectedItem.representedObject;
    if (!choice || ![self canPick]) {
        [self deny:GBOwnerPickUnavailable];
        return;
    }
    GBSCKWindowIdentity listed, confirmed;
    [choice getValue:&listed size:sizeof(listed)];
    if (!gbMacSCKReadWindow(listed.window, &confirmed) || !gbMacSCKSameWindow(listed, confirmed) ||
        (self.bot && !gbMacSCKBotApplicationAllowed(confirmed.owner))) {
        [self deny:GBOwnerPickChanged];
        return;
    }
    goGBSCKOwnerPicked(self.token, &listed, &confirmed);
    [self finish];
}

- (void)deny:(int)reason {
    if (!self.token) {
        return;
    }
    goGBSCKOwnerDenied(self.token, reason);
    [self finish];
}

- (void)close {
    if (!self.token || self.closing) {
        return;
    }
    self.closing = YES;
    if (self.alert && self.owner.attachedSheet == self.alert.window) {
        [self.owner endSheet:self.alert.window returnCode:NSModalResponseCancel];
        return;
    }
    [self deny:GBOwnerPickCancelled];
}

- (void)finish {
    uintptr_t token = self.token;
    if (!token) {
        return;
    }
    self.token = 0;
    if (self.alert) {
        [NSNotificationCenter.defaultCenter removeObserver:self];
        [NSWorkspace.sharedWorkspace.notificationCenter removeObserver:self];
    }
    self.owner = nil;
    self.choices = nil;
    self.confirm = nil;
    self.alert = nil;
    goGBSCKOwnerClosed(token);
}
@end

void *gbMacOwnerPickOpen(uintptr_t token, void *parent, const char *bot) {
    if (@available(macOS 14.2, *)) {
        GBMacOwnerPickSheet *sheet = [[GBMacOwnerPickSheet alloc] init];
        sheet.token = token;
        sheet.owner = (__bridge NSWindow *)parent;
        if (bot) {
            sheet.bot = [NSString stringWithUTF8String:bot];
            if (sheet.bot.length == 0) return NULL;
        }
        void *retained = (__bridge_retained void *)sheet;
        dispatch_async(dispatch_get_main_queue(), ^{ [sheet open]; });
        return retained;
    }
    return NULL;
}

void gbMacOwnerPickClose(void *handle) {
    if (@available(macOS 14.2, *)) {
        GBMacOwnerPickSheet *sheet = (__bridge GBMacOwnerPickSheet *)handle;
        dispatch_async(dispatch_get_main_queue(), ^{ [sheet close]; });
    }
}

void gbMacOwnerPickRelease(void *handle) {
    (void)CFBridgingRelease(handle);
}
