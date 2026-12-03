package linkproto

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	maxHelloName = 64
	maxHelloCode = 128
	// pairingScheme is what Godbot's QR codes use; DS Bot's dsbot:// still parses.
	pairingScheme = "godbot:"
)

// PairingSchemes are the schemes a phone pairing offer may use.
var PairingSchemes = []string{"godbot:", "dsbot:"}

// HandshakeHello is what each side tells the other inside the encrypted handshake.
type HandshakeHello struct {
	Name        *string `json:"name,omitempty"`
	PairingCode *string `json:"pairingCode,omitempty"`
}

var (
	errHelloInvalid = errors.New("linkproto: invalid handshake hello")
	errHelloName    = errors.New("linkproto: invalid device name")
	errHelloCode    = errors.New("linkproto: invalid pairing code")
)

// EncodeHandshakeHello checks and encodes a hello as JSON.
func EncodeHandshakeHello(hello HandshakeHello) ([]byte, error) {
	if err := hello.check(); err != nil {
		return nil, err
	}
	return MarshalJS(hello)
}

// DecodeHandshakeHello reads the hello inside a handshake message; an empty payload is
// an empty hello.
func DecodeHandshakeHello(data []byte) (HandshakeHello, error) {
	if len(data) == 0 {
		return HandshakeHello{}, nil
	}
	if !utf8.Valid(data) {
		return HandshakeHello{}, errHelloInvalid
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return HandshakeHello{}, errHelloInvalid
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil || fields == nil {
		return HandshakeHello{}, errHelloInvalid
	}
	var hello HandshakeHello
	if raw, ok := fields["name"]; ok {
		name, isString := StringValue(raw)
		if !isString {
			return HandshakeHello{}, errHelloName
		}
		hello.Name = &name
	}
	if raw, ok := fields["pairingCode"]; ok {
		code, isString := StringValue(raw)
		if !isString {
			return HandshakeHello{}, errHelloCode
		}
		hello.PairingCode = &code
	}
	return hello, hello.check()
}

func (h HandshakeHello) check() error {
	if h.Name != nil && utf16Len(*h.Name) > maxHelloName {
		return errHelloName
	}
	if h.PairingCode != nil && (*h.PairingCode == "" || utf16Len(*h.PairingCode) > maxHelloCode) {
		return errHelloCode
	}
	return nil
}

// PairingOffer is what the computer's pairing QR code carries to the phone.
type PairingOffer struct {
	Server       string
	HostDeviceID string
	HostKey      string
	Code         string
	Name         string
}

// PairingURI is the QR code text: godbot://pair?v=1&server=…&host=…&key=…&code=…&name=…,
// form-encoded in this order as URLSearchParams writes it.
func PairingURI(offer PairingOffer) string {
	return offerURI(offer, "pair")
}

// WorkbenchPairingURI offers scoped access to a remote Godbot workspace.
func WorkbenchPairingURI(offer PairingOffer) string { return offerURI(offer, "workbench-pair") }

// ParseWorkbenchPairingURI accepts only a workbench invitation and a secure relay.
func ParseWorkbenchPairingURI(uri string) (PairingOffer, error) {
	offer, err := parseOffer(uri, "workbench-pair", []string{pairingScheme})
	if err == nil {
		offer.Server, err = MachineRelayURL(offer.Server)
	}
	return offer, err
}

// MachinePairingURI carries a remote computer offer, separate from team pairing.
func MachinePairingURI(offer PairingOffer) string {
	return offerURI(offer, "computer-pair")
}

func offerURI(offer PairingOffer, kind string) string {
	pairs := [][2]string{
		{"v", "1"}, {"server", offer.Server}, {"host", offer.HostDeviceID},
		{"key", offer.HostKey}, {"code", offer.Code}, {"name", offer.Name},
	}
	parts := make([]string, len(pairs))
	for i, pair := range pairs {
		parts[i] = formEncode(pair[0]) + "=" + formEncode(pair[1])
	}
	return pairingScheme + "//" + kind + "?" + strings.Join(parts, "&")
}

var wsScheme = regexp.MustCompile(`^wss?:$`)

// ParsePairingURI reads a phone pairing offer and checks that its key matches its
// computer.
func ParsePairingURI(uri string) (PairingOffer, error) {
	return parseOffer(uri, "pair", PairingSchemes)
}

// ParseMachinePairingURI verifies a computer offer and only accepts TLS relays or
// the loopback development relay. A phone offer cannot enroll a controller.
func ParseMachinePairingURI(uri string) (PairingOffer, error) {
	offer, err := parseOffer(uri, "computer-pair", []string{pairingScheme})
	if err != nil {
		return PairingOffer{}, err
	}
	if _, err := parseMachineRelay(offer.Server); err != nil {
		return PairingOffer{}, err
	}
	return offer, nil
}

// MachineRelayURL validates a relay used by a remote computer host.
func MachineRelayURL(value string) (string, error) {
	server, err := parseMachineRelay(value)
	if err != nil {
		return "", err
	}
	if server.Path == "" || server.Path == "/" {
		server.Path = "/v1/link"
	}
	if server.EscapedPath() != "/v1/link" {
		return "", errors.New("linkproto: the relay path must be /v1/link")
	}
	return server.String(), nil
}

func parseMachineRelay(value string) (*url.URL, error) {
	server, err := url.Parse(value)
	if err != nil || server.Hostname() == "" || server.User != nil || server.RawQuery != "" || server.Fragment != "" {
		return nil, errors.New("linkproto: the computer requires a secure relay or a loopback relay")
	}
	switch host := strings.ToLower(server.Hostname()); server.Scheme {
	case "wss":
	case "ws":
		if host != "127.0.0.1" && host != "localhost" && host != "::1" {
			return nil, errors.New("linkproto: the computer requires a secure relay or a loopback relay")
		}
	default:
		return nil, errors.New("linkproto: the computer requires a secure relay or a loopback relay")
	}
	return server, nil
}

func parseOffer(uri, kind string, schemes []string) (PairingOffer, error) {
	label := "computer"
	if kind == "pair" {
		label = "phone"
	}
	invalid := errors.New("linkproto: invalid " + label + " pairing offer")
	u, err := url.Parse(uri)
	if err != nil {
		return PairingOffer{}, invalid
	}
	scheme := strings.ToLower(u.Scheme) + ":"
	if !contains(schemes, scheme) || u.Host != kind {
		return PairingOffer{}, invalid
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || query.Get("v") != "1" {
		return PairingOffer{}, invalid
	}
	field := func(name string) (string, error) {
		value := query.Get(name)
		if value == "" {
			return "", errors.New("linkproto: the pairing offer has no " + name)
		}
		return value, nil
	}
	var offer PairingOffer
	for _, f := range []struct {
		name string
		dest *string
	}{{"server", &offer.Server}, {"host", &offer.HostDeviceID}, {"key", &offer.HostKey}, {"code", &offer.Code}} {
		if *f.dest, err = field(f.name); err != nil {
			return PairingOffer{}, err
		}
	}
	server, err := url.Parse(offer.Server)
	if err != nil || !wsScheme.MatchString(strings.ToLower(server.Scheme)+":") {
		return PairingOffer{}, errors.New("linkproto: the pairing offer names an invalid relay")
	}
	offer.Name = truncateUTF16(query.Get("name"), maxHelloName)
	if id, err := DeviceIDFor(offer.HostKey); err != nil || id != offer.HostDeviceID {
		return PairingOffer{}, errors.New("linkproto: the pairing offer does not match its computer")
	}
	return offer, nil
}

// formEncode is the application/x-www-form-urlencoded byte serializer of the URL
// standard: alphanumerics and *-._ stay, space becomes +, the rest is %XX.
func formEncode(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '*', c == '-', c == '.', c == '_':
			b.WriteByte(c)
		case c == ' ':
			b.WriteByte('+')
		default:
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return b.String()
}

// ClusterPairingURI enrolls a worker at a cluster coordinator.
func ClusterPairingURI(offer PairingOffer) string { return offerURI(offer, "cluster-pair") }

// ParseClusterPairingURI rejects team/desktop offers and insecure remote relays.
func ParseClusterPairingURI(uri string) (PairingOffer, error) {
	offer, err := parseOffer(uri, "cluster-pair", []string{pairingScheme})
	if err == nil {
		offer.Server, err = MachineRelayURL(offer.Server)
	}
	return offer, err
}
