package imapinterface

import (
	"slices"
	"testing"

	"github.com/emersion/go-imap/v2"
)

// A real server hands out UIDs in arrival order, and clients page a mailbox
// from the highest UID down, so the fake store must number its seeded messages
// oldest first. Otherwise the first page is the oldest mail and newer messages
// appear above it as later pages load.
func TestFakeStoreUIDsFollowDates(t *testing.T) {
	store := &fakeIMAPStore{
		folders: getOrCreateFakeStore(t.Name()).folders,
		fakeThreads: [][]fakeEmail{
			{{Subject: "newest thread"}, {Subject: "newest thread reply"}},
			{{Subject: "middle thread"}},
			{{Subject: "oldest thread"}, {Subject: "oldest thread reply"}},
			{{Subject: "pinned recent", Ago: "1h"}},
		},
		localAddress: makeIMAPAddress(),
	}
	store.createAllFoldersFromThreads()

	seen := map[imap.UID]bool{}
	checked := 0
	for _, name := range standardFakeFolders {
		folder, ok := store.folders.Get(name)
		if !ok {
			continue
		}
		messages := folder.messages.CopyData()
		uids := make([]imap.UID, 0, len(messages))
		for uid := range messages {
			if seen[uid] {
				t.Fatalf("uid %d used in more than one folder", uid)
			}
			seen[uid] = true
			uids = append(uids, uid)
		}
		slices.Sort(uids)
		for i := 1; i < len(uids); i++ {
			prev, next := messages[uids[i-1]], messages[uids[i]]
			if next.date.Before(prev.date) {
				t.Errorf("%s: uid %d (%q, %s) is older than uid %d (%q, %s)", name,
					next.uid, next.envelope.Subject, next.date, prev.uid, prev.envelope.Subject, prev.date)
			}
			checked++
		}
	}
	if len(seen) != 6 {
		t.Fatalf("expected 6 seeded messages, got %d", len(seen))
	}
	if checked == 0 {
		t.Fatal("no folder held two messages, so nothing was compared")
	}
}
