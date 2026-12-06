package registryauth

import (
	"net/http"
	"reflect"
	"testing"
)

func TestParseAuthHeader(t *testing.T) {
	for header, want := range map[string]Challenge{
		`Bearer realm="https://ghcr.io/token",service="ghcr.io",scope="repository:a/b:pull"`: {"bearer", map[string]string{"realm": "https://ghcr.io/token", "service": "ghcr.io", "scope": "repository:a/b:pull"}},
		`BASIC Realm="x", Charset="UTF-8"`:                                                   {"basic", map[string]string{"realm": "x", "charset": "UTF-8"}},
		`bearer   service=svc ,  realm="https://r/t"`:                                        {"bearer", map[string]string{"service": "svc", "realm": "https://r/t"}},
		`Basic realm="a \"quoted\" \\ realm"`:                                                {"basic", map[string]string{"realm": `a "quoted" \ realm`}},
		`Basic realm="unterminated`:                                                          {"basic", map[string]string{}},
		`Basic realm`:                                                                        {"basic", map[string]string{}},
		`Bearer realm="https://r/t",service="s",x=`:                                          {"bearer", map[string]string{"realm": "https://r/t", "service": "s"}},
		`Negotiate`: {"negotiate", map[string]string{}},
	} {
		got := ParseChallenges(http.Header{"Www-Authenticate": []string{header}})
		if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
			t.Errorf("%s = %#v, want %#v", header, got, want)
		}
	}
	// Podman reads one Challenge per header line, in header order.
	got := ParseChallenges(http.Header{"Www-Authenticate": []string{`Negotiate`, `Basic realm="x"`, `=bad`}})
	if len(got) != 2 || got[0].Scheme != "negotiate" || got[1].Scheme != "basic" {
		t.Fatalf("multiple headers = %#v", got)
	}
}
