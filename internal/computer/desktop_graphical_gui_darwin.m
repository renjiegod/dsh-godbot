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

int gbMacGraphicalLinkPeer(int fd, int pid, const char *identity, uint8_t *digest) {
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
                CFGetTypeID(leaf) == SecCertificateGetTypeID()) {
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
@property(nonatomic) BOOL ending;
@property(nonatomic) BOOL ownsLoop;
- (BOOL)run:(uintptr_t)token;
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

- (void)stopSharingClicked:(id)sender {
    [self sendAction:GBGraphicalStop];
}

- (void)requestQuit {
    self.cancelSelection.enabled = NO;
    self.stopSharing.enabled = NO;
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
    NSWindow *window = [[NSWindow alloc] initWithContentRect:NSMakeRect(0, 0, 340, 130)
        styleMask:NSWindowStyleMaskTitled | NSWindowStyleMaskClosable
        backing:NSBackingStoreBuffered defer:NO];
    window.title = @"Godbot Computer Host";
    window.delegate = self;
    window.releasedWhenClosed = NO;
    self.cancelSelection = [NSButton buttonWithTitle:@"Cancel Window Selection"
        target:self action:@selector(cancelSelectionClicked:)];
    self.stopSharing = [NSButton buttonWithTitle:@"Stop Sharing" target:self action:@selector(stopSharingClicked:)];
    NSStackView *controls = [NSStackView stackViewWithViews:@[self.cancelSelection, self.stopSharing]];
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

- (BOOL)run:(uintptr_t)token {
    if (!pthread_main_np() || NSApp.isRunning) {
        return NO;
    }
    NSApplication *application = NSApplication.sharedApplication;
    if (![application setActivationPolicy:NSApplicationActivationPolicyRegular]) {
        return NO;
    }
    self.token = token;
    application.delegate = self;
    self.window = [self ownerWindow];
    [self.window center];
    [self.window makeKeyAndOrderFront:nil];
    self.ownsLoop = YES;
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

void gbMacGraphicalLoopExit(void *handle) {
    GBMacGraphicalApp *entry = (__bridge GBMacGraphicalApp *)handle;
    dispatch_async(dispatch_get_main_queue(), ^{ [entry exitLoop]; });
}

void gbMacGraphicalLoopRelease(void *handle) {
    (void)CFBridgingRelease(handle);
}
