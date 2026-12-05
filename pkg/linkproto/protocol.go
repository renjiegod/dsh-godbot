// Package linkproto is the wire format of the Godbot phone link (DS Bot link v1 with
// Godbot's push.fcm.v1 extension): control frames, device identities, Noise IK, DSBF
// fragments, pairing offers and end-to-end encrypted push notifications.
//
// It is a port of godbot/src/link (itself adapted from DS Bot's link/src, Apache-2.0;
// see THIRD_PARTY_NOTICES). godbot-server docs/protocol.md is the specification. Every
// byte the phone app or the relay sees must match what the TypeScript code produces.
package linkproto

// ProtocolVersion is the only link version.
const ProtocolVersion = 1

const (
	// LinkPath is where the relay listens; a bare relay host means this path.
	LinkPath = "/v1/link"
	// PushCapability is Godbot's push extension (protocol.md §9). Only sides that
	// offered it in hello and saw it in hello.ack send or receive push.* frames.
	PushCapability = "push.fcm.v1"
	// RelayCapability is the one capability link v1 requires.
	RelayCapability   = "transport.relay"
	AccountCapability = "account.devices.v1"

	MaxPushCiphertext        = 3072
	MaxPushHosts             = 32
	MaxControlFrameBytes     = 64 * 1024
	MaxRelayFrameBytes       = 1024 * 1024
	SecureFragmentChunkBytes = 48 * 1024
	MaxRelayBytesPerSecond   = 8 * MaxRelayFrameBytes
	MaxRelayFramesPerSecond  = 512
	MaxSecureMessageBytes    = 4 * 1024 * 1024

	// NoiseProtocol is the one Noise suite the link uses.
	NoiseProtocol = "Noise_IK_25519_ChaChaPoly_SHA256"
)

// ControlFrameTypes are the frame types a link endpoint knows: the 11 of link v1 and
// the 3 of the push extension.
var ControlFrameTypes = []string{
	"hello",
	"hello.ack",
	"connect.request",
	"connect.incoming",
	"connect.accepted",
	"connect.rejected",
	"secure.handshake",
	"relay",
	"ping",
	"pong",
	"error",
	"push.register",
	"push.send",
	"push.result",
}

// MessageTypes are the types of the end-to-end messages inside a tunnel.
var MessageTypes = []string{"rpc.request", "rpc.response", "rpc.error", "event"}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// IsControlFrameType reports whether typ is a known control frame type.
func IsControlFrameType(typ string) bool { return contains(ControlFrameTypes, typ) }

// IsMessageType reports whether typ is a known tunnel message type.
func IsMessageType(typ string) bool { return contains(MessageTypes, typ) }

// AcceptNegotiatedCapabilities keeps only the capabilities both sides offered, in the
// order this side offered them. selected is what hello.ack listed; anything but an
// array of strings selects nothing.
func AcceptNegotiatedCapabilities(offered []string, selected []string, ok bool) []string {
	if !ok {
		return []string{}
	}
	chosen := map[string]bool{}
	for _, item := range selected {
		chosen[item] = true
	}
	out := []string{}
	for _, item := range offered {
		if chosen[item] {
			out = append(out, item)
		}
	}
	return out
}
