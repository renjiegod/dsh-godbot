//go:build darwin && cgo && godbot_mac_capture_native

#import <AppKit/AppKit.h>
#import <Carbon/Carbon.h>
#import <CoreGraphics/CoreGraphics.h>
#import <CoreMedia/CoreMedia.h>
#import <CoreVideo/CoreVideo.h>
#import <ScreenCaptureKit/ScreenCaptureKit.h>
#include <math.h>
#include "_cgo_export.h"

int gbMacSCKWindowSnapshot(NSDictionary *window, GBSCKWindowIdentity *identity) {
    NSDictionary *rawBounds = window[(__bridge NSString *)kCGWindowBounds];
    CGRect bounds;
    uint32_t number = [window[(__bridge NSString *)kCGWindowNumber] unsignedIntValue];
    int32_t owner = [window[(__bridge NSString *)kCGWindowOwnerPID] intValue];
    if (!number || owner < 1 || ![window[(__bridge NSString *)kCGWindowIsOnscreen] boolValue] ||
        [window[(__bridge NSString *)kCGWindowLayer] intValue] != 0 || !rawBounds ||
        !CGRectMakeWithDictionaryRepresentation((__bridge CFDictionaryRef)rawBounds, &bounds) ||
        !isfinite(bounds.origin.x) || !isfinite(bounds.origin.y) || !isfinite(bounds.size.width) ||
        !isfinite(bounds.size.height) || bounds.size.width <= 0 || bounds.size.height <= 0) {
        return 0;
    }
    *identity = (GBSCKWindowIdentity){number, owner, bounds.origin.x, bounds.origin.y, bounds.size.width, bounds.size.height};
    return 1;
}

int gbMacSCKReadWindow(uint32_t number, GBSCKWindowIdentity *identity) {
    CFArrayRef data = CGWindowListCopyWindowInfo(kCGWindowListOptionIncludingWindow, number);
    NSArray<NSDictionary *> *windows = CFBridgingRelease(data);
    for (NSDictionary *window in windows) {
        if ([window[(__bridge NSString *)kCGWindowNumber] unsignedIntValue] == number) {
            return gbMacSCKWindowSnapshot(window, identity);
        }
    }
    return 0;
}

int gbMacSCKSameWindow(GBSCKWindowIdentity first, GBSCKWindowIdentity second) {
    return first.window == second.window && first.owner == second.owner && first.x == second.x && first.y == second.y &&
        first.width == second.width && first.height == second.height;
}

int gbMacSCKBotApplicationAllowed(int32_t owner) {
    NSRunningApplication *app = [NSRunningApplication runningApplicationWithProcessIdentifier:owner];
    if (!app || app.terminated || !app.executableURL) {
        return 0;
    }
    static NSSet<NSString *> *protectedIDs, *protectedNames, *protectedExecutables;
    static dispatch_once_t initialized;
    dispatch_once(&initialized, ^{
        protectedIDs = [NSSet setWithArray:@[@"io.github.fei2411.dsbot", @"io.github.renjiegod.godbot",
            @"io.github.renjiegod.godbot.computerhost", @"com.deepseek.harness.computer-use",
            @"com.deepseek.harness.computer-use.dev", @"com.apple.systempreferences", @"com.apple.settings",
            @"com.apple.keychainaccess", @"com.apple.passwords"]];
        protectedNames = [NSSet setWithArray:@[@"godbot", @"godbot computer host", @"dsh godbot", @"ds bot",
            @"deepseek harness", @"deepseek bot", @"dsh", @"dsh desktop", @"dsh computer use",
            @"dsh computer use dev", @"system settings", @"settings", @"keychain access", @"passwords",
            @"credential manager", @"control panel"]];
        protectedExecutables = [NSSet setWithArray:@[@"godbot", @"dsbot", @"dsh", @"dsh-desktop",
            @"dsh-cua-native", @"dsh computer use", @"deepseek-bot", @"deepseek-bot-engine", @"systemsettings",
            @"keychain access", @"passwords", @"credentialmanager", @"credwiz", @"control"]];
    });
    NSString *name = [[app.localizedName ?: @"" stringByTrimmingCharactersInSet:NSCharacterSet.whitespaceAndNewlineCharacterSet] lowercaseString];
    NSString *executable = app.executableURL.lastPathComponent.lowercaseString;
    if ([executable hasSuffix:@".app"] || [executable hasSuffix:@".exe"]) {
        executable = executable.stringByDeletingPathExtension;
    }
    return ![protectedIDs containsObject:app.bundleIdentifier.lowercaseString ?: @""] &&
        ![protectedNames containsObject:name] && ![protectedExecutables containsObject:executable];
}

API_AVAILABLE(macos(14.2))
@interface GBSelectedWindowStream : NSObject <SCStreamOutput, SCStreamDelegate>
@property(nonatomic) uintptr_t token;
@property(nonatomic) GBSCKWindowIdentity selected;
@property(nonatomic) NSInteger width;
@property(nonatomic) NSInteger height;
@property(nonatomic) BOOL botObservation;
@property(nonatomic, strong) SCStream *stream;
@property(nonatomic, strong) NSStatusItem *indicator;
@property(nonatomic, strong) NSTimer *permissionTimer;
@property(nonatomic) BOOL outputAttached;
@property(nonatomic) BOOL startingStream;
@property(nonatomic) BOOL startedStream;
@property(nonatomic) BOOL nativeStopped;
@property(nonatomic) BOOL stopRequested;
@property(nonatomic) BOOL stoppingStream;
@property(nonatomic) BOOL cleanupFailed;
@property(nonatomic) BOOL observingConsole;
- (void)begin;
- (void)stop;
@end

@implementation GBSelectedWindowStream

// Carbon's Secure Event Input and the local owner's UI share Cocoa's main
// queue. Nothing requests Screen Recording permissions here.
- (BOOL)permitted {
    return self.token != 0 && !self.stopRequested &&
        !IsSecureEventInputEnabled() && goGBSCKPermitted(self.token) != 0;
}

- (BOOL)selectedWindowRemainsOnScreen {
    GBSCKWindowIdentity current;
    return gbMacSCKReadWindow(self.selected.window, &current) && gbMacSCKSameWindow(self.selected, current) &&
        (!self.botObservation || gbMacSCKBotApplicationAllowed(current.owner));
}

- (void)fail:(int)reason {
    if (self.token == 0 || self.stopRequested) {
        return;
    }
    goGBSCKFailed(self.token, reason);
    [self stop];
}

- (void)consoleChanged:(NSNotification *)notification {
    if (![NSThread isMainThread]) {
        dispatch_async(dispatch_get_main_queue(), ^{ [self consoleChanged:notification]; });
        return;
    }
    [self fail:GBSCKConsoleChanged];
}

- (void)stopLocally:(id)sender {
    [self fail:GBSCKLocalStop];
}

- (void)checkPermission:(NSTimer *)timer {
    if (![self permitted]) {
        [self fail:GBSCKDenied];
    } else if (![self selectedWindowRemainsOnScreen]) {
        [self fail:GBSCKWindowUnavailable];
    }
}

- (BOOL)installOwnerIndicator {
    NSStatusItem *item = [NSStatusBar.systemStatusBar statusItemWithLength:NSVariableStatusItemLength];
    self.indicator = item;
    if (!item.button || !item.isVisible) {
        return NO;
    }
    item.button.title = @"● Godbot · Sharing window";
    NSMenu *menu = [[NSMenu alloc] init];
    NSMenuItem *stop = [menu addItemWithTitle:@"Stop sharing" action:@selector(stopLocally:) keyEquivalent:@""];
    stop.target = self;
    item.menu = menu;

    self.observingConsole = YES;
    NSNotificationCenter *workspace = NSWorkspace.sharedWorkspace.notificationCenter;
    for (NSNotificationName event in @[NSWorkspaceSessionDidResignActiveNotification, NSWorkspaceWillSleepNotification,
                                      NSWorkspaceScreensDidSleepNotification]) {
        [workspace addObserver:self selector:@selector(consoleChanged:) name:event object:nil];
    }
    [NSNotificationCenter.defaultCenter addObserver:self selector:@selector(consoleChanged:)
                                               name:NSApplicationDidChangeScreenParametersNotification object:nil];
    [NSDistributedNotificationCenter.defaultCenter addObserver:self selector:@selector(consoleChanged:)
                                                            name:@"com.apple.screenIsLocked" object:nil];
    self.permissionTimer = [NSTimer timerWithTimeInterval:0.25 target:self
      selector:@selector(checkPermission:) userInfo:nil repeats:YES];
    [NSRunLoop.mainRunLoop addTimer:self.permissionTimer forMode:NSRunLoopCommonModes];
    return YES;
}

- (void)begin {
    if (!NSApp.isRunning) {
        [self fail:GBSCKUnsupported];
        return;
    }
    if (![self permitted]) {
        [self fail:GBSCKDenied];
        return;
    }
    [SCShareableContent getShareableContentExcludingDesktopWindows:YES
        onScreenWindowsOnly:YES completionHandler:^(SCShareableContent *content, NSError *error) {
            dispatch_async(dispatch_get_main_queue(), ^{
                if (self.token == 0 || self.stopRequested) {
                    return;
                }
                if (error) {
                    [self fail:GBSCKStartupFailed];
                    return;
                }
                [self startSelectedWindow:content.windows];
            });
        }];
}

- (void)startSelectedWindow:(NSArray<SCWindow *> *)windows {
    if (![self permitted]) {
        [self fail:GBSCKDenied];
        return;
    }
    SCWindow *selected = nil;
    for (SCWindow *window in windows) {
        if (window.windowID == self.selected.window && window.owningApplication.processID == self.selected.owner &&
            window.isOnScreen) {
            selected = window;
            break;
        }
    }
    if (!selected || ![self selectedWindowRemainsOnScreen]) {
        [self fail:GBSCKWindowUnavailable];
        return;
    }

    SCContentFilter *filter = [[SCContentFilter alloc] initWithDesktopIndependentWindow:selected];
    SCStreamConfiguration *config = [[SCStreamConfiguration alloc] init];
    config.width = self.width;
    config.height = self.height;
    config.pixelFormat = kCVPixelFormatType_32BGRA;
    config.minimumFrameInterval = CMTimeMake(1, 15);
    config.queueDepth = 3;
    config.showsCursor = NO;
    config.capturesAudio = NO;
    config.includeChildWindows = NO;
    if (@available(macOS 15.0, *)) {
        config.captureMicrophone = NO;
    }
    SCStream *stream = [[SCStream alloc] initWithFilter:filter configuration:config delegate:self];
    self.stream = stream;
    if (![stream addStreamOutput:self type:SCStreamOutputTypeScreen sampleHandlerQueue:dispatch_get_main_queue()
            error:NULL]) {
        [self fail:GBSCKStartupFailed];
        return;
    }
    self.outputAttached = YES;
    if (![self installOwnerIndicator] || ![self permitted]) {
        [self fail:GBSCKDenied];
        return;
    }
    self.startingStream = YES;
    [stream startCaptureWithCompletionHandler:^(NSError *error) {
        dispatch_async(dispatch_get_main_queue(), ^{
            if (self.token == 0 || stream != self.stream) {
                return;
            }
            self.startingStream = NO;
            self.startedStream = error == nil;
            if (self.stopRequested) {
                [self stop];
            } else if (error) {
                [self fail:GBSCKStartupFailed];
            } else if (![self permitted]) {
                [self fail:GBSCKDenied];
            } else if (![self selectedWindowRemainsOnScreen]) {
                [self fail:GBSCKWindowUnavailable];
            } else {
                goGBSCKReady(self.token);
            }
        });
    }];
}

- (void)stream:(SCStream *)stream didOutputSampleBuffer:(CMSampleBufferRef)sample
    ofType:(SCStreamOutputType)type {
    if (stream != self.stream || !self.startedStream || self.stopRequested || type != SCStreamOutputTypeScreen) {
        return;
    }
    if (![self permitted]) {
        [self fail:GBSCKDenied];
        return;
    }
    if (![self selectedWindowRemainsOnScreen]) {
        [self fail:GBSCKWindowUnavailable];
        return;
    }
    goGBSCKOutput(self.token, (void *)sample);
}

- (void)stream:(SCStream *)stream didStopWithError:(NSError *)error {
    dispatch_async(dispatch_get_main_queue(), ^{
        if (self.token == 0 || stream != self.stream) {
            return;
        }
        self.nativeStopped = YES;
        if (self.stoppingStream) {
            [self finish];
        } else {
            [self fail:GBSCKNativeStopped];
        }
    });
}

- (void)stop {
    if (self.token == 0) {
        return;
    }
    self.stopRequested = YES;
    [self.permissionTimer invalidate];
    self.permissionTimer = nil;
    if (self.startingStream || self.stoppingStream) {
        // A late successful startup is stopped by its completion handler.
        return;
    }
    self.stoppingStream = YES;
    if (self.outputAttached) {
        self.cleanupFailed = ![self.stream removeStreamOutput:self type:SCStreamOutputTypeScreen error:NULL];
        self.outputAttached = NO;
    }
    if (!self.startedStream || self.nativeStopped) {
        [self finish];
        return;
    }
    [self.stream stopCaptureWithCompletionHandler:^(NSError *error) {
        dispatch_async(dispatch_get_main_queue(), ^{
            if (error && !self.nativeStopped) {
                self.cleanupFailed = YES;
            }
            [self finish];
        });
    }];
}

- (void)finish {
    uintptr_t token = self.token;
    if (token == 0) {
        return;
    }
    // All callbacks which can consult the Go token are confined to the same
    // main queue and see this before any stopped callback releases the handle.
    self.token = 0;
    self.stream = nil;
    if (self.observingConsole) {
        [NSWorkspace.sharedWorkspace.notificationCenter removeObserver:self];
        [NSNotificationCenter.defaultCenter removeObserver:self];
        [NSDistributedNotificationCenter.defaultCenter removeObserver:self];
        self.observingConsole = NO;
    }
    if (self.indicator) {
        [NSStatusBar.systemStatusBar removeStatusItem:self.indicator];
        self.indicator = nil;
    }
    goGBSCKStopped(token, self.cleanupFailed);
}
@end

int gbMacSCKSupported(void) {
    if (@available(macOS 14.2, *)) {
        return 1;
    }
    return 0;
}

void *gbMacSCKBegin(uintptr_t token, GBSCKWindowIdentity selected, int width, int height, int botObservation) {
    if (@available(macOS 14.2, *)) {
        GBSelectedWindowStream *capture = [[GBSelectedWindowStream alloc] init];
        capture.token = token;
        capture.selected = selected;
        capture.width = width;
        capture.height = height;
        capture.botObservation = botObservation != 0;
        void *retained = (__bridge_retained void *)capture;
        dispatch_async(dispatch_get_main_queue(), ^{ [capture begin]; });
        return retained;
    }
    return NULL;
}

void gbMacSCKEnd(void *handle) {
    if (@available(macOS 14.2, *)) {
        GBSelectedWindowStream *capture = (__bridge GBSelectedWindowStream *)handle;
        dispatch_async(dispatch_get_main_queue(), ^{ [capture stop]; });
    }
}

void gbMacSCKRelease(void *handle) {
    (void)CFBridgingRelease(handle);
}
