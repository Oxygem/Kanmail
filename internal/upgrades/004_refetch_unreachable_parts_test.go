package upgrades

import (
	"context"
	"path"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oxygem/kanmail/internal/caches"
	"github.com/oxygem/kanmail/internal/types"
)

func TestRefetchUnreachableParts(t *testing.T) {
	c := caches.NewCaches(zerolog.Nop(), path.Join(t.TempDir(), "caches.db"))
	t.Cleanup(func() { c.Close() })
	ctx := context.Background()

	textPart := types.BodyPart{PartStr: "1", Type: "text/plain"}
	signature := types.BodyPart{PartStr: "2", Type: "application/pgp-signature"}
	namedImage := types.BodyPart{PartStr: "2", Type: "image/png", Description: "photo.png"}
	unnamedImage := types.BodyPart{PartStr: "2", Type: "image/png"}
	scan := types.BodyPart{PartStr: "1", Type: "application/pdf", Description: "scan.pdf"}

	emails := map[imap.UID]*types.Email{
		1: {Parts: []types.BodyPart{textPart, namedImage}, PartText: &textPart},
		2: {Parts: []types.BodyPart{textPart, signature}, PartText: &textPart},
		3: {Parts: []types.BodyPart{textPart, unnamedImage}, PartText: &textPart},
		4: {Parts: []types.BodyPart{scan}},
	}
	for uid, email := range emails {
		email.AccountID = "account"
		email.FolderName = "INBOX"
		email.UID = uid
		require.NoError(t, c.FolderEmailCache.Store(ctx, email))
	}

	require.NoError(t, refetchUnreachableParts(ctx, c))

	for uid, kept := range map[imap.UID]bool{1: true, 2: true, 3: false, 4: false} {
		email, err := c.FolderEmailCache.Get(ctx, "account", "INBOX", uid)
		require.NoError(t, err)
		assert.Equal(t, kept, email != nil, "uid %d", uid)
	}
}
