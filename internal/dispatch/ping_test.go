package dispatch

import (
	"strings"
	"testing"
)

func TestDecodePingAcceptsEveryHostVersion(t *testing.T) {
	build := strings.Repeat("a", 64)
	tests := map[string]string{
		"version only":   `{"server_version":"0.1.76-dev","protocol_versions":[1]}`,
		"source + build": `{"server_version":"0.1.78","protocol_versions":[1],"source":"0.1.78+abc","build":"` + build + `"}`,
		"newer host":     `{"server_version":"0.2.0","protocol_versions":[2],"source":"0.2.0+def","future":{"x":1}}`,
	}
	for name, raw := range tests {
		t.Run(name, func(t *testing.T) {
			ping, err := DecodePing([]byte(raw))
			if err != nil || ping.ServerVersion == "" {
				t.Fatal(ping, err)
			}
		})
	}
	for _, raw := range []string{`{}`, `{"server_version":""}`, `{"server_version":"x","source":""}`, `{"server_version":"x","build":"short"}`, `[]`, `{"Server_Version":"x"}`, `{"server_version":"x","source":null}`} {
		if _, err := DecodePing([]byte(raw)); err == nil {
			t.Fatal("accepted", raw)
		}
	}
}

func TestPingReportsIdentity(t *testing.T) {
	server := NewServer("0.1.78", nil)
	source, build := "0.1.78+abc", strings.Repeat("b", 64)
	server.Identity = func() (*string, *string) { return &source, &build }
	response, err := server.Handle(t.Context(), strings.NewReader(`{"schema_version":1,"op":"ping","request_id":"test","args":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	ping := response.Data.(PingData)
	if *ping.Source != source || *ping.Build != build {
		t.Fatal(ping)
	}
}
