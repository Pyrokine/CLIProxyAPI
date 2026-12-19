package codex

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
)

func TestRefreshClaimSearchOnlyAncestor(t *testing.T) {
	parent := t.TempDir()
	base := filepath.Join(parent, "auths")
	if err := os.Mkdir(base, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "redirect")
	if err := os.Symlink(base, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o100); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chmod(parent, 0o700); err != nil {
			t.Error(err)
		}
	}()
	if dir, err := os.Open(parent); err == nil {
		_ = dir.Close()
		t.Skip("this process can read execute-only directories")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
	ctx, unlock, err := auth.LockTokenFileMutation(t.Context(), filepath.Join(base, "credential.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	key := refreshGrantKey(ClientID, "synthetic")
	journal := FileRefreshJournal{Dir: base}
	if claimed, err := journal.RefreshClaim(ctx, key); !claimed || err != nil {
		t.Fatalf("claim: %v, %v", claimed, err)
	}
	if claimed, err := journal.RefreshClaim(ctx, key); claimed || err != nil {
		t.Fatalf("duplicate claim: %v, %v", claimed, err)
	}
	const receipt = `{"state":"test"}`
	if err := journal.RefreshComplete(ctx, key, []byte(receipt)); err != nil {
		t.Fatal(err)
	}
	if raw, err := journal.RefreshRead(ctx, key); err != nil || string(raw) != receipt {
		t.Fatalf("read receipt: %v", err)
	}
	if _, err := (FileRefreshJournal{Dir: link}).RefreshRead(ctx, key); err == nil {
		t.Fatal("accepted a redirected journal")
	}
	if err := os.Chmod(base, 0o100); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(base, 0o700) }()
	claimed, err := journal.RefreshClaim(ctx, refreshGrantKey(ClientID, "other"))
	if claimed || !IsRefreshPreSendError(err) {
		t.Fatalf("unreadable credential directory: %v, %v", claimed, err)
	}
}
