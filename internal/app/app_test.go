package app

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestRunVersion(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Run([]string{"--version"}, "1.0.0-rc.1", &out, &errOut); code != 0 || out.String() != "godbot 1.0.0-rc.1\n" || errOut.Len() != 0 {
		t.Fatalf("code %d, stdout %q, stderr %q", code, &out, &errOut)
	}
}

func TestRunRequestError(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Run([]string{"--version", "private-input"}, "dev", &out, &errOut); code != 2 || out.Len() != 0 {
		t.Fatalf("code %d, stdout %q", code, &out)
	}
	var body struct{ Error string }
	if err := json.Unmarshal(errOut.Bytes(), &body); err != nil || body.Error == "" || strings.Contains(errOut.String(), "private-input") {
		t.Fatalf("unexpected error response: %q", &errOut)
	}
}
