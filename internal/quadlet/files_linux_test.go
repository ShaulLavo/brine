package quadlet

import (
	"bytes"
	"testing"
)

func TestStatelessRemovalAcceptsOnlyReadOnlyStoreMounts(t *testing.T) {
	d, _ := fixture(t)
	d = withFile(d, "/etc/waffle-relay/relay.json", relayConfig)
	u, err := Render(d, bind(t, d), manifest())
	if err != nil {
		t.Fatal(err)
	}
	if verifyRemovalBytes(u.Bytes(), true, u.Hash(), false) != nil {
		t.Fatal("stateless removal refused a delivered file mount")
	}
	writable := bytes.Replace(u.Bytes(), []byte(":ro\n"), []byte(":rw\n"), 1)
	if verifyRemovalBytes(writable, true, digest(writable), false) == nil {
		t.Fatal("stateless removal accepted a writable mount")
	}
	foreign := bytes.Replace(u.Bytes(), []byte("/files/hello/"), []byte("/files/../hello/"), 1)
	if verifyRemovalBytes(foreign, true, digest(foreign), false) == nil {
		t.Fatal("stateless removal accepted a mount outside the store")
	}
}
