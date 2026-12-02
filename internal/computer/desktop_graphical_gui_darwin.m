//go:build darwin && cgo && godbot_mac_capture_native

#import <AppKit/AppKit.h>
#import <ApplicationServices/ApplicationServices.h>
#import <CommonCrypto/CommonDigest.h>
#import <Security/Security.h>
#include <bsm/audit.h>
#include <pthread.h>
#include <sys/socket.h>
#include <sys/un.h>
#include "_cgo_export.h"

int gbMacGraphicalIdentity(uint8_t *digest) {
    if (!pthread_main_np()) {
        return 0;
    }
    @autoreleasepool {
        NSBundle *bundle = NSBundle.mainBundle;
        NSString *identifier = @"io.github.renjiegod.godbot.computerhost";
        if (![bundle.bundleIdentifier isEqualToString:identifier] ||
            ![bundle.executableURL.lastPathComponent isEqualToString:@"godbot"] ||
            ![[bundle objectForInfoDictionaryKey:@"CFBundlePackageType"] isEqual:@"APPL"]) {
            return 0;
        }

        SecCodeRef running = NULL;
        SecStaticCodeRef package = NULL;
        SecRequirementRef requirement = NULL;
        CFDictionaryRef raw = NULL;
        int verified = 0;
        BOOL trusted =
            SecRequirementCreateWithString(CFSTR("identifier \"io.github.renjiegod.godbot.computerhost\""),
                                           kSecCSDefaultFlags, &requirement) == errSecSuccess &&
            SecCodeCopySelf(kSecCSDefaultFlags, &running) == errSecSuccess &&
            SecCodeCheckValidity(running, kSecCSDefaultFlags, requirement) == errSecSuccess &&
            SecStaticCodeCreateWithPath((__bridge CFURLRef)bundle.bundleURL, kSecCSDefaultFlags, &package) == errSecSuccess &&
            SecStaticCodeCheckValidity(package, kSecCSStrictValidate | kSecCSCheckAllArchitectures, requirement) == errSecSuccess &&
            SecCodeCopySigningInformation(running, kSecCSSigningInformation, &raw) == errSecSuccess;
        if (trusted) {
            NSDictionary *information = (__bridge NSDictionary *)raw;
            NSArray *certificates = information[(__bridge NSString *)kSecCodeInfoCertificates];
            SecCertificateRef leaf = (__bridge SecCertificateRef)certificates.firstObject;
            if (leaf && CFGetTypeID(leaf) == SecCertificateGetTypeID()) {
                CFDataRef data = SecCertificateCopyData(leaf);
                CFIndex bytes = data ? CFDataGetLength(data) : 0;
                if (bytes > 0 && bytes <= 128 * 1024) {
                    CC_SHA256(CFDataGetBytePtr(data), (CC_LONG)bytes, digest);
                    verified = 1;
                }
                if (data) CFRelease(data);
            }
        }
        if (raw) CFRelease(raw);
        if (package) CFRelease(package);
        if (running) CFRelease(running);
        if (requirement) CFRelease(requirement);
        return verified;
    }
}

static BOOL GBGraphicalCodeDirectory(NSDictionary *info, uint8_t *seal) {
    NSData *identifier = info[(__bridge NSString *)kSecCodeInfoUnique];
    if (![identifier isKindOfClass:NSData.class] || identifier.length != GBGraphicalCodeDirectoryBytes) {
        return NO;
    }
    memcpy(seal, identifier.bytes, GBGraphicalCodeDirectoryBytes);
    return YES;
}

int gbMacGraphicalLinkPeer(int fd, int pid, const char *identity, uint8_t *digest, uint8_t *seal) {
    pid_t currentPID;
    socklen_t pidLength = sizeof(currentPID);
    audit_token_t token;
    socklen_t tokenLength = sizeof(token);
    if (getsockopt(fd, SOL_LOCAL, LOCAL_PEERPID, &currentPID, &pidLength) != 0 ||
        pidLength != sizeof(currentPID) || currentPID != (pid_t)pid ||
        getsockopt(fd, SOL_LOCAL, LOCAL_PEERTOKEN, &token, &tokenLength) != 0 || tokenLength != sizeof(token)) {
        return 0;
    }
    @autoreleasepool {
        NSDictionary *attributes = @{(__bridge NSString *)kSecGuestAttributeAudit :
            [NSData dataWithBytes:&token length:sizeof(token)]};
        SecCodeRef peer = NULL;
        CFDictionaryRef raw = NULL;
        int verified = 0;
        if (SecCodeCopyGuestWithAttributes(NULL, (__bridge CFDictionaryRef)attributes, kSecCSDefaultFlags, &peer) == errSecSuccess &&
            SecCodeCheckValidity(peer, kSecCSDefaultFlags, NULL) == errSecSuccess &&
            SecCodeCopySigningInformation(peer, kSecCSSigningInformation, &raw) == errSecSuccess) {
            NSDictionary *info = (__bridge NSDictionary *)raw;
            NSString *name = info[(__bridge NSString *)kSecCodeInfoIdentifier];
            NSArray *certificates = info[(__bridge NSString *)kSecCodeInfoCertificates];
            SecCertificateRef leaf = (__bridge SecCertificateRef)certificates.firstObject;
            if ([name isEqualToString:[NSString stringWithUTF8String:identity]] && leaf &&
                CFGetTypeID(leaf) == SecCertificateGetTypeID() && GBGraphicalCodeDirectory(info, seal)) {
                CFDataRef data = SecCertificateCopyData(leaf);
                CFIndex bytes = data ? CFDataGetLength(data) : 0;
                if (bytes > 0 && bytes <= 128 * 1024) {
                    CC_SHA256(CFDataGetBytePtr(data), (CC_LONG)bytes, digest);
                    verified = 1;
                }
                if (data) CFRelease(data);
            }
        }
        if (raw) CFRelease(raw);
        if (peer) CFRelease(peer);
        return verified;
    }
}

int gbMacGraphicalObservationSeal(const char *bundle, uint8_t *seal) {
    @autoreleasepool {
        NSURL *url = [NSURL fileURLWithPath:[NSString stringWithUTF8String:bundle] isDirectory:YES];
        SecStaticCodeRef code = NULL;
        CFDictionaryRef raw = NULL;
        BOOL verified = SecStaticCodeCreateWithPath((__bridge CFURLRef)url, kSecCSDefaultFlags, &code) == errSecSuccess &&
            SecCodeCopySigningInformation(code, kSecCSSigningInformation, &raw) == errSecSuccess &&
            GBGraphicalCodeDirectory((__bridge NSDictionary *)raw, seal);
        if (raw) CFRelease(raw);
        if (code) CFRelease(code);
        return verified;
    }
}

int gbMacGraphicalObservationLaunch(const char *bundle, const char *socket, const char *nonce, int hostPID) {
    if (@available(macOS 14.2, *)) {
        @autoreleasepool {
            NSURL *app = [NSURL fileURLWithPath:[NSString stringWithUTF8String:bundle] isDirectory:YES].URLByResolvingSymlinksInPath;
            NSWorkspaceOpenConfiguration *options = NSWorkspaceOpenConfiguration.configuration;
            options.allowsRunningApplicationSubstitution = NO;
            options.createsNewApplicationInstance = YES;
            options.activates = NO;
            options.addsToRecentItems = NO;
            options.arguments = @[@"computer", @"graphical"];
            options.environment = @{
                @"GODBOT_MAC_OBSERVE_SOCKET" : [NSString stringWithUTF8String:socket],
                @"GODBOT_MAC_OBSERVE_NONCE" : [NSString stringWithUTF8String:nonce],
                @"GODBOT_MAC_OBSERVE_HOST_PID" : [NSString stringWithFormat:@"%d", hostPID]
            };
            __block pid_t launchedPID = 0;
            dispatch_semaphore_t finished = dispatch_semaphore_create(0);
            [NSWorkspace.sharedWorkspace openApplicationAtURL:app configuration:options
                completionHandler:^(NSRunningApplication *process, NSError *error) {
                    if (!error && [process.bundleURL.URLByResolvingSymlinksInPath.path isEqualToString:app.path]) {
                        launchedPID = process.processIdentifier;
                    }
                    dispatch_semaphore_signal(finished);
                }];
            if (dispatch_semaphore_wait(finished, dispatch_time(DISPATCH_TIME_NOW, 5 * NSEC_PER_SEC)) == 0) {
                return launchedPID;
            }
        }
    }
    return 0;
}

int gbMacGraphicalConfirmPrivacy(int pane) {
    if (!pthread_main_np()) return 0;
    @autoreleasepool {
        NSApplication *application = NSApplication.sharedApplication;
        if (![application setActivationPolicy:NSApplicationActivationPolicyRegular]) return 0;
        NSAlert *alert = [[NSAlert alloc] init];
        alert.messageText = pane == GBGraphicalScreenRecording ?
            @"Open Screen Recording settings?" : @"Open Accessibility settings?";
        alert.informativeText = @"Godbot Computer Host can open Privacy & Security. You choose whether to allow access in System Settings.";
        [alert addButtonWithTitle:@"Cancel"];
        [alert addButtonWithTitle:@"Open System Settings"];
        [application activateIgnoringOtherApps:YES];
        return [alert runModal] == NSAlertSecondButtonReturn;
    }
}

int gbMacGraphicalOpenPrivacy(int pane, int requestAccess) {
    if (!pthread_main_np()) return 0;
    @autoreleasepool {
        NSString *destination;
        if (pane == GBGraphicalScreenRecording) {
            if (requestAccess) CGRequestScreenCaptureAccess();
            destination = @"x-apple.systempreferences:com.apple.preference.security?Privacy_ScreenCapture";
        } else {
            if (pane != GBGraphicalAccessibility) return 0;
            if (requestAccess) {
                NSDictionary *options = @{(__bridge NSString *)kAXTrustedCheckOptionPrompt: @YES};
                AXIsProcessTrustedWithOptions((__bridge CFDictionaryRef)options);
            }
            destination = @"x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility";
        }
        return [NSWorkspace.sharedWorkspace openURL:[NSURL URLWithString:destination]];
    }
}

@interface GBMacGraphicalApp : NSObject <NSApplicationDelegate, NSWindowDelegate>
@property(nonatomic) uintptr_t token;
@property(nonatomic, strong) NSWindow *window;
@property(nonatomic, strong) NSButton *cancelSelection;
@property(nonatomic, strong) NSButton *stopSharing;
@property(nonatomic, strong) NSButton *reviewObservation;
@property(nonatomic, copy) NSString *bot;
@property(nonatomic) BOOL observingBot;
@property(nonatomic) BOOL ending;
@property(nonatomic) BOOL ownsLoop;
- (BOOL)run:(uintptr_t)token;
- (void)showObservation:(NSString *)bot;
- (void)exitLoop;
@end

@implementation GBMacGraphicalApp

- (void)sendAction:(int)action {
    if (self.token && !self.ending) {
        goGBMacGraphicalAction(self.token, action);
    }
}

- (void)cancelSelectionClicked:(id)sender {
    [self sendAction:GBGraphicalCancel];
}

- (void)reviewObservationClicked:(id)sender {
    if (!self.window || !self.token || self.ending || !self.reviewObservation.enabled) return;
    self.reviewObservation.enabled = NO;
    goGBMacGraphicalReview(self.token, (__bridge_retained void *)self.window);
}

- (void)stopSharingClicked:(id)sender {
    [self sendAction:GBGraphicalStop];
}

- (void)requestQuit {
    self.cancelSelection.enabled = NO;
    self.stopSharing.enabled = NO;
    self.reviewObservation.enabled = NO;
    [self sendAction:GBGraphicalQuit];
}

- (BOOL)windowShouldClose:(NSWindow *)window {
    [self requestQuit];
    return NO;
}

- (NSApplicationTerminateReply)applicationShouldTerminate:(NSApplication *)sender {
    [self requestQuit];
    return NSTerminateCancel;
}

- (NSWindow *)ownerWindow {
    NSWindow *window = [[NSWindow alloc] initWithContentRect:NSMakeRect(0, 0, self.bot ? 455 : 340, self.bot ? 190 : 130)
        styleMask:NSWindowStyleMaskTitled | NSWindowStyleMaskClosable
        backing:NSBackingStoreBuffered defer:NO];
    window.title = @"Godbot Computer Host";
    window.delegate = self;
    window.releasedWhenClosed = NO;
    self.cancelSelection = [NSButton buttonWithTitle:@"Cancel Window Selection"
        target:self action:@selector(cancelSelectionClicked:)];
    self.stopSharing = [NSButton buttonWithTitle:@"Stop Sharing" target:self action:@selector(stopSharingClicked:)];
    NSArray<NSView *> *items = @[self.cancelSelection, self.stopSharing];
    if (self.bot) {
        NSTextField *message = [NSTextField wrappingLabelWithString:[NSString stringWithFormat:
            @"Bot %@ requested one image of a window. An approved image will be sent to that Bot's conversation.", self.bot]];
        self.reviewObservation = [NSButton buttonWithTitle:@"Choose Window…"
            target:self action:@selector(reviewObservationClicked:)];
        items = @[message, self.reviewObservation, self.cancelSelection];
        [message.widthAnchor constraintLessThanOrEqualToConstant:395].active = YES;
    }
    NSStackView *controls = [NSStackView stackViewWithViews:items];
    controls.orientation = NSUserInterfaceLayoutOrientationVertical;
    controls.spacing = 8;
    controls.translatesAutoresizingMaskIntoConstraints = NO;
    [window.contentView addSubview:controls];
    [NSLayoutConstraint activateConstraints:@[
        [controls.centerXAnchor constraintEqualToAnchor:window.contentView.centerXAnchor],
        [controls.centerYAnchor constraintEqualToAnchor:window.contentView.centerYAnchor],
    ]];
    return window;
}

- (void)showObservation:(NSString *)bot {
    if (!self.observingBot || self.ending || !bot.length || self.window) return;
    self.bot = bot;
    if (!self.ownsLoop || ![NSApp setActivationPolicy:NSApplicationActivationPolicyRegular]) return;
    self.window = [self ownerWindow];
    [self.window center];
    [self.window makeKeyAndOrderFront:nil];
    [NSApp activateIgnoringOtherApps:YES];
}

- (BOOL)run:(uintptr_t)token {
    if (!pthread_main_np() || NSApp.isRunning || self.ending) {
        return NO;
    }
    NSApplication *application = NSApplication.sharedApplication;
    if (![application setActivationPolicy:self.observingBot ? NSApplicationActivationPolicyAccessory : NSApplicationActivationPolicyRegular]) {
        return NO;
    }
    if (self.ending) return NO;
    self.token = token;
    application.delegate = self;
    self.ownsLoop = YES;
    if (!self.observingBot) {
        self.window = [self ownerWindow];
        [self.window center];
        [self.window makeKeyAndOrderFront:nil];
    } else if (self.bot) {
        [self showObservation:self.bot];
    }
    [application run];

    self.ownsLoop = NO;
    self.token = 0;
    self.window.delegate = nil;
    [self.window close];
    self.window = nil;
    application.delegate = nil;
    return YES;
}

- (void)exitLoop {
    self.ending = YES;
    if (!self.ownsLoop) {
        return;
    }
    [NSApp stop:nil];
    // Wake the AppKit event loop; this is a private application event, not
    // a posted keyboard or pointer event.
    NSEvent *wake = [NSEvent otherEventWithType:NSEventTypeApplicationDefined
        location:NSZeroPoint modifierFlags:0 timestamp:0 windowNumber:0 context:nil
        subtype:0 data1:0 data2:0];
    if (wake) [NSApp postEvent:wake atStart:YES];
}
@end

void *gbMacGraphicalLoopCreate(void) {
    if (!pthread_main_np()) {
        return NULL;
    }
    if (@available(macOS 14.2, *)) {
        return (__bridge_retained void *)[[GBMacGraphicalApp alloc] init];
    }
    return NULL;
}

int gbMacGraphicalLoopRun(void *handle, uintptr_t token) {
    @autoreleasepool {
        GBMacGraphicalApp *entry = (__bridge GBMacGraphicalApp *)handle;
        return [entry run:token];
    }
}

int gbMacGraphicalObservationRun(void *handle, uintptr_t token) {
    @autoreleasepool {
        GBMacGraphicalApp *entry = (__bridge GBMacGraphicalApp *)handle;
        entry.observingBot = YES;
        return [entry run:token];
    }
}

void gbMacGraphicalShowObservation(void *handle, const char *bot) {
    @autoreleasepool {
        GBMacGraphicalApp *entry = (__bridge GBMacGraphicalApp *)handle;
        NSString *label = [NSString stringWithUTF8String:bot];
        dispatch_async(dispatch_get_main_queue(), ^{ [entry showObservation:label]; });
    }
}

void gbMacGraphicalReleaseReviewedWindow(void *window) {
    if (pthread_main_np()) {
        (void)CFBridgingRelease(window);
    } else {
        dispatch_async(dispatch_get_main_queue(), ^{ (void)CFBridgingRelease(window); });
    }
}

void gbMacGraphicalLoopExit(void *handle) {
    GBMacGraphicalApp *entry = (__bridge GBMacGraphicalApp *)handle;
    dispatch_async(dispatch_get_main_queue(), ^{ [entry exitLoop]; });
}

void gbMacGraphicalLoopRelease(void *handle) {
    (void)CFBridgingRelease(handle);
}
