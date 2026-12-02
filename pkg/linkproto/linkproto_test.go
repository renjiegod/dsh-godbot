package linkproto

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

// docs/protocol.md §3 of godbot-server.
func TestProtocolIdentityVectors(t *testing.T) {
	for key, want := range map[string]string{
		"hSDwCYkwp1R0i33ctD73Wg2_Og0mOBr066SpjqqbTmo": "d-MAyclgO5Kks57TlYv5JAEQ", // RFC 7748 Alice
		ToBase64URL(make([]byte, 32)):                 "d-Zmh6rfhivXdsj8GLjp-OIA",
	} {
		got, err := DeviceIDFor(key)
		if err != nil || got != want {
			t.Fatalf("DeviceIDFor(%s) = %q, %v; want %s", key, got, err, want)
		}
		if !IsDeviceID(got) {
			t.Fatalf("IsDeviceID(%s) = false", got)
		}
	}
	if got := TokenHash(strings.Repeat("A", 43)); got != "DwBzhbb51LfusnSGBa_hqYSgo7-j8BTQnip4TOnlzRo" {
		t.Fatalf("TokenHash = %s", got)
	}
	// Lenient decoding as atob does: standard alphabet and padding are accepted too.
	if got, err := DeviceIDFor("hSDwCYkwp1R0i33ctD73Wg2/Og0mOBr066SpjqqbTmo="); err != nil || got != "d-MAyclgO5Kks57TlYv5JAEQ" {
		t.Fatalf("padded standard key = %q, %v", got, err)
	}
	for _, bad := range []string{"", "abc", ToBase64URL(make([]byte, 31)), ToBase64URL(make([]byte, 33)), "!!!!"} {
		if _, err := DeviceIDFor(bad); err == nil {
			t.Fatalf("DeviceIDFor(%q) accepted", bad)
		}
	}
}

type tsVectors struct {
	Protocol struct {
		AliceDeviceID string `json:"aliceDeviceId"`
		ZeroDeviceID  string `json:"zeroDeviceId"`
	} `json:"protocol"`
	Keys struct {
		Host            KeyPair `json:"host"`
		Phone           KeyPair `json:"phone"`
		HostID          string  `json:"hostId"`
		PhoneID         string  `json:"phoneId"`
		HostFingerprint string  `json:"hostFingerprint"`
	} `json:"keys"`
	Noise struct {
		ConnectionID string `json:"connectionId"`
		PrologueHex  string `json:"prologueHex"`
		Message1     string `json:"message1"`
		Hello1       string `json:"hello1"`
		Read1        string `json:"read1"`
		Message2     string `json:"message2"`
		Hello2       string `json:"hello2"`
		Read2        string `json:"read2"`
		ToHost       []struct {
			Plain  string `json:"plain"`
			Cipher string `json:"cipher"`
		} `json:"toHost"`
		ToPhone []struct {
			Plain  string `json:"plain"`
			Cipher string `json:"cipher"`
		} `json:"toPhone"`
	} `json:"noise"`
	Fragments struct {
		MessageLength int    `json:"messageLength"`
		MessageSha256 string `json:"messageSha256"`
		Frames        []struct {
			Length int    `json:"length"`
			Header string `json:"header"`
			Sha256 string `json:"sha256"`
		} `json:"frames"`
		NextHeader string `json:"nextHeader"`
	} `json:"fragments"`
	Pairing struct {
		Offer struct {
			Server       string `json:"server"`
			HostDeviceID string `json:"hostDeviceId"`
			HostKey      string `json:"hostKey"`
			Code         string `json:"code"`
			Name         string `json:"name"`
		} `json:"offer"`
		URI string `json:"uri"`
	} `json:"pairing"`
	Push struct {
		Key          string         `json:"key"`
		HostDeviceID string         `json:"hostDeviceId"`
		Notice       map[string]any `json:"notice"`
		Ciphertext   string         `json:"ciphertext"`
	} `json:"push"`
}

func loadVectors(t *testing.T) tsVectors {
	t.Helper()
	data, err := os.ReadFile("testdata/ts-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v tsVectors
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// stream is the vectors' deterministic byte source: a SHA-256 counter stream of a label.
type stream struct {
	label   string
	counter int
	buffer  []byte
}

func (s *stream) Read(p []byte) (int, error) {
	for len(s.buffer) < len(p) {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", s.label, s.counter)))
		s.counter++
		s.buffer = append(s.buffer, sum[:]...)
	}
	n := copy(p, s.buffer)
	s.buffer = s.buffer[n:]
	return n, nil
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTypeScriptIdentityVectors(t *testing.T) {
	v := loadVectors(t)
	if v.Protocol.AliceDeviceID != "d-MAyclgO5Kks57TlYv5JAEQ" || v.Protocol.ZeroDeviceID != "d-Zmh6rfhivXdsj8GLjp-OIA" {
		t.Fatalf("the TypeScript bundle disagrees with protocol.md §3: %+v", v.Protocol)
	}
	for _, pair := range []struct {
		keys KeyPair
		id   string
	}{{v.Keys.Host, v.Keys.HostID}, {v.Keys.Phone, v.Keys.PhoneID}} {
		private, _ := FromBase64URL(pair.keys.PrivateKey)
		derived, err := KeyPairFrom(private)
		if err != nil || derived != pair.keys {
			t.Fatalf("KeyPairFrom = %+v, %v; want %+v", derived, err, pair.keys)
		}
		if id, _ := DeviceIDFor(pair.keys.PublicKey); id != pair.id {
			t.Fatalf("DeviceIDFor = %s; want %s", id, pair.id)
		}
	}
	if fp, _ := IdentityFingerprint(v.Keys.Host.PublicKey); fp != v.Keys.HostFingerprint {
		t.Fatalf("IdentityFingerprint = %s; want %s", fp, v.Keys.HostFingerprint)
	}
}

// The Go responder reads the TypeScript initiator's first message and answers with the
// same bytes the TypeScript responder wrote, from the same ephemeral key; likewise the
// Go initiator. Matching transcripts mean the prologue and the suite match byte for byte.
func TestNoiseMatchesTypeScript(t *testing.T) {
	v := loadVectors(t)
	prologue, err := Prologue(v.Noise.ConnectionID, v.Keys.HostID, v.Keys.PhoneID)
	if err != nil || hex.EncodeToString(prologue) != v.Noise.PrologueHex {
		t.Fatalf("Prologue = %x, %v; want %s", prologue, err, v.Noise.PrologueHex)
	}
	responder, err := NewNoiseSession(NoiseOptions{Local: v.Keys.Host, RemoteKey: v.Keys.Phone.PublicKey, Prologue: prologue, Random: &stream{label: "host-ephemeral"}})
	if err != nil {
		t.Fatal(err)
	}
	initiator, err := NewNoiseSession(NoiseOptions{Initiator: true, Local: v.Keys.Phone, RemoteKey: v.Keys.Host.PublicKey, Prologue: prologue, Random: &stream{label: "phone-ephemeral"}})
	if err != nil {
		t.Fatal(err)
	}
	message1, err := initiator.WriteHandshake(unhex(t, v.Noise.Hello1))
	if err != nil || hex.EncodeToString(message1) != v.Noise.Message1 {
		t.Fatalf("initiator message 1 differs from TypeScript: %v", err)
	}
	read1, err := responder.ReadHandshake(unhex(t, v.Noise.Message1))
	if err != nil || hex.EncodeToString(read1) != v.Noise.Read1 {
		t.Fatalf("responder read %x, %v", read1, err)
	}
	hello, err := DecodeHandshakeHello(read1)
	if err != nil || *hello.Name != "Pixel 9" || *hello.PairingCode != "code-123" {
		t.Fatalf("hello = %+v, %v", hello, err)
	}
	if responder.Complete() {
		t.Fatal("responder complete before writing message 2")
	}
	message2, err := responder.WriteHandshake(unhex(t, v.Noise.Hello2))
	if err != nil || hex.EncodeToString(message2) != v.Noise.Message2 {
		t.Fatalf("responder message 2 differs from TypeScript: %v", err)
	}
	read2, err := initiator.ReadHandshake(message2)
	if err != nil || hex.EncodeToString(read2) != v.Noise.Read2 || !initiator.Complete() || !responder.Complete() {
		t.Fatalf("initiator read %x, %v", read2, err)
	}
	for _, m := range v.Noise.ToHost {
		plain, err := responder.Decrypt(unhex(t, m.Cipher))
		if err != nil || string(plain) != m.Plain {
			t.Fatalf("decrypt TypeScript to-host message: %q, %v", plain, err)
		}
		cipher, err := initiator.Encrypt([]byte(m.Plain))
		if err != nil || hex.EncodeToString(cipher) != m.Cipher {
			t.Fatalf("initiator ciphertext differs: %v", err)
		}
	}
	for _, m := range v.Noise.ToPhone {
		cipher, err := responder.Encrypt([]byte(m.Plain))
		if err != nil || hex.EncodeToString(cipher) != m.Cipher {
			t.Fatalf("responder ciphertext differs: %v", err)
		}
		plain, err := initiator.Decrypt(cipher)
		if err != nil || string(plain) != m.Plain {
			t.Fatalf("initiator decrypt: %v", err)
		}
	}
	// Order is enforced and a destroyed session refuses work.
	if _, err := responder.WriteHandshake(nil); err == nil {
		t.Fatal("a complete session wrote a handshake")
	}
	responder.Destroy()
	if _, err := responder.Encrypt([]byte("x")); err == nil {
		t.Fatal("a destroyed session encrypted")
	}
}

func TestNoiseRejectsAnotherKey(t *testing.T) {
	v := loadVectors(t)
	stranger, _ := GenerateKeyPair()
	prologue, _ := Prologue(v.Noise.ConnectionID, v.Keys.HostID, v.Keys.PhoneID)
	responder, _ := NewNoiseSession(NoiseOptions{Local: v.Keys.Host, RemoteKey: stranger.PublicKey, Prologue: prologue})
	_, err := responder.ReadHandshake(unhex(t, v.Noise.Message1))
	if ne, ok := err.(*NoiseError); !ok || ne.Code != "PEER_IDENTITY_MISMATCH" {
		t.Fatalf("err = %v; want PEER_IDENTITY_MISMATCH", err)
	}
	// Another prologue (another connection) fails the handshake itself.
	other, _ := Prologue("another", v.Keys.HostID, v.Keys.PhoneID)
	responder, _ = NewNoiseSession(NoiseOptions{Local: v.Keys.Host, RemoteKey: v.Keys.Phone.PublicKey, Prologue: other})
	if _, err := responder.ReadHandshake(unhex(t, v.Noise.Message1)); err == nil {
		t.Fatal("a handshake for another connection was read")
	}
	for _, bad := range [][3]string{{"", "h", "c"}, {"a\x00", "h", "c"}, {"a", "", "c"}, {"a", "h", "c\x00"}} {
		if _, err := Prologue(bad[0], bad[1], bad[2]); err == nil {
			t.Fatalf("Prologue(%q) accepted", bad)
		}
	}
}

func TestFragmentsMatchTypeScript(t *testing.T) {
	v := loadVectors(t)
	big := make([]byte, v.Fragments.MessageLength)
	for i := range big {
		big[i] = byte((i*31 + 7) & 0xff)
	}
	var out SecureMessageCodec
	frames, err := out.Encode(big)
	if err != nil || len(frames) != len(v.Fragments.Frames) {
		t.Fatalf("Encode = %d frames, %v", len(frames), err)
	}
	var in SecureMessageCodec
	for i, frame := range frames {
		want := v.Fragments.Frames[i]
		sum := sha256.Sum256(frame)
		if len(frame) != want.Length || hex.EncodeToString(frame[:17]) != want.Header || hex.EncodeToString(sum[:]) != want.Sha256 {
			t.Fatalf("frame %d differs from TypeScript", i)
		}
		message, err := in.Decode(frame)
		if err != nil || (i < len(frames)-1) != (message == nil) {
			t.Fatalf("Decode frame %d: %v", i, err)
		}
		if message != nil && !bytes.Equal(message, big) {
			t.Fatal("reassembled message differs")
		}
	}
	next := make([]byte, 49_153)
	for i := range next {
		next[i] = byte(i)
	}
	frames, _ = out.Encode(next)
	if hex.EncodeToString(frames[0][:17]) != v.Fragments.NextHeader {
		t.Fatal("the second message's id differs from TypeScript")
	}
	small := []byte("DSB not a fragment")
	if frames, _ := out.Encode(small); len(frames) != 1 || !bytes.Equal(frames[0], small) {
		t.Fatal("a small message was fragmented")
	}
	if _, err := out.Encode(make([]byte, MaxSecureMessageBytes+1)); err == nil {
		t.Fatal("a message past 4 MiB was accepted")
	}
}

func TestFragmentDecodeRejects(t *testing.T) {
	var out SecureMessageCodec
	frames, _ := out.Encode(make([]byte, 3*SecureFragmentChunkBytes))
	mutate := func(index int, edit func([]byte)) []byte {
		frame := append([]byte(nil), frames[index]...)
		edit(frame)
		return frame
	}
	cases := map[string][][]byte{
		"short header":       {[]byte("DSBF\x01")},
		"wrong version":      {mutate(0, func(f []byte) { f[4] = 2 })},
		"id zero":            {mutate(0, func(f []byte) { f[5], f[6], f[7], f[8] = 0, 0, 0, 0 })},
		"wrong total":        {mutate(0, func(f []byte) { f[12] = 9 })},
		"starts mid message": {frames[1]},
		"skips a fragment":   {frames[0], frames[2]},
		"truncated chunk":    {frames[0][:100]},
		"repeats a fragment": {frames[0], frames[0]},
		"over 4 MiB":         {mutate(0, func(f []byte) { f[13], f[14], f[15], f[16] = 0, 0x40, 0, 1 })},
	}
	for name, sequence := range cases {
		var in SecureMessageCodec
		var err error
		for _, frame := range sequence {
			if _, err = in.Decode(frame); err != nil {
				break
			}
		}
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// At most eight messages assemble at once.
	var in SecureMessageCodec
	for i := 0; i < 9; i++ {
		fs, _ := out.Encode(make([]byte, 2*SecureFragmentChunkBytes))
		_, err := in.Decode(fs[0])
		if (i < 8) != (err == nil) {
			t.Fatalf("message %d in flight: %v", i, err)
		}
	}
}

func TestPairingURIMatchesTypeScript(t *testing.T) {
	v := loadVectors(t)
	o := v.Pairing.Offer
	offer := PairingOffer{Server: o.Server, HostDeviceID: o.HostDeviceID, HostKey: o.HostKey, Code: o.Code, Name: o.Name}
	if got := PairingURI(offer); got != v.Pairing.URI {
		t.Fatalf("PairingURI =\n%s\nwant\n%s", got, v.Pairing.URI)
	}
	parsed, err := ParsePairingURI(v.Pairing.URI)
	if err != nil || parsed != offer {
		t.Fatalf("ParsePairingURI = %+v, %v", parsed, err)
	}
	legacy := strings.Replace(v.Pairing.URI, "godbot://", "dsbot://", 1)
	if _, err := ParsePairingURI(legacy); err != nil {
		t.Fatalf("dsbot:// offer refused: %v", err)
	}
	for _, bad := range []string{
		strings.Replace(v.Pairing.URI, "v=1", "v=2", 1),
		strings.Replace(v.Pairing.URI, "//pair?", "//computer-pair?", 1),
		strings.Replace(v.Pairing.URI, "host=d-", "host=d-x", 1),
		strings.Replace(v.Pairing.URI, "wss%3A", "https%3A", 1),
		strings.Replace(v.Pairing.URI, "&code=Ab-_cd", "", 1),
		"http://pair?v=1",
	} {
		if _, err := ParsePairingURI(bad); err == nil {
			t.Errorf("ParsePairingURI(%q) accepted", bad)
		}
	}
}

func TestMachinePairingOffers(t *testing.T) {
	v := loadVectors(t)
	o := v.Pairing.Offer
	offer := PairingOffer{Server: o.Server, HostDeviceID: o.HostDeviceID, HostKey: o.HostKey, Code: o.Code, Name: o.Name}
	expected := strings.Replace(v.Pairing.URI, "//pair?", "//computer-pair?", 1)
	if actual := MachinePairingURI(offer); actual != expected {
		t.Fatalf("machine pairing serialization = %q, want %q", actual, expected)
	}
	if parsed, err := ParseMachinePairingURI(expected); parsed != offer || err != nil {
		t.Fatalf("machine offer = %+v, %v", parsed, err)
	}
	if _, err := ParseMachinePairingURI(v.Pairing.URI); err == nil {
		t.Fatal("the machine parser accepted a phone's offer")
	}
	for _, relay := range []string{"ws://relay.example", "wss://owner@relay.example", "wss://relay.example?redirect=1", "wss://relay.example/#secret", "wss:///v1/link"} {
		offer.Server = relay
		if _, err := ParseMachinePairingURI(MachinePairingURI(offer)); err == nil {
			t.Errorf("machine offer accepted relay %q", relay)
		}
	}
	if got, err := MachineRelayURL("ws://[::1]:9999/"); err != nil || got != "ws://[::1]:9999/v1/link" {
		t.Fatalf("local relay = %q, %v", got, err)
	}
	if _, err := MachineRelayURL("wss://relay.example/path"); err == nil {
		t.Fatal("the machine host accepted an unsupported relay path")
	}
}

func TestHandshakeHello(t *testing.T) {
	name, code := "Desk", "c"
	data, err := EncodeHandshakeHello(HandshakeHello{Name: &name})
	if err != nil || string(data) != `{"name":"Desk"}` {
		t.Fatalf("EncodeHandshakeHello = %s, %v", data, err)
	}
	if data, _ := EncodeHandshakeHello(HandshakeHello{}); string(data) != `{}` {
		t.Fatalf("empty hello = %s", data)
	}
	if h, err := DecodeHandshakeHello(nil); err != nil || h.Name != nil || h.PairingCode != nil {
		t.Fatalf("empty payload = %+v, %v", h, err)
	}
	if h, err := DecodeHandshakeHello([]byte(`{"pairingCode":"c","extra":1}`)); err != nil || *h.PairingCode != code {
		t.Fatalf("decode = %+v, %v", h, err)
	}
	for _, bad := range []string{`[]`, `null`, `"x"`, `{"name":1}`, `{"pairingCode":""}`, `{"name":"` + strings.Repeat("x", 65) + `"}`, `{"pairingCode":"` + strings.Repeat("x", 129) + `"}`} {
		if _, err := DecodeHandshakeHello([]byte(bad)); err == nil {
			t.Errorf("DecodeHandshakeHello(%s) accepted", bad)
		}
	}
	long := strings.Repeat("名", 64)
	if _, err := EncodeHandshakeHello(HandshakeHello{Name: &long}); err != nil {
		t.Fatalf("64 UTF-16 units refused: %v", err)
	}
}

func TestPushInteroperates(t *testing.T) {
	v := loadVectors(t)
	opened, err := DecryptPush(v.Push.Key, v.Push.HostDeviceID, v.Push.Ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(v.Push.Notice)
	got, _ := json.Marshal(opened)
	if string(got) != string(want) {
		t.Fatalf("opened %s; want %s", got, want)
	}
	if _, err := DecryptPush(v.Push.Key, "d-another", v.Push.Ciphertext); err == nil {
		t.Fatal("opened with another computer's id")
	}
	other, _ := GeneratePushKey()
	if _, err := DecryptPush(other, v.Push.HostDeviceID, v.Push.Ciphertext); err == nil {
		t.Fatal("opened with another key")
	}
	seq := int64(9)
	note := PushNotification{V: 1, Kind: "message", Title: "Desk", Body: strings.Repeat("x", 1200), Time: 1, Seq: &seq, BotID: "b"}
	sealed, err := EncryptPush(v.Push.Key, v.Push.HostDeviceID, note)
	if err != nil || len(sealed) > MaxPushCiphertext {
		t.Fatalf("EncryptPush: %d, %v", len(sealed), err)
	}
	back, err := DecryptPush(v.Push.Key, v.Push.HostDeviceID, sealed)
	if err != nil || back["body"] != strings.Repeat("x", 999)+"…" || back["seq"] != float64(9) || back["botId"] != "b" {
		t.Fatalf("round trip = %v, %v", back, err)
	}
	// 999 CJK characters fit the body limit but not the ciphertext limit, as in TypeScript.
	wide := note
	wide.Body = strings.Repeat("长", 999)
	if _, err := EncryptPush(v.Push.Key, v.Push.HostDeviceID, wide); err == nil {
		t.Fatal("a ciphertext past 3072 characters was returned")
	}
	if _, err := EncryptPush("short", v.Push.HostDeviceID, note); err == nil {
		t.Fatal("an invalid key sealed")
	}
	if IsPushKey(strings.Repeat("A", 42)) || !IsPushKey(v.Push.Key) {
		t.Fatal("IsPushKey")
	}
}

func TestControlFrames(t *testing.T) {
	data, id, err := EncodeControlFrame("ping", map[string]any{"nonce": "<&>"}, Limits{})
	if err != nil || id == "" || !bytes.Contains(data, []byte(`"payload":{"nonce":"<&>"}`)) || !bytes.HasPrefix(data, []byte(`{"v":1,"id":"`)) {
		t.Fatalf("EncodeControlFrame = %s, %v", data, err)
	}
	frame, err := DecodeControlFrame(data, Limits{})
	if err != nil || frame.ID != id || frame.Type != "ping" {
		t.Fatalf("DecodeControlFrame = %+v, %v", frame, err)
	}
	valid := `{"v":1.0,"id":"x","type":"relay","timestamp":1e3,"payload":[],"extra":true}`
	if frame, err := DecodeControlFrame([]byte(valid), Limits{}); err != nil || len(frame.Payload) != 0 {
		t.Fatalf("an array payload or extra field was refused: %v", err)
	}
	for _, bad := range []string{
		`[]`, `null`, `{"v":2,"id":"x","type":"ping","timestamp":1,"payload":{}}`,
		`{"v":1,"id":"","type":"ping","timestamp":1,"payload":{}}`,
		`{"v":1,"id":"x","type":"nope","timestamp":1,"payload":{}}`,
		`{"v":1,"id":"x","type":"ping","timestamp":"1","payload":{}}`,
		`{"v":1,"id":"x","type":"ping","timestamp":1,"payload":null}`,
		`{"v":1,"id":"x","type":"ping","timestamp":1,"payload":"x"}`,
		`{"v":"1","id":"x","type":"ping","timestamp":1,"payload":{}}`,
	} {
		if _, err := DecodeControlFrame([]byte(bad), Limits{}); err == nil {
			t.Errorf("DecodeControlFrame(%s) accepted", bad)
		}
	}
	// Limits: hello.ack can only lower the protocol maximum; a bad value fails all.
	big := strings.Repeat("x", 70_000)
	if _, _, err := EncodeControlFrame("ping", map[string]string{"nonce": big}, Limits{}); err == nil {
		t.Fatal("a 70 KB control frame was encoded")
	}
	if _, _, err := EncodeControlFrame("relay", map[string]string{"ciphertext": big}, Limits{}); err != nil {
		t.Fatalf("a 70 KB relay frame was refused: %v", err)
	}
	low := Limits{Relay: LimitOf(json.RawMessage(`1000`), true)}
	if _, _, err := EncodeControlFrame("relay", map[string]string{"ciphertext": big}, low); err == nil {
		t.Fatal("the relay limit from hello.ack was ignored")
	}
	broken := Limits{Control: LimitOf(json.RawMessage(`"x"`), true)}
	if _, _, err := EncodeControlFrame("ping", map[string]string{}, broken); err != ErrInvalidLimit {
		t.Fatalf("an invalid limit = %v", err)
	}
	if _, err := DecodeControlFrame(bytes.Repeat([]byte(" "), MaxRelayFrameBytes+1), Limits{}); err != ErrRelayFrameTooLarge {
		t.Fatalf("oversized frame = %v", err)
	}
}

func TestMessages(t *testing.T) {
	data, id, err := EncodeMessage("rpc.response", map[string]any{"requestId": "r", "result": nil})
	if err != nil {
		t.Fatal(err)
	}
	m, err := DecodeMessage(data)
	if err != nil || m.ID != id || m.Type != "rpc.response" {
		t.Fatalf("DecodeMessage = %+v, %v", m, err)
	}
	if _, err := DecodeMessage([]byte(`{"v":1,"id":"x","type":"hello","timestamp":1,"payload":{}}`)); err == nil {
		t.Fatal("a control frame type was accepted as a message")
	}
}

func TestNegotiation(t *testing.T) {
	offered := []string{RelayCapability, PushCapability}
	if got := AcceptNegotiatedCapabilities(offered, []string{PushCapability, "other", RelayCapability}, true); strings.Join(got, ",") != "transport.relay,push.fcm.v1" {
		t.Fatalf("negotiated %v", got)
	}
	if got := AcceptNegotiatedCapabilities(offered, nil, false); len(got) != 0 {
		t.Fatalf("a non-array selected %v", got)
	}
}
