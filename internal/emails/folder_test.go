package emails

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oxygem/kanmail/internal/caches"
	"github.com/oxygem/kanmail/internal/constants"
	"github.com/oxygem/kanmail/internal/emails/imapinterface"
	"github.com/oxygem/kanmail/internal/types"
)

// newTestAccount builds an account backed by the fake IMAP store for this test
// (keyed by name, so tests don't share folders) and a real on-disk cache.
func newTestAccount(t *testing.T) (*Account, *caches.Caches, context.Context) {
	t.Helper()

	prev := constants.ENV_DEBUG_FAKE_IMAP
	constants.ENV_DEBUG_FAKE_IMAP = "1"
	t.Cleanup(func() { constants.ENV_DEBUG_FAKE_IMAP = prev })

	testCaches := caches.NewCaches(zerolog.Nop(), path.Join(t.TempDir(), "caches.db"))
	t.Cleanup(func() { testCaches.Close() })

	ctx := context.Background()
	account := NewAccount(types.AccountSettings{
		ID:           types.AccountID(t.Name()),
		Name:         types.AccountName(t.Name()),
		IMAPSettings: types.ConnectionSettings{Username: t.Name()},
	}, testCaches, nil)
	t.Cleanup(func() { account.CloseConnections(ctx) })

	return account, testCaches, ctx
}

func fakeFolderExists(accountKey, name string) bool {
	_, err := imapinterface.NewFakeIMAPClient(accountKey).Select(name, nil).Wait()
	return err == nil
}

func fakeFolderMessages(t *testing.T, accountKey, name string) uint32 {
	t.Helper()
	data, err := imapinterface.NewFakeIMAPClient(accountKey).Select(name, nil).Wait()
	require.NoError(t, err, "folder %s should exist", name)
	return data.NumMessages
}

func paginateUIDs(t *testing.T, folder *Folder, ctx context.Context) []imap.UID {
	t.Helper()
	resp, err := folder.PaginateEmails(ctx, PaginateOptions{BatchSize: 10})
	require.NoError(t, err)
	uids := make([]imap.UID, 0, len(resp.Emails))
	for _, email := range resp.Emails {
		uids = append(uids, email.UID)
	}
	return uids
}

func TestFolderErrorClassifiers(t *testing.T) {
	no := func(code imap.ResponseCode) error {
		return &imap.Error{Type: imap.StatusResponseTypeNo, Code: code}
	}
	noText := func(text string) error {
		return &imap.Error{Type: imap.StatusResponseTypeNo, Text: text}
	}

	for _, tc := range []struct {
		desc    string
		err     error
		missing bool
	}{
		{"nonexistent", no(imap.ResponseCodeNonExistent), true},
		{"trycreate", no(imap.ResponseCodeTryCreate), true},
		{"wrapped nonexistent", fmt.Errorf("select: %w", no(imap.ResponseCodeNonExistent)), true},
		{"missing mailbox", errMailboxMissing, true},
		{"wrapped missing mailbox", fmt.Errorf("select: %w", errMailboxMissing), true},
		{"exchange bare no", noText("INBOX doesn't exist."), true},
		{"dovecot bare no", noText("Mailbox doesn't exist: Kanmail/Done"), true},
		{"cyrus bare no", noText("Mailbox does not exist"), true},
		{"courier bare no", noText("Mailbox does not exist, or must be subscribed to."), true},
		// A name outside the namespace is a resolver bug, not a missing mailbox - surface it
		{"courier outside namespace", noText(
			"Client tried to access nonexistent namespace. (Mailbox name should probably be prefixed with: INBOX.)",
		), false},
		{"uw bare no", noText("Can't open mailbox Archive: no such mailbox"), true},
		{"old gmail bare no", noText("Unknown Mailbox: [Gmail]/Trash (Failure)"), true},
		{"wrapped bare no", fmt.Errorf("select: %w", noText("Mailbox does not exist")), true},
		{"bare no", no(""), false},
		{"permission denied", noText("Permission denied"), false},
		{"transient", noText("Server busy, try again later"), false},
		{"other code overrides text", &imap.Error{
			Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeInUse, Text: "Mailbox does not exist",
		}, false},
		{"in use", no(imap.ResponseCodeInUse), false},
		{"already exists", no(imap.ResponseCodeAlreadyExists), false},
		{"bad", &imap.Error{Type: imap.StatusResponseTypeBad, Text: "Folder could not be found."}, false},
		{"network", io.ErrUnexpectedEOF, false},
	} {
		assert.Equal(t, tc.missing, isMissingMailboxErr(tc.err), "isMissingMailboxErr: %s", tc.desc)
	}
}

func TestMakeExcerpt(t *testing.T) {
	for _, tc := range []struct {
		desc, in, want string
	}{
		{"currency symbols", "Total: $68.00, or €60 or £52", "Total: $68.00, or €60 or £52"},
		{"line breaks become sentences", "Hi Sam\nThanks for v2", "Hi Sam. Thanks for v2"},
		{"line break after punctuation", "Hi Sam,\n\nThanks", "Hi Sam, Thanks"},
		{"markup symbols dropped", "a < b > c + d = e", "a b c d e"},
		{"leading whitespace trimmed", "\n\n  Hello", "Hello"},
	} {
		assert.Equal(t, tc.want, makeExcerpt(tc.in), tc.desc)
	}
}

func TestTextIsReadInItsCharset(t *testing.T) {
	for name, test := range map[string]struct{ charset, raw, want string }{
		"latin-1 is read as windows-1252": {"ISO-8859-1", "Caf\xe9 \x93\xa35\x94", "Café “£5”"},
		"iso-2022-jp":                     {"iso-2022-jp", "\x1b$B$3$s$K$A$O\x1b(B", "こんにちは"},
		"shift_jis":                       {"Shift_JIS", "\x82\xb1\x82\xf1\x82\xc9\x82\xbf\x82\xcd", "こんにちは"},
		"undeclared utf-8":                {"", "Café", "Café"},
		"us-ascii that is utf-8":          {"us-ascii", "Café", "Café"},
		"utf-8 cut mid character":         {"us-ascii", "Café caf\xc3", "Café caf\xc3"},
		"undeclared and not utf-8":        {"", "Caf\xe9", "Café"},
		"unknown charset and not utf-8":   {"x-made-up", "Caf\xe9", "Café"},
		"utf-8 is never guessed at":       {"utf-8", "Caf\xe9", "Caf\xe9"},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, string(toUTF8([]byte(test.raw), test.charset)))
		})
	}
}

func TestDamagedEncodingsAreReadInFull(t *testing.T) {
	for name, test := range map[string]struct{ encoding, raw, want string }{
		"quoted-printable with a form feed": {"QUOTED-PRINTABLE", "caf=C3=A9\x0cnext page", "café\x0cnext page"},
		"quoted-printable cut mid escape":   {"QUOTED-PRINTABLE", "caf=C3=A9 caf=C3=", "café caf\xc3"},
		"quoted-printable soft line break":  {"QUOTED-PRINTABLE", "one \x00=\r\ntwo = three", "one \x00two = three"},
		"base64 with a stray character":     {"BASE64", "aGVsbG8g!d29ybGQ=", "hello world"},
		"base64 padded in chunks":           {"BASE64", "aGVsbG8=\r\nIHdvcmxk\r\n", "hello world"},
		"base64 without padding":            {"BASE64", "aGVsbG8gd29ybGQ", "hello world"},
		"base64 followed by a list footer":  {"BASE64", "aGVsbG8gd29ybGQ=\r\n\r\n-- \r\nSent via the list", "hello world"},
		"not base64 at all":                 {"BASE64", "<p>hello</p>", ""},
	} {
		t.Run(name, func(t *testing.T) {
			part := bodyPartResp{BodyPart: types.BodyPart{Encoding: test.encoding}, Bytes: []byte(test.raw)}
			assert.Equal(t, test.want, string((&Folder{}).decodePart(context.Background(), part)))
		})
	}
}

func TestPaginateMissingFolderIsEmpty(t *testing.T) {
	account, _, ctx := newTestAccount(t)

	resp, err := account.GetFolder("nope").PaginateEmails(ctx, PaginateOptions{BatchSize: 10})
	assert.NoError(t, err)
	assert.Empty(t, resp.Emails)
	assert.Equal(t, 0, resp.Meta.Count)
	assert.True(t, resp.Meta.Exhausted)
	assert.True(t, resp.Meta.Missing)
}

// Displaying a column must not create the mailbox - folders are only created
// when mail is written into them.
func TestReadingMissingFolderDoesNotCreateIt(t *testing.T) {
	account, _, ctx := newTestAccount(t)
	folder := account.GetFolder("nope")

	_, err := folder.PaginateEmails(ctx, PaginateOptions{BatchSize: 10})
	assert.NoError(t, err)
	_, err = folder.SyncEmails(ctx)
	assert.NoError(t, err)

	assert.False(t, fakeFolderExists(t.Name(), "nope"), "folder should not have been created")
}

func TestSyncMissingFolderNeverErrors(t *testing.T) {
	account, _, ctx := newTestAccount(t)
	folder := account.GetFolder("nope")

	for i := range 3 {
		resp, err := folder.SyncEmails(ctx)
		assert.NoError(t, err, "sync %d", i)
		assert.Empty(t, resp.Emails)
		assert.Empty(t, resp.DeletedUIDs)
		assert.True(t, resp.Meta.Missing)
	}
}

// The reported bug: a folder deleted on the server whilst we hold its UIDs must
// empty the column rather than erroring on every sync.
func TestSyncFolderDeletedRemotely(t *testing.T) {
	account, testCaches, ctx := newTestAccount(t)
	for range 3 {
		appendFakeMessage(t, t.Name(), "inbox")
	}

	folder := account.GetFolder("inbox")
	uids := paginateUIDs(t, folder, ctx)
	assert.Len(t, uids, 3)

	imapinterface.DeleteFakeFolder(t.Name(), "inbox")

	resp, err := folder.SyncEmails(ctx)
	assert.NoError(t, err)
	assert.ElementsMatch(t, uids, resp.DeletedUIDs)
	assert.True(t, resp.Meta.Missing)
	assert.Equal(t, 0, resp.Meta.Count)

	// The cached UID list must go, else we'd skip the select probe next launch
	_, _, cachedUIDs, err := testCaches.FolderUIDCache.Get(ctx, account.ID, folder.Name)
	assert.NoError(t, err)
	assert.Empty(t, cachedUIDs)

	// ...but the cached emails stay, ready for the folder coming back
	email, err := testCaches.FolderEmailCache.Get(ctx, account.ID, folder.Name, uids[0])
	assert.NoError(t, err)
	assert.NotNil(t, email)

	// Subsequent syncs are quiet: no error, nothing more to delete
	resp, err = folder.SyncEmails(ctx)
	assert.NoError(t, err)
	assert.Empty(t, resp.DeletedUIDs)
	assert.True(t, resp.Meta.Missing)
}

func TestSyncFolderRestoredRemotely(t *testing.T) {
	account, _, ctx := newTestAccount(t)
	folder := account.GetFolder("inbox")

	imapinterface.DeleteFakeFolder(t.Name(), "inbox")
	resp, err := folder.SyncEmails(ctx)
	require.NoError(t, err)
	require.True(t, resp.Meta.Missing)

	imapinterface.CreateFakeFolder(t.Name(), "inbox")
	appendFakeMessage(t, t.Name(), "inbox")

	// First sync notices the folder is back and resets it
	resp, err = folder.SyncEmails(ctx)
	assert.NoError(t, err)
	assert.False(t, resp.Meta.Missing)
	assert.True(t, resp.Reset, "reset folder must ask the frontend to re-paginate")

	// ...then it behaves as any other folder
	assert.Len(t, paginateUIDs(t, folder, ctx), 1)

	resp, err = folder.SyncEmails(ctx)
	assert.NoError(t, err)
	assert.False(t, resp.Reset)
}

// The reported bug: moving mail into a folder that doesn't exist creates it, but
// the destination is still standing in as empty. Sync can only ever return UIDs
// at or above what's been paginated, so it must flag the reset - without that the
// frontend never paginates and the moved email stays invisible until restart.
func TestSyncFolderCreatedByMove(t *testing.T) {
	account, _, ctx := newTestAccount(t)
	appendFakeMessage(t, t.Name(), "inbox")

	inbox := account.GetFolder("inbox")
	uids := paginateUIDs(t, inbox, ctx)
	require.Len(t, uids, 1)

	// Displaying the (absent) destination column stands it in as empty
	destination := account.GetFolder("brand-new")
	destinationResp, err := destination.PaginateEmails(ctx, PaginateOptions{BatchSize: 10})
	require.NoError(t, err)
	require.True(t, destinationResp.Meta.Missing)

	require.NoError(t, inbox.MoveEmails(ctx, "brand-new", uids))

	resp, err := destination.SyncEmails(ctx)
	assert.NoError(t, err)
	assert.Empty(t, resp.Emails)
	assert.False(t, resp.Meta.Missing)
	assert.True(t, resp.Reset)

	assert.Len(t, paginateUIDs(t, destination, ctx), 1)
}

func TestMoveCreatesMissingDestination(t *testing.T) {
	account, _, ctx := newTestAccount(t)
	appendFakeMessage(t, t.Name(), "inbox")

	folder := account.GetFolder("inbox")
	uids := paginateUIDs(t, folder, ctx)
	require.Len(t, uids, 1)

	assert.NoError(t, folder.MoveEmails(ctx, "brand-new", uids))
	assert.Equal(t, uint32(1), fakeFolderMessages(t, t.Name(), "brand-new"))
}

func TestCopyCreatesMissingDestination(t *testing.T) {
	account, _, ctx := newTestAccount(t)
	appendFakeMessage(t, t.Name(), "inbox")

	folder := account.GetFolder("inbox")
	uids := paginateUIDs(t, folder, ctx)
	require.Len(t, uids, 1)

	assert.NoError(t, folder.CopyEmails(ctx, "brand-new", uids))
	assert.Equal(t, uint32(1), fakeFolderMessages(t, t.Name(), "brand-new"))
	assert.Equal(t, uint32(1), fakeFolderMessages(t, t.Name(), "inbox"))
}

// Saving a sent copy must work even when the account's sent folder has gone
func TestAppendCreatesMissingFolder(t *testing.T) {
	account, _, ctx := newTestAccount(t)
	folder := account.GetFolder("brand-new")

	var b bytes.Buffer
	b.WriteString("Subject: test\r\n\r\nbody")
	uid, err := folder.AppendEmail(ctx, b)
	assert.NoError(t, err)
	assert.Equal(t, imap.UID(1), uid)
	assert.Equal(t, uint32(1), fakeFolderMessages(t, t.Name(), "brand-new"))
}

// Threading searches common folders that may not exist on every account. Servers
// differ in how they report that: some tag the NO with NONEXISTENT, others send a
// bare NO that only a LIST can disambiguate.
func TestSearchMissingFolderReturnsEmpty(t *testing.T) {
	for _, bareNo := range []bool{false, true} {
		t.Run(fmt.Sprintf("bare_no=%v", bareNo), func(t *testing.T) {
			account, _, ctx := newTestAccount(t)
			imapinterface.SetFakeBareStatusResponses(t.Name(), bareNo)
			folder := account.GetFolder("nope")

			emails, err := folder.SearchEmails(ctx, "test", 10)
			assert.NoError(t, err)
			assert.Empty(t, emails)

			results, missing, err := folder.SearchMessageIDs(ctx, []string{"<1@test>"})
			assert.NoError(t, err)
			assert.Empty(t, results)
			assert.Equal(t, []string{"<1@test>"}, missing)

			refResults, refMissing, err := folder.SearchReferences(ctx, []EmailRef{{Reference: "<1@test>"}})
			assert.NoError(t, err)
			assert.Empty(t, refResults)
			assert.Len(t, refMissing, 1)
		})
	}
}

// Message ID lookups fall back to the account's archive/sent/trash folders, which
// are only searched when the account maps them to a real mailbox - probing the
// literal names is what surfaced "Mailbox doesn't exist: archive".
func TestFindMessageIDsOnlySearchesMappedFolders(t *testing.T) {
	// The header carries the msgid bracketed; envelopes (and so searches and
	// results) carry it bare, the way a real client parses it
	const messageID = "found@kanmail"

	setup := func(t *testing.T) (*Account, context.Context) {
		account, _, ctx := newTestAccount(t)
		imapinterface.SetFakeBareStatusResponses(t.Name(), true)
		appendFakeMessageWithID(t, t.Name(), "archive", "<"+messageID+">")
		return account, ctx
	}

	t.Run("unmapped", func(t *testing.T) {
		account, ctx := setup(t)

		emails, err := account.FindMessageIDs(ctx, []string{messageID})
		assert.NoError(t, err)
		assert.Empty(t, emails)
	})

	t.Run("mapped", func(t *testing.T) {
		account, ctx := setup(t)
		account.Folders.Archive = "archive"

		emails, err := account.FindMessageIDs(ctx, []string{messageID})
		require.NoError(t, err)
		require.Len(t, emails, 1)
		assert.Equal(t, messageID, emails[0].MessageID)
	})
}

// Fetching from a missing folder must not fabricate "failed to parse" emails
func TestFetchEmailMissingFolderHasNoPlaceholder(t *testing.T) {
	account, _, ctx := newTestAccount(t)

	email, err := account.GetFolder("nope").FetchEmail(ctx, 1)
	assert.NoError(t, err)
	assert.Nil(t, email)
}

func TestSyncRemovesUnpaginatedUIDs(t *testing.T) {
	for _, tc := range []struct {
		name          string
		removeVisible bool
		addNew        bool
	}{
		{name: "older mail only"},
		{name: "visible and older mail", removeVisible: true},
		{name: "unchanged server count", addNew: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account, _, ctx := newTestAccount(t)
			for i := range 8 {
				appendFakeMessageWithID(t, t.Name(), "inbox", fmt.Sprintf("<%d@example.org>", i))
			}
			folder := account.GetFolder("inbox")
			first, err := folder.PaginateEmails(ctx, PaginateOptions{BatchSize: 2})
			require.NoError(t, err)
			require.Equal(t, 8, first.Meta.Count)
			uids := folder.uids.All()

			// Remove the entire next page before Kanmail asks for it.
			deleted := imap.UIDSetNum(uids[2], uids[3])
			if tc.removeVisible {
				deleted.AddNum(uids[0])
			}
			expungeFakeMessages(t, deleted)
			if tc.addNew {
				appendFakeMessageWithID(t, t.Name(), "inbox", "<new1@example.org>")
				appendFakeMessageWithID(t, t.Name(), "inbox", "<new2@example.org>")
			}

			resp, err := folder.SyncEmails(ctx)
			require.NoError(t, err)
			want := int(fakeFolderMessages(t, t.Name(), "inbox"))
			require.Equal(t, want, resp.Meta.Count)
			if tc.removeVisible {
				assert.Equal(t, []imap.UID{uids[0]}, resp.DeletedUIDs)
			} else {
				assert.Empty(t, resp.DeletedUIDs)
			}
			if tc.addNew {
				assert.Len(t, resp.Emails, 2)
			} else {
				assert.Empty(t, resp.Emails)
			}
			next, err := folder.PaginateEmails(ctx, PaginateOptions{BatchSize: 2})
			require.NoError(t, err)
			require.Len(t, next.Emails, 2)
			assert.ElementsMatch(t, uids[4:6], []imap.UID{next.Emails[0].UID, next.Emails[1].UID})

			reloaded, err := folder.PaginateEmails(ctx, PaginateOptions{Reset: true, BatchSize: 2})
			require.NoError(t, err)
			assert.Equal(t, want, reloaded.Meta.Count)
		})
	}
}

func TestSyncFolderShrinksBelowUIDPaginationThreshold(t *testing.T) {
	account, _, ctx := newTestAccount(t)
	for range uidSearchPaginateThreshold + 2 {
		appendFakeMessage(t, t.Name(), "inbox")
	}
	folder := account.GetFolder("inbox")
	loaded := paginateUIDs(t, folder, ctx)
	require.NotZero(t, folder.uidsStartAt)

	expungeFakeMessages(t, imap.UIDSetNum(loaded[:3]...))
	resp, err := folder.SyncEmails(ctx)
	require.NoError(t, err)
	assert.Empty(t, resp.Emails)
	assert.ElementsMatch(t, loaded[:3], resp.DeletedUIDs)
	assert.Equal(t, uidSearchPaginateThreshold-1, resp.Meta.Count)
	assert.Zero(t, folder.uidsStartAt)
	assert.False(t, resp.Meta.Exhausted)
}

func expungeFakeMessages(t *testing.T, uids imap.UIDSet) {
	t.Helper()
	other := imapinterface.NewFakeIMAPClient(t.Name())
	_, err := other.Select("inbox", nil).Wait()
	require.NoError(t, err)
	_, err = other.Store(uids, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Collect()
	require.NoError(t, err)
	_, err = other.Expunge().Collect()
	require.NoError(t, err)
}
