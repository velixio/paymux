package notify

import (
	"context"
	"errors"
	"net"
	"testing"
)

func TestPublicOnlyRefusesAPrivateServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	for _, host := range []string{"127.0.0.1", "localhost"} {
		m := NewSMTPMailer(SMTPConfig{Host: host, Port: port, From: "a@example.com", PublicOnly: true})
		if err := m.Send(context.Background(), Message{To: []string{"b@example.com"}, Subject: "x", Text: "x"}); !errors.Is(err, errPrivateServer) {
			t.Errorf("%s: %v", host, err)
		}
	}
}
