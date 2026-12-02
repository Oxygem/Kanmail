package services

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/rs/zerolog"

	"github.com/oxygem/kanmail/internal/emails"
	"github.com/oxygem/kanmail/internal/emails/oauth"
	"github.com/oxygem/kanmail/internal/types"
	"github.com/oxygem/kanmail/internal/util"
)

var ErrNoAccount = errors.New("no account found")
var ErrNoEmail = errors.New("no email found")

func labelEmails(emails []*types.Email, folderName types.FolderName) {
	for _, email := range emails {
		email.FolderAliasName = folderName
	}
}

// labelEmailsByFolder stamps emails gathered across an account's folders with
// the logical name of the mailbox each came from.
func labelEmailsByFolder(account *emails.Account, emails []*types.Email) {
	for _, email := range emails {
		email.FolderAliasName = account.DisplayFolderName(email.FolderName)
	}
}

type EmailsService struct {
	log      zerolog.Logger
	app      *AppService
	accounts *AccountsService

	emitFolderSync func(types.AccountID, types.FolderName)
}

func NewEmailsService(log zerolog.Logger, accounts *AccountsService, app *AppService) *EmailsService {
	return &EmailsService{
		log:      log.With().Str("component", "emails").Logger(),
		accounts: accounts,
		app:      app,

		emitFolderSync: app.EmitFolderSync,
	}
}

func (e *EmailsService) ClearOAuthAccessTokens(ctx context.Context) {
	oauth.ClearOAuthAccessTokens()
}

func (e *EmailsService) CloseAccountConnections(
	ctx context.Context,
	accountID types.AccountID,
) error {
	ctx = e.log.With().Str("method", "CloseAccountConnections").Logger().WithContext(ctx)
	defer util.LogAndPanic(ctx)

	e.accounts.CloseAccount(ctx, accountID)
	return nil
}

func (e *EmailsService) CreateSendAttachments(ctx context.Context) ([]emails.SendAttachment, error) {
	ctx = e.log.With().Str("method", "CreateSendAttachments").Logger().WithContext(ctx)
	defer util.LogAndPanic(ctx)

	paths, err := e.app.OpenOpenFilesDialog()
	if err != nil {
		return nil, err
	}
	attachments := make([]emails.SendAttachment, len(paths))

	for i, path := range paths {
		f, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("failed to stat file: %s: %w", path, err)
		} else if f.IsDir() {
			return nil, fmt.Errorf("file is directory: %s", path)
		}
		attachments[i] = emails.SendAttachment{
			Path:        path,
			Filename:    filepath.Base(path),
			ContentType: mime.TypeByExtension(filepath.Ext(path)),
		}
	}

	return attachments, nil
}

func (e *EmailsService) SendEmail(
	ctx context.Context,
	accountID types.AccountID,
	options emails.SendOptions,
) (*types.Email, error) {
	ctx = e.log.With().Str("method", "SendEmail").Logger().WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	email, err := account.SendEmail(ctx, options)
	if err != nil {
		return nil, types.WrapAccountError(accountID, err)
	}
	email.FolderAliasName = "sent"

	// Forwarded attachments were staged into temp dirs - sent now, so clean up
	for _, attachment := range options.Attachments {
		cleanupForwardAttachment(attachment.Path)
	}

	e.emitFolderSync(accountID, "sent")
	if draft := options.Draft; e.removeDraft(ctx, draft) {
		e.emitFolderSync(draft.AccountID, draft.FolderAliasName)
	}

	return email, nil
}

// SaveDraft stores the message in the account's drafts folder, replacing the
// draft it was composed from. The returned draft is the one to pass as the
// next save or send's Draft, so that it gets replaced or removed in turn.
func (e *EmailsService) SaveDraft(
	ctx context.Context,
	accountID types.AccountID,
	options emails.SendOptions,
) (*types.Email, error) {
	ctx = e.log.With().Str("method", "SaveDraft").Logger().WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	draft, err := account.SaveDraft(ctx, options)
	if err != nil {
		return nil, types.WrapAccountError(accountID, err)
	}
	draft.FolderAliasName = "drafts"

	// The from address can be switched to another account's after a draft was
	// saved, leaving the one being replaced in a different account to this one
	if replaced := options.Draft; e.removeDraft(ctx, replaced) && replaced.AccountID != accountID {
		e.emitFolderSync(replaced.AccountID, replaced.FolderAliasName)
	}
	e.emitFolderSync(accountID, "drafts")

	return draft, nil
}

// removeDraft deletes the saved draft a message was composed from, now it has
// been sent or saved again, reporting whether there was one to delete. Failing
// leaves a stale draft behind, which is logged rather than returned: the send
// or save itself worked, and having the user retry that would send or save the
// message twice.
func (e *EmailsService) removeDraft(ctx context.Context, draft *types.Email) bool {
	if draft == nil || draft.UID == 0 {
		return false
	}

	log := zerolog.Ctx(ctx).With().
		Str("draft_account", string(draft.AccountID)).
		Str("draft_folder", string(draft.FolderAliasName)).
		Uint32("draft_uid", uint32(draft.UID)).
		Logger()

	account := e.accounts.GetOrCreateAccount(ctx, draft.AccountID)
	if account == nil {
		log.Error().Msg("No account to remove draft from")
		return false
	}

	if err := account.GetFolder(draft.FolderAliasName).DeleteEmails(ctx, []imap.UID{draft.UID}); err != nil {
		log.Err(err).Msg("Failed to remove draft")
		return false
	}
	log.Debug().Msg("Removed draft")
	return true
}

// GetDraft loads a saved draft back for editing: the email, its body as it was
// written and its attachments staged on disk, ready to be sent or saved again.
func (e *EmailsService) GetDraft(
	ctx context.Context,
	accountID types.AccountID,
	folderName types.FolderName,
	uid imap.UID,
) (*emails.Draft, error) {
	ctx = e.log.With().
		Str("accountID", string(accountID)).
		Str("folder", string(folderName)).
		Str("method", "GetDraft").
		Uint32("uid", uint32(uid)).
		Logger().
		WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	folder := account.GetFolder(folderName)
	email, html, err := folder.FetchEmailAndSource(ctx, uid)
	if err != nil {
		return nil, types.WrapFolderError(accountID, folderName, err)
	}
	email.FolderAliasName = folderName

	attachments, err := stageAttachments(ctx, folder, uid, email.Parts)
	if err != nil {
		return nil, types.WrapFolderError(accountID, folderName, err)
	}

	return &emails.Draft{Email: email, HTML: html, Attachments: attachments}, nil
}

func (e *EmailsService) GetAccountFolderNames(
	ctx context.Context,
	accountID types.AccountID,
) ([]types.FolderName, error) {
	ctx = e.log.With().Str("method", "GetFolderNames").Logger().WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	names, err := account.FetchFolderNames(ctx)
	return names, types.WrapAccountError(accountID, err)
}

// Account search
//

func (e *EmailsService) FindAccountMessageIDs(
	ctx context.Context,
	accountID types.AccountID,
	messageIDs []string,
) ([]*types.Email, error) {
	ctx = e.log.With().
		Str("accountID", string(accountID)).
		Str("method", "FindMessageIDs").
		Logger().
		WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	emails, err := account.FindMessageIDs(ctx, messageIDs)
	labelEmailsByFolder(account, emails)
	return emails, types.WrapAccountError(accountID, err)
}

func (e *EmailsService) SearchAccountReferences(
	ctx context.Context,
	accountID types.AccountID,
	references []emails.EmailRef,
) ([]*types.Email, error) {
	ctx = e.log.With().
		Str("accountID", string(accountID)).
		Str("method", "SearchReferences").
		Logger().
		WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	emails, err := account.SearchReferences(ctx, references)
	labelEmailsByFolder(account, emails)
	return emails, types.WrapAccountError(accountID, err)
}

// Folder search

func (e *EmailsService) SearchAccountFolderEmails(
	ctx context.Context,
	accountID types.AccountID,
	folderName types.FolderName,
	search string,
) ([]*types.Email, error) {
	ctx = e.log.With().
		Str("accountID", string(accountID)).
		Str("method", "SearchAccountFolderEmails").
		Logger().
		WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	folder := account.GetFolder(folderName)
	emails, err := folder.SearchEmails(ctx, search, 100)
	labelEmails(emails, folderName)
	return emails, types.WrapAccountError(accountID, err)
}

func (e *EmailsService) SearchCachedAccountFolderEmails(
	ctx context.Context,
	accountID types.AccountID,
	folderName types.FolderName,
	search string,
) ([]*types.Email, error) {
	ctx = e.log.With().
		Str("accountID", string(accountID)).
		Str("method", "SearchCachedAccountFolderEmails").
		Logger().
		WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	folder := account.GetFolder(folderName)
	emails, err := folder.SearchCachedEmails(ctx, search, 100)
	labelEmails(emails, folderName)
	return emails, types.WrapAccountError(accountID, err)
}

// Folder sync, pagination & get
//

func (e *EmailsService) SyncAccountFolderEmails(
	ctx context.Context,
	accountID types.AccountID,
	folderName types.FolderName,
) (*emails.SyncResp, error) {
	ctx = e.log.With().
		Str("accountID", string(accountID)).
		Str("folder", string(folderName)).
		Str("method", "SyncAccountFolderEmails").
		Logger().
		WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	folder := account.GetFolder(folderName)
	data, err := folder.SyncEmails(ctx)
	if data != nil {
		labelEmails(data.Emails, folderName)
	}
	return data, types.WrapFolderError(accountID, folderName, err)
}

// Get (paginate) more emails for this account folder
func (e *EmailsService) GetAccountFolderEmails(
	ctx context.Context,
	accountID types.AccountID,
	folderName types.FolderName,
	options emails.PaginateOptions,
) (*emails.PaginateResp, error) {
	ctx = e.log.With().
		Str("accountID", string(accountID)).
		Str("folder", string(folderName)).
		Str("method", "GetAccountFolderEmails").
		Int("batch_size", options.BatchSize).
		Bool("reset", options.Reset).
		Logger().
		WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	folder := account.GetFolder(folderName)
	data, err := folder.PaginateEmails(ctx, options)
	if data != nil {
		labelEmails(data.Emails, folderName)
	}
	return data, types.WrapFolderError(accountID, folderName, err)
}

func (e *EmailsService) OneClickAccountFolderEmailUnsubscribe(
	ctx context.Context,
	accountID types.AccountID,
	folderName types.FolderName,
	uid imap.UID,
) error {
	ctx = e.log.With().
		Str("accountID", string(accountID)).
		Str("folder", string(folderName)).
		Str("method", "OneClickAccountFolderEmailUnsubscribe").
		Uint32("uid", uint32(uid)).
		Logger().
		WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	folder := account.GetFolder(folderName)
	email, err := folder.FetchEmail(ctx, uid)
	if err != nil {
		return types.WrapFolderError(accountID, folderName, err)
	} else if email == nil {
		return types.WrapFolderError(accountID, folderName, ErrNoEmail)
	}

	if !email.ListUnsubscribeOneclick || email.ListUnsubscribeURL == "" {
		return types.WrapFolderError(accountID, folderName, fmt.Errorf("email does not support one click unsubscribe"))
	}

	if err := validatePublicHTTPSURL(email.ListUnsubscribeURL); err != nil {
		return types.WrapFolderError(accountID, folderName, fmt.Errorf("refusing unsubscribe POST: %w", err))
	}

	zerolog.Ctx(ctx).Info().
		Str("list_unsubscribe_url", email.ListUnsubscribeURL).
		Msg("Senting unsubscribe POST")

	// See RFC 8058
	resp, err := publicHTTPSClient.Post(
		email.ListUnsubscribeURL,
		"application/x-www-form-urlencoded",
		strings.NewReader("List-Unsubscribe=One-Click"),
	)
	if err != nil {
		return types.WrapFolderError(accountID, folderName, fmt.Errorf("failed to make unsubscribe POST: %w", err))
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		return types.WrapFolderError(accountID, folderName, fmt.Errorf("invalid status from unsubscribe POST: %d", resp.StatusCode))
	}

	return nil
}

func (e *EmailsService) GetAccountFolderEmailAndContent(
	ctx context.Context,
	accountID types.AccountID,
	folderName types.FolderName,
	uid imap.UID,
) (*types.Email, *emails.BodyPartResp, error) {
	ctx = e.log.With().
		Str("accountID", string(accountID)).
		Str("folder", string(folderName)).
		Str("method", "GetAccountFolderEmailAndContent").
		Uint32("uid", uint32(uid)).
		Logger().
		WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return nil, nil, fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	folder := account.GetFolder(folderName)
	email, data, err := folder.FetchEmailAndContent(ctx, uid)
	if email != nil {
		email.FolderAliasName = folderName
	}
	return email, data, types.WrapFolderError(accountID, folderName, err)
}

func (e *EmailsService) GetAccountFolderEmailsContentParts(
	ctx context.Context,
	accountID types.AccountID,
	folderName types.FolderName,
	parts emails.FetchPartsMap,
) (emails.FetchPartsResp, error) {
	ctx = e.log.With().
		Str("accountID", string(accountID)).
		Str("folder", string(folderName)).
		Str("method", "GetAccountFolderEmailsContentParts").
		Int("parts", len(parts)).
		Logger().
		WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	folder := account.GetFolder(folderName)
	data, err := folder.FetchEmailContentParts(ctx, parts)
	return data, types.WrapFolderError(accountID, folderName, err)
}

func (e *EmailsService) DownloadAccountFolderEmailPartData(
	ctx context.Context,
	accountID types.AccountID,
	folderName types.FolderName,
	uid imap.UID,
	part types.BodyPart,
) (string, error) {
	ctx = e.log.With().
		Str("accountID", string(accountID)).
		Str("folder", string(folderName)).
		Str("method", "DownloadAccountFolderEmailPartData").
		Logger().
		WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return "", fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	path, err := e.app.OpenSaveFileDialog(part)
	if err != nil || path == "" {
		return path, types.WrapFolderError(accountID, folderName, err)
	}

	folder := account.GetFolder(folderName)
	parts := emails.FetchPartsMap{uid: part}

	partData, err := folder.FetchEmailPartData(ctx, parts)
	if err != nil {
		return "", types.WrapFolderError(accountID, folderName, err)
	} else if len(partData) == 0 {
		return "", types.WrapFolderError(accountID, folderName, errors.New("part not found"))
	}

	data := partData[uid].Bytes
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", types.WrapFolderError(accountID, folderName, err)
	}

	// The frontend offers to open the file it just downloaded
	e.app.allowOpenFile(path)

	return path, nil
}

// Download attachment parts of an email to temp files so they can be included
// as send attachments when forwarding.
func (e *EmailsService) CreateForwardAttachments(
	ctx context.Context,
	accountID types.AccountID,
	folderName types.FolderName,
	uid imap.UID,
	parts []types.BodyPart,
) ([]emails.SendAttachment, error) {
	ctx = e.log.With().
		Str("accountID", string(accountID)).
		Str("folder", string(folderName)).
		Str("method", "CreateForwardAttachments").
		Int("parts", len(parts)).
		Logger().
		WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	attachments, err := stageAttachments(ctx, account.GetFolder(folderName), uid, parts)
	return attachments, types.WrapFolderError(accountID, folderName, err)
}

// stageAttachments downloads the attachment parts of an email to temp files so
// they can be sent again, as a forward or from a draft. Each part gets its own
// directory as the on-disk filename becomes the attachment filename when sending.
func stageAttachments(
	ctx context.Context,
	folder *emails.Folder,
	uid imap.UID,
	parts []types.BodyPart,
) ([]emails.SendAttachment, error) {
	dir, err := os.MkdirTemp("", forwardAttachmentDirPattern)
	if err != nil {
		return nil, err
	}
	// Nothing references the dir on a failure below, or when none of the parts
	// turn out to be attachments - don't leak it
	staged := false
	defer func() {
		if !staged {
			os.RemoveAll(dir)
		}
	}()

	attachments := make([]emails.SendAttachment, 0, len(parts))
	for i, part := range parts {
		if part.Description == "" {
			continue
		}
		partData, err := folder.FetchEmailPartData(ctx, emails.FetchPartsMap{uid: part})
		if err != nil {
			return nil, err
		} else if len(partData) == 0 {
			return nil, errors.New("part not found")
		}

		// Sanitized so eg ".." can't escape the temp dir
		filename := util.SanitizeFilename(part.Description)
		if filename == "attachment" {
			filename = fmt.Sprintf("attachment-%s", part.PartStr)
		}

		partDir := filepath.Join(dir, strconv.Itoa(i))
		if err := os.MkdirAll(partDir, 0o755); err != nil {
			return nil, err
		}

		path := filepath.Join(partDir, filename)
		if err := os.WriteFile(path, partData[uid].Bytes, 0o644); err != nil {
			return nil, err
		}

		attachments = append(attachments, emails.SendAttachment{
			Path:        path,
			Filename:    filename,
			ContentType: part.Type,
		})
	}

	staged = len(attachments) > 0
	return attachments, nil
}

const forwardAttachmentDirPattern = "kanmail-forward-"

// cleanupForwardAttachment removes the temp directory tree behind a forward
// attachment once it has been sent. Attachments the user picked themselves live
// outside our temp prefix and are never touched.
func cleanupForwardAttachment(attachmentPath string) {
	prefix := filepath.Join(os.TempDir(), forwardAttachmentDirPattern)

	abs, err := filepath.Abs(attachmentPath)
	if err != nil || !strings.HasPrefix(abs, prefix) {
		return
	}

	// Walk up from <root>/<i>/<filename> to the kanmail-forward-XXXX root
	root := abs
	for parent := filepath.Dir(abs); strings.HasPrefix(parent, prefix); parent = filepath.Dir(parent) {
		root = parent
	}
	os.RemoveAll(root)
}

// Folder batch / UID commands
//

func (e *EmailsService) DeleteAccountFolderEmails(
	ctx context.Context,
	accountID types.AccountID,
	folderName types.FolderName,
	uids []imap.UID,
) error {
	ctx = e.log.With().
		Str("accountID", string(accountID)).
		Str("folder", string(folderName)).
		Int("uids", len(uids)).
		Str("method", "DeleteAccountFolderEmails").
		Logger().
		WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	err := account.GetFolder(folderName).DeleteEmails(ctx, uids)
	return types.WrapFolderError(accountID, folderName, err)
}

func (e *EmailsService) MoveAccountFolderEmails(
	ctx context.Context,
	accountID types.AccountID,
	oldFolder, newFolder types.FolderName,
	uids []imap.UID,
) error {
	ctx = e.log.With().
		Str("accountID", string(accountID)).
		Str("old_folder", string(oldFolder)).
		Str("new_folder", string(newFolder)).
		Int("uids", len(uids)).
		Str("method", "MoveAccountFolderEmails").
		Logger().
		WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	err := account.GetFolder(oldFolder).MoveEmails(ctx, newFolder, uids)
	return types.WrapFolderError(accountID, oldFolder, err)
}

func (e *EmailsService) CopyAccountFolderEmails(
	ctx context.Context,
	accountID types.AccountID,
	oldFolder, newFolder types.FolderName,
	uids []imap.UID,
) error {
	ctx = e.log.With().
		Str("accountID", string(accountID)).
		Str("old_folder", string(oldFolder)).
		Str("new_folder", string(newFolder)).
		Int("uids", len(uids)).
		Str("method", "CopyAccountFolderEmails").
		Logger().
		WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	err := account.GetFolder(oldFolder).CopyEmails(ctx, newFolder, uids)
	return types.WrapFolderError(accountID, oldFolder, err)
}

func (e *EmailsService) FlagAccountFolderEmails(
	ctx context.Context,
	accountID types.AccountID,
	folderName types.FolderName,
	uids []imap.UID,
) error {
	ctx = e.log.With().
		Str("accountID", string(accountID)).
		Str("folder", string(folderName)).
		Int("uids", len(uids)).
		Str("method", "FlagAccountFolderEmails").
		Logger().
		WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	err := account.GetFolder(folderName).FlagEmails(ctx, uids)
	return types.WrapFolderError(accountID, folderName, err)
}

func (e *EmailsService) UnflagAccountFolderEmails(
	ctx context.Context,
	accountID types.AccountID,
	folderName types.FolderName,
	uids []imap.UID,
) error {
	ctx = e.log.With().
		Str("accountID", string(accountID)).
		Str("folder", string(folderName)).
		Int("uids", len(uids)).
		Str("method", "UnflagAccountFolderEmails").
		Logger().
		WithContext(ctx)
	defer util.LogAndPanic(ctx)

	account := e.accounts.GetOrCreateAccount(ctx, accountID)
	if account == nil {
		return fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}

	err := account.GetFolder(folderName).UnflagEmails(ctx, uids)
	return types.WrapFolderError(accountID, folderName, err)
}
