package config_test

import (
	"testing"

	"github.com/wrouesnel/reverse_exporter/pkg/config"
)

func TestURLText(t *testing.T) {
	var u config.URL
	original := "tcps://0.0.0.0:9443?tlscert=/a.crt&tlskey=/a.pem"
	if err := u.UnmarshalText([]byte(original)); err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "tcps" || u.Host != "0.0.0.0:9443" || u.Query().Get("tlscert") != "/a.crt" {
		t.Fatalf("parsed %#v", u.URL)
	}
	if text, err := u.MarshalText(); err != nil || string(text) != original {
		t.Fatalf("round trip gave %q, %v", text, err)
	}

	var empty config.URL
	if text, err := empty.MarshalText(); err != nil || len(text) != 0 {
		t.Fatalf("empty URL marshalled to %q, %v", text, err)
	}
	if err := u.UnmarshalText([]byte("tcp://[::1")); err == nil {
		t.Fatal("malformed URL accepted")
	}
}
