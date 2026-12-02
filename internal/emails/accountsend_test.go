package emails

import (
	"bytes"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oxygem/kanmail/internal/emails/imapinterface"
	"github.com/oxygem/kanmail/internal/emails/smtpinterface"
	"github.com/oxygem/kanmail/internal/types"
)

func TestSmtpRecipientsIncludesBcc(t *testing.T) {
	options := SendOptions{
		To:  types.Addresses{{Email: "to@example.com"}},
		Cc:  types.Addresses{{Email: "cc@example.com"}, {Email: "to@example.com"}},
		Bcc: types.Addresses{{Email: "bcc@example.com"}},
	}

	assert.Equal(t, []string{"bcc@example.com", "cc@example.com", "to@example.com"}, smtpRecipients(options))
}

func TestSendEmailKeepsBccOutOfSentHeaders(t *testing.T) {
	account, _, ctx := newTestAccount(t)
	account.Settings.SaveSentCopies = true

	sent, err := account.SendEmail(ctx, SendOptions{
		Subject: "Bcc test",
		HTML:    "<p>Hello</p>",
		From:    types.Address{Email: "me@example.com"},
		To:      types.Addresses{{Email: "to@example.com"}},
		Bcc:     types.Addresses{{Name: "Hidden", Email: "bcc@example.com"}},
	})
	require.NoError(t, err)
	assert.Equal(t, []types.Address{{Name: "Hidden", Email: "bcc@example.com"}}, sent.BCC)
	require.NotZero(t, sent.UID, "sent copy should be saved")

	saved, err := account.GetFolder("sent").FetchEmail(ctx, sent.UID)
	require.NoError(t, err)
	require.Len(t, saved.BCC, 1, "saved copy keeps the Bcc header")
	assert.Equal(t, "bcc@example.com", saved.BCC[0].Email)

	var transmitted *smtpinterface.FakeSentMail
	for _, mail := range smtpinterface.FakeSentMails() {
		if bytes.Contains(mail.Data, []byte("Subject: Bcc test")) {
			transmitted = &mail
		}
	}
	require.NotNil(t, transmitted)
	assert.Contains(t, transmitted.To, "bcc@example.com", "Bcc recipients are delivered to")
	assert.False(t, bytes.Contains(transmitted.Data, []byte("bcc@example.com")), "transmitted message never names Bcc recipients")
}

func lastSentMail(t *testing.T, subject string) smtpinterface.FakeSentMail {
	t.Helper()
	var found *smtpinterface.FakeSentMail
	for _, mail := range smtpinterface.FakeSentMails() {
		if bytes.Contains(mail.Data, []byte("Subject: "+subject)) {
			found = &mail
		}
	}
	require.NotNil(t, found, "no mail sent with subject %q", subject)
	return *found
}

// A draft is whatever has been written so far: no recipients are required, and
// unlike a sent message it keeps its Bcc line
func TestSaveDraftStoresUnfinishedMessage(t *testing.T) {
	account, _, ctx := newTestAccount(t)

	draft, err := account.SaveDraft(ctx, SendOptions{
		Subject: "Half written",
		HTML:    "<div>Dear</div>",
		From:    types.Address{Email: "me@example.com"},
		Bcc:     types.Addresses{{Email: "bcc@example.com"}},
	})
	require.NoError(t, err)
	require.NotZero(t, draft.UID)
	assert.ElementsMatch(t, []imap.Flag{imap.FlagDraft, imap.FlagSeen}, draft.Flags)

	saved, err := account.GetFolder("drafts").FetchEmail(ctx, draft.UID)
	require.NoError(t, err)
	require.NotNil(t, saved)
	assert.Equal(t, "Half written", saved.Subject)
	assert.Equal(t, draft.MessageID, saved.MessageID)
	assert.ElementsMatch(t, []imap.Flag{imap.FlagDraft, imap.FlagSeen}, saved.Flags)
	assert.Empty(t, saved.To)
	require.Len(t, saved.BCC, 1)
	assert.Equal(t, "bcc@example.com", saved.BCC[0].Email)
}

// The editor gets the body back as it was written: cleaning it for display
// would drop pasted images and the marker the signature is swapped by
func TestFetchEmailAndSourceKeepsBodyAsWritten(t *testing.T) {
	account, _, ctx := newTestAccount(t)
	html := `<div>Hello</div><div class="kanmail-signature">Me</div><img src="data:image/png;base64,AAAA">`

	draft, err := account.SaveDraft(ctx, SendOptions{
		Subject: "Source",
		HTML:    html,
		From:    types.Address{Email: "me@example.com"},
	})
	require.NoError(t, err)

	folder := account.GetFolder("drafts")
	email, source, err := folder.FetchEmailAndSource(ctx, draft.UID)
	require.NoError(t, err)
	assert.Equal(t, "Source", email.Subject)
	assert.Equal(t, html, source)

	_, displayed, err := folder.FetchEmailAndContent(ctx, draft.UID)
	require.NoError(t, err)
	assert.NotContains(t, displayed.Data, "kanmail-signature")
	assert.NotContains(t, displayed.Data, "data:image")
}

// A reply saved as a draft, edited and saved again, then sent, is still a
// reply to the same message at every step
func TestDraftKeepsThreadThroughSavesAndSend(t *testing.T) {
	account, _, ctx := newTestAccount(t)
	references := []string{"root@example.com", "parent@example.com"}

	options := SendOptions{
		Subject: "Re: Threaded draft",
		HTML:    "<div>Reply</div>",
		From:    types.Address{Email: "me@example.com"},
		To:      types.Addresses{{Email: "to@example.com"}},
		ReplyingTo: &types.Email{
			MessageID:  "parent@example.com",
			References: []string{"root@example.com"},
		},
	}

	first, err := account.SaveDraft(ctx, options)
	require.NoError(t, err)
	assert.Equal(t, references, first.References)

	folder := account.GetFolder("drafts")
	reopened, err := folder.FetchEmail(ctx, first.UID)
	require.NoError(t, err)
	assert.Equal(t, references, reopened.References)

	options.ReplyingTo = nil
	options.Draft = reopened
	second, err := account.SaveDraft(ctx, options)
	require.NoError(t, err)
	assert.Equal(t, references, second.References)
	assert.NotEqual(t, first.MessageID, second.MessageID)

	options.Draft, err = folder.FetchEmail(ctx, second.UID)
	require.NoError(t, err)
	sent, err := account.SendEmail(ctx, options)
	require.NoError(t, err)
	assert.Equal(t, references, sent.References)

	transmitted := lastSentMail(t, "Re: Threaded draft")
	assert.Contains(t, string(transmitted.Data), "In-Reply-To: <parent@example.com>")
	assert.Contains(t, string(transmitted.Data), "References: <root@example.com> <parent@example.com>")
}

// Without UIDPLUS the server doesn't say which UID the draft got, and it has to
// be found: an unknown UID could never be replaced by the next save
func TestSaveDraftFindsUIDWithoutUIDPlus(t *testing.T) {
	imapinterface.SetFakeUIDPlusSupported(t.Name(), false)
	t.Cleanup(func() { imapinterface.SetFakeUIDPlusSupported(t.Name(), true) })
	account, _, ctx := newTestAccount(t)

	_, err := account.SaveDraft(ctx, SendOptions{Subject: "Another draft"})
	require.NoError(t, err)
	draft, err := account.SaveDraft(ctx, SendOptions{Subject: "Found again"})
	require.NoError(t, err)
	require.NotZero(t, draft.UID)

	saved, err := account.GetFolder("drafts").FetchEmail(ctx, draft.UID)
	require.NoError(t, err)
	require.NotNil(t, saved)
	assert.Equal(t, "Found again", saved.Subject)
}
