package services

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oxygem/kanmail/internal/caches"
	"github.com/oxygem/kanmail/internal/constants"
	"github.com/oxygem/kanmail/internal/emails"
	"github.com/oxygem/kanmail/internal/emails/imapinterface"
	"github.com/oxygem/kanmail/internal/types"
)

// newTestEmailsService builds an emails service over one account backed by the
// fake IMAP store for this test, shaped like Courier with the given folders.
func newTestEmailsService(t *testing.T, folders ...string) (*EmailsService, types.AccountID, string) {
	t.Helper()

	prev := constants.ENV_DEBUG_FAKE_IMAP
	constants.ENV_DEBUG_FAKE_IMAP = "1"
	t.Cleanup(func() { constants.ENV_DEBUG_FAKE_IMAP = prev })

	key := t.Name()
	for _, name := range []string{"inbox", "sent", "drafts", "archive", "trash"} {
		imapinterface.DeleteFakeFolder(key, name)
	}
	imapinterface.SetFakeNamespaces(key, imap.NamespaceData{
		Personal: []imap.NamespaceDescriptor{{Prefix: "INBOX.", Delim: '.'}},
	})
	for _, name := range folders {
		imapinterface.CreateFakeFolder(key, name)
	}

	testCaches := caches.NewCaches(zerolog.Nop(), path.Join(t.TempDir(), "caches.db"))
	t.Cleanup(func() { testCaches.Close() })

	settings := makeAccountSettings(key)
	settings.IMAPSettings.Username = key
	settings.Settings.Namespaces = types.Namespaces{Personal: []types.Namespace{{Prefix: "INBOX.", Delim: "."}}}
	settings.Folders.Sent = "INBOX.Sent"
	account := emails.NewAccount(settings, testCaches, nil)
	t.Cleanup(func() { account.CloseConnections(context.Background()) })

	accounts := &AccountsService{
		log:      zerolog.Nop(),
		caches:   testCaches,
		accounts: map[types.AccountID]*emails.Account{settings.ID: account},
	}
	service := &EmailsService{
		log:            zerolog.Nop(),
		accounts:       accounts,
		emitFolderSync: func(types.AccountID, types.FolderName) {},
	}
	return service, settings.ID, key
}

func appendTestMessage(t *testing.T, key, folder, messageID string) {
	t.Helper()
	client := imapinterface.NewFakeIMAPClient(key)
	cmd := client.Append(folder, 0, nil)
	_, err := cmd.Write([]byte("Subject: test\r\nMessage-Id: <" + messageID + ">\r\n\r\nbody"))
	require.NoError(t, err)
	_, err = cmd.Wait()
	require.NoError(t, err)
}

func folderNames(emails []*types.Email) []types.FolderName {
	names := make([]types.FolderName, len(emails))
	for i, email := range emails {
		names[i] = email.FolderAliasName
	}
	return names
}

// One mailbox asked for by two names answers each request labelled with the
// name it was asked for, so the frontend files the emails under the column
// that asked - and emails gathered across folders carry the logical name of
// the mailbox they came from
func TestEmailsAreLabelledWithRequestedFolderName(t *testing.T) {
	service, accountID, key := newTestEmailsService(t, "INBOX", "INBOX.Sent", "INBOX.Work")
	ctx := context.Background()
	appendTestMessage(t, key, "INBOX.Work", "work@test")
	appendTestMessage(t, key, "INBOX.Sent", "sent@test")

	paginate := func(folder types.FolderName) *emails.PaginateResp {
		t.Helper()
		resp, err := service.GetAccountFolderEmails(ctx, accountID, folder, emails.PaginateOptions{BatchSize: 10, Reset: true})
		require.NoError(t, err)
		require.Len(t, resp.Emails, 1)
		return resp
	}
	assert.Equal(t, []types.FolderName{"Work"}, folderNames(paginate("Work").Emails))
	assert.Equal(t, []types.FolderName{"INBOX.Work"}, folderNames(paginate("INBOX.Work").Emails))
	assert.Equal(t, []types.FolderName{"sent"}, folderNames(paginate("sent").Emails))

	_, err := service.SyncAccountFolderEmails(ctx, accountID, "inbox.Work")
	require.NoError(t, err)
	appendTestMessage(t, key, "INBOX.Work", "work2@test")
	sync, err := service.SyncAccountFolderEmails(ctx, accountID, "inbox.Work")
	require.NoError(t, err)
	assert.Equal(t, []types.FolderName{"inbox.Work"}, folderNames(sync.Emails))

	found, err := service.FindAccountMessageIDs(ctx, accountID, []string{"work@test", "sent@test"})
	require.NoError(t, err)
	assert.ElementsMatch(t, []types.FolderName{"Work", "sent"}, folderNames(found))

	email, _, err := service.GetAccountFolderEmailAndContent(ctx, accountID, "Work", found[0].UID)
	require.NoError(t, err)
	assert.Equal(t, types.FolderName("Work"), email.FolderAliasName)
}

// Two aliases can point at one mailbox - a server with a single Deleted Items
// for both trash and junk - and the label it gets must be the same every time,
// else the email hops columns on successive refreshes
func TestCrossFolderLabellingIsStable(t *testing.T) {
	service, accountID, key := newTestEmailsService(t, "INBOX", "INBOX.Sent", "INBOX.Deleted Items")
	ctx := context.Background()
	appendTestMessage(t, key, "INBOX.Deleted Items", "gone@test")

	account := service.accounts.GetOrCreateAccount(ctx, accountID)
	account.Folders.Trash = "INBOX.Deleted Items"
	account.Folders.Junk = "INBOX.Deleted Items"

	for range 10 {
		found, err := service.FindAccountMessageIDs(ctx, accountID, []string{"gone@test"})
		require.NoError(t, err)
		require.Len(t, found, 1)
		assert.Equal(t, types.FolderName("trash"), found[0].FolderAliasName)
	}
}

// draftSubjects is what the server has in the drafts mailbox, read as another
// client would rather than through the account's own caches
func draftSubjects(t *testing.T, key string) []string {
	t.Helper()
	client := imapinterface.NewFakeIMAPClient(key)
	_, err := client.Select("INBOX.drafts", nil).Wait()
	require.NoError(t, err)

	found, err := client.UIDSearch(&imap.SearchCriteria{}, nil).Wait()
	require.NoError(t, err)
	messages, err := client.Fetch(imap.UIDSetNum(found.AllUIDs()...), &imap.FetchOptions{Envelope: true}).Collect()
	require.NoError(t, err)

	subjects := make([]string, len(messages))
	for i, message := range messages {
		subjects[i] = message.Envelope.Subject
	}
	return subjects
}

// Saving a draft again replaces the one it was opened from rather than piling
// up a copy per save, and tells the frontend the drafts folder changed
func TestSaveDraftReplacesTheDraftItCameFrom(t *testing.T) {
	service, accountID, key := newTestEmailsService(t, "INBOX", "INBOX.Sent")
	ctx := t.Context()

	var synced []types.FolderName
	service.emitFolderSync = func(_ types.AccountID, folder types.FolderName) {
		synced = append(synced, folder)
	}

	options := emails.SendOptions{
		Subject: "First version",
		HTML:    "<div>One</div>",
		From:    types.Address{Email: "me@example.com"},
	}
	first, err := service.SaveDraft(ctx, accountID, options)
	require.NoError(t, err)
	assert.Equal(t, types.FolderName("drafts"), first.FolderAliasName)
	assert.Equal(t, []string{"First version"}, draftSubjects(t, key))
	assert.Equal(t, []types.FolderName{"drafts"}, synced)

	options.Subject = "Second version"
	options.Draft = first
	second, err := service.SaveDraft(ctx, accountID, options)
	require.NoError(t, err)
	assert.NotEqual(t, first.UID, second.UID)
	assert.Equal(t, []string{"Second version"}, draftSubjects(t, key))
	assert.Equal(t, []types.FolderName{"drafts", "drafts"}, synced)
}

// Sending a draft leaves nothing behind in the drafts folder
func TestSendEmailRemovesTheDraftItCameFrom(t *testing.T) {
	service, accountID, key := newTestEmailsService(t, "INBOX", "INBOX.Sent")
	ctx := t.Context()

	options := emails.SendOptions{
		Subject: "Ready to go",
		HTML:    "<div>Done</div>",
		From:    types.Address{Email: "me@example.com"},
		To:      types.Addresses{{Email: "to@example.com"}},
	}
	_, err := service.SaveDraft(ctx, accountID, emails.SendOptions{Subject: "Unrelated"})
	require.NoError(t, err)
	draft, err := service.SaveDraft(ctx, accountID, options)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"Unrelated", "Ready to go"}, draftSubjects(t, key))

	var synced []types.FolderName
	service.emitFolderSync = func(_ types.AccountID, folder types.FolderName) {
		synced = append(synced, folder)
	}

	options.Draft = draft
	sent, err := service.SendEmail(ctx, accountID, options)
	require.NoError(t, err)
	assert.Equal(t, types.FolderName("sent"), sent.FolderAliasName)
	assert.Equal(t, []string{"Unrelated"}, draftSubjects(t, key))
	assert.Equal(t, []types.FolderName{"sent", "drafts"}, synced)
}

// A send that fails must leave the draft where it was
func TestFailedSendKeepsTheDraft(t *testing.T) {
	service, accountID, key := newTestEmailsService(t, "INBOX", "INBOX.Sent")
	ctx := t.Context()

	options := emails.SendOptions{
		Subject: "No recipients yet",
		From:    types.Address{Email: "me@example.com"},
	}
	draft, err := service.SaveDraft(ctx, accountID, options)
	require.NoError(t, err)

	options.Draft = draft
	_, err = service.SendEmail(ctx, accountID, options)
	require.Error(t, err)
	assert.Equal(t, []string{"No recipients yet"}, draftSubjects(t, key))
}

// Opening a draft gives the editor everything to carry on: who it was to, the
// body as written and the attachments back on disk to be sent again
func TestGetDraftRestoresTheMessage(t *testing.T) {
	service, accountID, _ := newTestEmailsService(t, "INBOX", "INBOX.Sent")
	ctx := t.Context()

	attachmentPath := path.Join(t.TempDir(), "notes.txt")
	require.NoError(t, os.WriteFile(attachmentPath, []byte("attached"), 0o644))
	html := `<div>Body</div><div class="kanmail-signature">Me</div>`

	saved, err := service.SaveDraft(ctx, accountID, emails.SendOptions{
		Subject: "With attachment",
		HTML:    html,
		From:    types.Address{Name: "Me", Email: "me@example.com"},
		To:      types.Addresses{{Email: "to@example.com"}},
		Cc:      types.Addresses{{Email: "cc@example.com"}},
		Bcc:     types.Addresses{{Email: "bcc@example.com"}},
		Attachments: []emails.SendAttachment{{
			Path:        attachmentPath,
			Filename:    "notes.txt",
			ContentType: "text/plain",
		}},
	})
	require.NoError(t, err)

	draft, err := service.GetDraft(ctx, accountID, "drafts", saved.UID)
	require.NoError(t, err)
	assert.Equal(t, "With attachment", draft.Email.Subject)
	assert.Equal(t, types.FolderName("drafts"), draft.Email.FolderAliasName)
	assert.Equal(t, saved.UID, draft.Email.UID)
	assert.Equal(t, html, draft.HTML)
	require.Len(t, draft.Email.To, 1)
	assert.Equal(t, "to@example.com", draft.Email.To[0].Email)
	require.Len(t, draft.Email.CC, 1)
	assert.Equal(t, "cc@example.com", draft.Email.CC[0].Email)
	require.Len(t, draft.Email.BCC, 1)
	assert.Equal(t, "bcc@example.com", draft.Email.BCC[0].Email)

	require.Len(t, draft.Attachments, 1)
	assert.Equal(t, "notes.txt", draft.Attachments[0].Filename)
	assert.FileExists(t, draft.Attachments[0].Path)
	t.Cleanup(func() { cleanupForwardAttachment(draft.Attachments[0].Path) })
}

// Most drafts have no attachments, and opening one must not leave an empty
// staging directory behind each time
func TestGetDraftWithoutAttachmentsStagesNothing(t *testing.T) {
	service, accountID, _ := newTestEmailsService(t, "INBOX", "INBOX.Sent")
	ctx := t.Context()

	saved, err := service.SaveDraft(ctx, accountID, emails.SendOptions{Subject: "Plain", HTML: "<div>Body</div>"})
	require.NoError(t, err)

	staged := func() []string {
		dirs, err := filepath.Glob(filepath.Join(os.TempDir(), forwardAttachmentDirPattern+"*"))
		require.NoError(t, err)
		return dirs
	}
	before := staged()

	draft, err := service.GetDraft(ctx, accountID, "drafts", saved.UID)
	require.NoError(t, err)
	assert.Empty(t, draft.Attachments)
	assert.Equal(t, before, staged())
}
