//go:build darwin && cgo && godbot_mac_capture_native && godbot_mac_frame_fixture

package computer

/*
int gbMacSCKFixtureStatus(void *sample, int fixtureStatus);
*/
import "C"

import "unsafe"

func setMacSCKFixtureStatus(sample unsafe.Pointer, status int) bool {
	return C.gbMacSCKFixtureStatus(sample, C.int(status)) != 0
}
