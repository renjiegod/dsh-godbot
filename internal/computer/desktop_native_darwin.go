//go:build darwin && cgo

package computer

/*
#cgo LDFLAGS: -framework ApplicationServices -framework CoreFoundation -framework CoreGraphics
#include <ApplicationServices/ApplicationServices.h>
#include <CoreFoundation/CoreFoundation.h>
#include <CoreGraphics/CoreGraphics.h>
#include <unistd.h>

enum {
	GBConsoleLocked = 1,
	GBConsoleUnlocked = 2,
	GBScreenRecording = 4,
	GBAccessibility = 8,
};

static int isTrue(CFTypeRef value) {
	return value && CFGetTypeID(value) == CFBooleanGetTypeID() &&
		CFBooleanGetValue((CFBooleanRef)value);
}

static int godbotDesktopStatus(void) {
	CFDictionaryRef session = CGSessionCopyCurrentDictionary();
	if (!session) return 0;
	CFTypeRef console = CFDictionaryGetValue(session, kCGSessionOnConsoleKey);
	CFTypeRef user = CFDictionaryGetValue(session, kCGSessionUserIDKey);
	CFTypeRef locked = CFDictionaryGetValue(session, CFSTR("CGSSessionScreenIsLocked"));
	int64_t uid = -1;
	int ownsConsole = isTrue(console) && user && CFGetTypeID(user) == CFNumberGetTypeID() &&
		CFNumberGetValue((CFNumberRef)user, kCFNumberSInt64Type, &uid) && uid == getuid();
	int screenLocked = isTrue(locked);
	CFRelease(session);
	if (!ownsConsole) return 0;
	if (screenLocked) return GBConsoleLocked;
	return GBConsoleUnlocked |
		(CGPreflightScreenCaptureAccess() ? GBScreenRecording : 0) |
		(AXIsProcessTrusted() ? GBAccessibility : 0);
}
*/
import "C"

// ProbeNativeDesktopPermissions checks the current process without requesting
// either permission or starting a capture session.
func ProbeNativeDesktopPermissions() (NativeDesktopPermissions, error) {
	state := C.godbotDesktopStatus()
	if state&C.GBConsoleUnlocked != 0 {
		return NativeDesktopPermissions{
			Console:         "unlocked",
			ScreenRecording: state&C.GBScreenRecording != 0,
			Accessibility:   state&C.GBAccessibility != 0,
		}, nil
	}
	console := "unavailable"
	if state&C.GBConsoleLocked != 0 {
		console = "locked"
	}
	return NativeDesktopPermissions{Console: console, Reason: "No unlocked graphical session"}, nil
}
