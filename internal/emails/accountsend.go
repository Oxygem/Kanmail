package emails

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-message"
	"github.com/emersion/go-message/mail"
	"github.com/rs/zerolog"

	"github.com/oxygem/kanmail/internal/emails/smtpinterface"
	"github.com/oxygem/kanmail/internal/types"
)

type SendAttachment struct {
	Path        string `json:"path"`
	Filename    string `json:"filename"`
	ContentType string `json:"contentType"`
}

type SendOptions struct {
	Subject string `json:"subject,omitempty"`
	Text    string `json:"text,omitempty"`
	HTML    string `json:"html,omitempty"`

	To   types.Addresses `json:"to,omitempty"`
	Cc   types.Addresses `json:"cc,omitempty"`
	Bcc  types.Addresses `json:"bcc,omitempty"`
	From types.Address   `json:"from,omitempty"`

	Attachments []SendAttachment `json:"attachments,omitempty"`

	ReplyingTo *types.Email `json:"replyingTo,omitempty"`

	// The saved draft the message was composed from. It carries the thread the
	// message belongs to, and is removed once the message is sent or saved again.
	Draft *types.Email `json:"draft,omitempty"`
}

// Draft is a saved draft loaded back for editing
type Draft struct {
	Email *types.Email `json:"email"`
	// The body as it was written rather than cleaned for display, see
	// Folder.FetchEmailAndSource
	HTML        string           `json:"html"`
	Attachments []SendAttachment `json:"attachments"`
}

// threadReferences is the chain of message IDs the message follows on from,
// oldest first, ending with the one it replies to.
func (o SendOptions) threadReferences() []string {
	switch {
	case o.ReplyingTo != nil:
		return append(slices.Clone(o.ReplyingTo.References), o.ReplyingTo.MessageID)
	case o.Draft != nil:
		return o.Draft.References
	default:
		return nil
	}
}

func newMessageHeader(options SendOptions, date time.Time) mail.Header {
	var header mail.Header

	header.SetDate(date)
	header.GenerateMessageIDWithHostname("com.oxygem.kanmail")

	header.SetSubject(options.Subject)

	header.SetAddressList("To", options.To.MailAddresses())
	header.SetAddressList("Cc", options.Cc.MailAddresses())
	header.SetAddressList("From", []*mail.Address{options.From.MailAddress()})

	// https://datatracker.ietf.org/doc/html/rfc5322#section-3.6.4
	// In-Reply-To is the message being replied to, References is that message's
	// own References followed by its ID.
	if references := options.threadReferences(); len(references) > 0 {
		header.SetMsgIDList("In-Reply-To", references[len(references)-1:])
		header.SetMsgIDList("References", references)
	}

	return header
}

// describeMessage is the email a fetch of a message we just wrote would return.
// The body parts are derived from its bytes with the same extractor folder.go
// runs on fetched mail, keeping Parts/PartText/PartHTML/PartDisplay consistent
// so the frontend can reload it like any other email.
func (a *Account) describeMessage(
	options SendOptions,
	header mail.Header,
	raw []byte,
	date time.Time,
) (*types.Email, error) {
	bodyStructure, err := bodyStructureFromMessage(raw)
	if err != nil {
		return nil, fmt.Errorf("failed to derive body structure from message: %w", err)
	}
	parts, textPart, htmlPart, displayPart := types.ExtractBodyParts(bodyStructure)
	messageID, _ := header.MessageID()

	return &types.Email{
		AccountID:   a.ID,
		Size:        int64(len(raw)),
		Date:        date,
		Subject:     options.Subject,
		Excerpt:     makeSentExcerpt(options.Text, options.HTML),
		From:        []types.Address{options.From},
		To:          options.To,
		CC:          options.Cc,
		BCC:         options.Bcc,
		ReplyTo:     []types.Address{options.From},
		MessageID:   messageID,
		References:  options.threadReferences(),
		Parts:       parts,
		PartText:    textPart,
		PartHTML:    htmlPart,
		PartDisplay: displayPart,
	}, nil
}

func (a *Account) SendEmail(ctx context.Context, options SendOptions) (*types.Email, error) {
	if len(options.To) == 0 {
		return nil, errors.New("no to addresses specified")
	}

	sentAt := time.Now()
	header := newMessageHeader(options, sentAt)

	b, err := writeMessage(header, options)
	if err != nil {
		return nil, err
	}

	// Bcc recipients must never appear in the transmitted headers, but the saved
	// copy keeps them so the sender can still see who was blind copied
	savedCopy := b
	if len(options.Bcc) > 0 {
		savedHeader := header.Copy()
		savedHeader.SetAddressList("Bcc", options.Bcc.MailAddresses())
		if savedCopy, err = writeMessage(savedHeader, options); err != nil {
			return nil, err
		}
	}

	sentFolder := a.resolveFolderName("sent")
	sentFlags := []imap.Flag{imap.FlagSeen}

	sentEmail, err := a.describeMessage(options, header, b.Bytes(), sentAt)
	if err != nil {
		return nil, err
	}
	sentEmail.FolderName = sentFolder
	sentEmail.Flags = sentFlags

	toAddrs := smtpRecipients(options)

	log := zerolog.Ctx(ctx).With().
		Any("from", options.From).
		Any("to", options.To).
		Any("cc", options.Cc).
		Any("bcc", options.Bcc).
		Int("text_bytes", len([]byte(options.Text))).
		Int("html_bytes", len([]byte(options.HTML))).
		Int("attachments", len(options.Attachments)).
		Logger()

	log.Debug().Msg("Sending email")

	if err := a.smtp.WithConnectionOnce(ctx, func(conn smtpinterface.SMTPClient) error {
		if err := conn.SendMail(options.From.Email, toAddrs, bytes.NewReader(b.Bytes())); err != nil {
			return fmt.Errorf("failed to send email: %w", err)
		}
		log.Info().Msg("Sent email")
		return nil
	}); err != nil {
		return nil, fmt.Errorf("failed to send email: %w", err)
	}

	if a.Settings.SaveSentCopies && sentFolder != "" {
		log.Debug().Msg("Saving email")
		if uid, err := a.GetFolder("sent").AppendEmail(ctx, savedCopy, sentFlags...); err != nil {
			// Log, but don't return an error here,  we don't want the user to re-try as it'll be
			// a double-send which is worse.
			zerolog.Ctx(ctx).Err(err).Msg("Failed to save email after sending")
		} else {
			sentEmail.UID = uid
		}
	}

	return sentEmail, nil
}

// SaveDraft stores the message in the drafts folder as it stands, finished or
// not, to carry on with later. Unlike a sent message nothing is required of it.
func (a *Account) SaveDraft(ctx context.Context, options SendOptions) (*types.Email, error) {
	savedAt := time.Now()
	header := newMessageHeader(options, savedAt)
	header.SetAddressList("Bcc", options.Bcc.MailAddresses())

	b, err := writeMessage(header, options)
	if err != nil {
		return nil, err
	}

	folder := a.GetFolder("drafts")
	flags := []imap.Flag{imap.FlagDraft, imap.FlagSeen}

	draft, err := a.describeMessage(options, header, b.Bytes(), savedAt)
	if err != nil {
		return nil, err
	}
	draft.FolderName = folder.Name
	draft.Flags = flags

	if draft.UID, err = folder.AppendEmail(ctx, b, flags...); err != nil {
		return nil, fmt.Errorf("failed to save draft: %w", err)
	}

	// Only a server with UIDPLUS says which UID it gave the draft, and without
	// one the draft can't be replaced by the next save or removed once sent
	if draft.UID == 0 {
		found, _, err := folder.SearchMessageIDs(ctx, []string{draft.MessageID})
		if saved := found[draft.MessageID]; saved != nil {
			draft.UID = saved.UID
		} else {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Saved draft but could not find its UID")
		}
	}

	return draft, nil
}

// smtpRecipients is everyone the message is delivered to, Bcc included
func smtpRecipients(options SendOptions) []string {
	uniqueAddrs := make(map[string]struct{}, len(options.To)+len(options.Cc)+len(options.Bcc))
	for _, addr := range slices.Concat(options.To, options.Cc, options.Bcc) {
		uniqueAddrs[addr.Email] = struct{}{}
	}
	return slices.Sorted(maps.Keys(uniqueAddrs))
}

func writeMessage(header mail.Header, options SendOptions) (bytes.Buffer, error) {
	var b bytes.Buffer

	// Create top level multipart/mixed writer from header for inline + attachments
	mw, err := mail.CreateWriter(&b, header)
	if err != nil {
		return b, err
	}

	// Create inline (text) writer for plain and html texts
	iw, err := mw.CreateInline()
	if err != nil {
		return b, err
	}

	// An alternative with no parts isn't a valid message, so one without any
	// body at all (a draft so far only addressed, say) gets an empty text part
	if options.Text != "" || options.HTML == "" {
		var h mail.InlineHeader
		h.SetContentType("text/plain", nil)
		w, err := iw.CreatePart(h)
		if err != nil {
			return b, err
		}
		if _, err := w.Write([]byte(options.Text)); err != nil {
			return b, err
		} else if err := w.Close(); err != nil {
			return b, err
		}
	}

	if options.HTML != "" {
		var h mail.InlineHeader
		h.SetContentType("text/html", nil)
		w, err := iw.CreatePart(h)
		if err != nil {
			return b, err
		}
		if _, err := w.Write([]byte(options.HTML)); err != nil {
			return b, err
		} else if err := w.Close(); err != nil {
			return b, err
		}
	}

	if err := iw.Close(); err != nil {
		return b, err
	}

	for _, attachment := range options.Attachments {
		var h mail.AttachmentHeader
		h.SetContentType(attachment.ContentType, nil)
		h.SetFilename(filepath.Base(attachment.Path))
		w, err := mw.CreateAttachment(h)
		if err != nil {
			return b, fmt.Errorf("failed to create attachment: %w", err)
		}
		f, err := os.Open(attachment.Path)
		if err != nil {
			return b, fmt.Errorf("failed to open attachment file: %s: %w", attachment.Path, err)
		}
		_, copyErr := io.Copy(w, f)
		closeErr := f.Close()
		if copyErr != nil {
			return b, fmt.Errorf("failed to copy attachment: %w", copyErr)
		}
		if closeErr != nil {
			return b, closeErr
		}
		if err := w.Close(); err != nil {
			return b, fmt.Errorf("failed to close attachment writer: %w", err)
		}
	}

	if err := mw.Close(); err != nil {
		return b, fmt.Errorf("failed to close multiwriter: %w", err)
	}

	return b, nil
}

// makeSentExcerpt produces a short plain-text excerpt for the sent-email list view.
// Prefers the text part; falls back to a naive HTML strip.
func makeSentExcerpt(text, html string) string {
	src := text
	if src == "" {
		src = stripHTMLTags(html)
	}
	src = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		return r
	}, src)
	src = strings.TrimSpace(src)
	if len(src) > 200 {
		src = src[:200]
	}
	return src
}

// bodyStructureFromMessage parses an RFC822 message we just wrote and lifts it
// into an imap.BodyStructure tree — the same shape we'd otherwise receive from
// an IMAP server. Callers can then run types.ExtractBodyParts on it, the same
// way folder.go does for fetched mail.
func bodyStructureFromMessage(raw []byte) (imap.BodyStructure, error) {
	entity, err := message.Read(bytes.NewReader(raw))
	if err != nil && !message.IsUnknownCharset(err) {
		return nil, err
	}
	if entity == nil {
		return nil, nil
	}
	return entityToBodyStructure(entity)
}

func entityToBodyStructure(e *message.Entity) (imap.BodyStructure, error) {
	mediaType, params, _ := e.Header.ContentType()
	typ, subtype, _ := strings.Cut(mediaType, "/")

	if mr := e.MultipartReader(); mr != nil {
		var children []imap.BodyStructure
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil && !message.IsUnknownCharset(err) {
				return nil, err
			}
			child, err := entityToBodyStructure(part)
			if err != nil {
				return nil, err
			}
			children = append(children, child)
		}
		return &imap.BodyStructureMultiPart{
			Subtype:  subtype,
			Children: children,
		}, nil
	}

	bodyBytes, err := io.ReadAll(e.Body)
	if err != nil {
		return nil, err
	}

	var ext *imap.BodyStructureSinglePartExt
	if disp, dispParams, dispErr := e.Header.ContentDisposition(); dispErr == nil && disp != "" {
		ext = &imap.BodyStructureSinglePartExt{
			Disposition: &imap.BodyStructureDisposition{
				Value:  disp,
				Params: dispParams,
			},
		}
	}

	return &imap.BodyStructureSinglePart{
		Type:        typ,
		Subtype:     subtype,
		Params:      params,
		ID:          strings.Trim(e.Header.Get("Content-ID"), "<>"),
		Description: e.Header.Get("Content-Description"),
		Encoding:    e.Header.Get("Content-Transfer-Encoding"),
		Size:        uint32(len(bodyBytes)),
		Extended:    ext,
	}, nil
}

func stripHTMLTags(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inTag := false
	for _, r := range s {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
		case !inTag:
			b.WriteRune(r)
		}
	}
	return b.String()
}
