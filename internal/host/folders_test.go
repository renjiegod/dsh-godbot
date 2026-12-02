package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/renjiegod/godbot/internal/team"
)

func TestFolderContractsRespectOwnerAndPrivateWorkspaces(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	ctx := context.Background()
	private := t.TempDir()
	target := filepath.Join(private, "new-workspace")
	if err := r.change(ctx, func(st *teamState) error {
		st.fields["privateArchives"] = []object{{"id": "archived", "name": "Owner only", "workDir": private}}
		st.touch("privateArchives")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{"folders", "folder-list", "team-workspace"} {
		got, handled := r.Write(ctx, team.RemotePeer, endpoint, object{"path": target})
		if !handled || got.OK || got.Error.Code != "bot/refused" {
			t.Fatalf("%s for remote peer: %+v", endpoint, got)
		}
	}
	got, handled := r.Write(ctx, team.PhoneOwner, "folder-list", object{"path": private})
	if !handled || !got.OK {
		t.Fatalf("the paired owner could not list folders: %+v", got)
	}
	got, handled = r.Write(ctx, team.PhoneOwner, "team-workspace", object{"path": target})
	if !handled || got.OK || got.Error.Code != "bot/refused" {
		t.Fatalf("private workspace overlap was not refused: %+v", got)
	}
	got, handled = r.Write(ctx, team.RemotePeer, "private-release", object{"id": "archived"})
	if !handled || got.OK || got.Error.Code != "bot/refused" {
		t.Fatalf("remote peer released a private archive: %+v", got)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused change created a folder: %v", err)
	}
}
