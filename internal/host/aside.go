package host

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"regexp"

	"github.com/renjiegod/godbot/internal/store"
)

var asidePartName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// deleteAside updates the copied legacy per-part file under the roster lock.
// Only the selected aside is removed. The normal revision feed prompts every
// client to load the updated file, including when it requested the old revision.
func (r *Runtime) deleteAside(ctx context.Context, partID, cardID string) (bool, error) {
	if partID == "" || cardID == "" {
		return false, invalid("Nothing to delete")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	owner := r.st.idx.owners[partID]
	if owner.RoomID != "" || r.st.room(partID) != nil {
		return false, refused("Side chat is only available in a Bot's private chat.")
	}
	botID := owner.BotID
	if r.st.bot(partID) != nil {
		botID = partID
	}
	if r.st.bot(botID) == nil || !asidePartName.MatchString(partID) || !asidePartName.MatchString(botID) {
		return false, refused("Unknown Bot")
	}
	home, err := os.OpenRoot(r.home.Dir)
	if err != nil {
		return false, err
	}
	defer home.Close()
	path := "btw/" + botID + "/" + partID + ".json"
	before, err := loadAsideFile(home, path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(before, &rows); err != nil {
		return false, err
	}
	kept := make([]json.RawMessage, 0, len(rows))
	for _, row := range rows {
		var card struct{ ID string }
		if err := json.Unmarshal(row, &card); err != nil || card.ID != cardID {
			kept = append(kept, row)
		}
	}
	if len(kept) == len(rows) {
		return false, nil
	}
	after, err := json.Marshal(kept)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := store.ReplaceRootFile(home, path, after); err != nil {
		return false, err
	}
	priorRevisionOnly := r.st.revisionOnly
	r.st.revisionOnly = true
	if err := r.saveLocked(context.WithoutCancel(ctx)); err != nil {
		if rollbackErr := store.ReplaceRootFile(home, path, before); rollbackErr != nil {
			// Leave the revision pending so a later successful save advertises
			// the file that remains on disk.
			return false, errors.Join(err, rollbackErr)
		}
		r.st.revisionOnly = priorRevisionOnly
		return false, err
	}
	return true, nil
}

func loadAsideFile(root *os.Root, path string) ([]byte, error) {
	info, err := root.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fs.ErrPermission
	}
	f, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const max = 8 << 20
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err == nil && len(data) > max {
		return nil, refused("The saved side chat is too large to update.")
	}
	return data, err
}
