package httpapi

import (
	"testing"
	"time"
)

func TestOwnerLoginExpiresAndCannotBeReused(t *testing.T) {
	s, first, err := newSessions("127.0.0.1:3090", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.redeem(s.issue(-time.Second)); ok {
		t.Fatal("expired login was accepted")
	}
	if _, ok := s.redeem(first); ok {
		t.Fatal("superseded login was accepted")
	}
	link := s.issue(time.Minute)
	if _, ok := s.redeem(link); !ok {
		t.Fatal("fresh owner login was rejected")
	}
	if _, ok := s.redeem(link); ok {
		t.Fatal("login was accepted twice")
	}
}
