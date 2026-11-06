package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/result"
)

func TestDropPackingDeterministicAndSymlinkRefusal(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	one, err := packDrop(dir)
	if err != nil {
		t.Fatal(err)
	}
	two, err := packDrop(dir)
	if err != nil || !bytes.Equal(one.bytes, two.bytes) || dropHash(one.bytes) != dropHash(two.bytes) {
		t.Fatal("packing changed", err)
	}
	if err = os.Symlink(filepath.Join(dir, "index.html"), filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	if _, err = packDrop(dir); err == nil {
		t.Fatal("symlink accepted")
	}
}
func TestDropOneMiBExactlyOneChunkAndCrossedReply(t *testing.T) {
	data := bytes.Repeat([]byte("x"), dispatch.DropChunkLimit)
	calls := 0
	call := func(_ context.Context, op string, input any) (result.Envelope, error) {
		calls++
		a := input.(dispatch.DropChunkArgs)
		if op != "drop_upload_chunk" || a.Digest != dropHash(data) {
			t.Fatal("wrong chunk")
		}
		return result.Success("brine host "+op, dispatch.DropChunkResult{OperationID: a.OperationID, Offset: a.Offset, CommittedLength: int64(len(data)), Digest: a.Digest}), nil
	}
	if err := sendDropChunks(t.Context(), call, "upload", data); err != nil || calls != 1 {
		t.Fatal(calls, err)
	}
	crossed := func(context.Context, string, any) (result.Envelope, error) {
		return result.Success("brine host drop_upload_chunk", dispatch.DropChunkResult{OperationID: "other", CommittedLength: int64(len(data)), Digest: dropHash(data)}), nil
	}
	if err := sendDropChunks(t.Context(), crossed, "upload", data); err == nil {
		t.Fatal("crossed ack accepted")
	}
	token, hash, err := dropCapability()
	if err != nil || len(token) != 43 || len(hash) != 71 {
		t.Fatal(len(token), hash, err)
	}
}

func TestDropRevokeShareUsesCLIHyphenSpelling(t *testing.T) {
	modes := machineModes{}
	root := newDropCmd(Dependencies{}, &modes)
	command, remaining, err := root.Find([]string{"revoke-share"})
	if err != nil || len(remaining) != 0 || command.Name() != "revoke-share" {
		t.Fatal(command, remaining, err)
	}
}
