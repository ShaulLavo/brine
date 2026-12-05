package buildsource

import (
	"encoding/json"
	"runtime/debug"
	"testing"
)

const revision = "0123456789abcdef0123456789abcdef01234567"

func TestFromSettings(t *testing.T) {
	for _, test := range []struct {
		name     string
		settings []debug.BuildSetting
		want     string
		reason   string
	}{
		{"clean", []debug.BuildSetting{{Key: "vcs.revision", Value: revision}, {Key: "vcs.modified", Value: "false"}}, `{"version":"0.1.76","source":"0.1.76+` + revision + `","revision":"` + revision + `","modified":false}`, ""},
		{"modified", []debug.BuildSetting{{Key: "vcs.revision", Value: revision}, {Key: "vcs.modified", Value: "true"}}, `{"version":"0.1.76","source":null,"revision":"` + revision + `","modified":true}`, "built from a modified tree"},
		{"no vcs", []debug.BuildSetting{{Key: "-trimpath", Value: "true"}}, `{"version":"0.1.76","source":null,"revision":null,"modified":false}`, "no VCS revision recorded"},
		{"empty revision", []debug.BuildSetting{{Key: "vcs.revision"}}, `{"version":"0.1.76","source":null,"revision":"","modified":false}`, "no VCS revision recorded"},
	} {
		t.Run(test.name, func(t *testing.T) {
			identity := FromSettings("0.1.76", test.settings)
			raw, err := json.Marshal(identity)
			if err != nil {
				t.Fatal(err)
			}
			if string(raw) != test.want || identity.Unclaimed() != test.reason {
				t.Fatalf("got %s / %q", raw, identity.Unclaimed())
			}
		})
	}
}
