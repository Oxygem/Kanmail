package types

import (
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-message/mail"

	"github.com/oxygem/kanmail/internal/util"
)

type Address struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

func (a Address) MailAddress() *mail.Address {
	return &mail.Address{
		Name:    a.Name,
		Address: a.Email,
	}
}

type Addresses []Address

func (ads Addresses) MailAddresses() []*mail.Address {
	mads := make([]*mail.Address, len(ads))
	for i, addr := range ads {
		mads[i] = addr.MailAddress()
	}
	return mads
}

type BodyPart struct {
	PartID      []int  `json:"partID"`
	PartStr     string `json:"partStr"`
	Type        string `json:"type"`
	Encoding    string `json:"encoding"`
	Charset     string `json:"charset"`
	Size        uint32 `json:"size"`
	ContentID   string `json:"contentID"`
	Description string `json:"description"`
}

func NewBodyPartFromStructure(id []int, bs *imap.BodyStructureSinglePart) BodyPart {
	description := bs.Description
	if description == "" {
		if desc, ok := bs.Params["name"]; ok {
			description = desc
		}
	}
	if description == "" && bs.Extended != nil && bs.Extended.Disposition != nil {
		if desc, ok := bs.Extended.Disposition.Params["filename"]; ok {
			description = desc
		}
	}
	if description == "" {
		description = GeneratedPartName(bs.MediaType())
	}

	return BodyPart{
		PartID:      id,
		PartStr:     util.PartIDToString(id),
		Type:        bs.MediaType(),
		Encoding:    bs.Encoding,
		Charset:     bs.Params["charset"],
		Size:        bs.Size,
		ContentID:   bs.ID,
		Description: description,
	}
}

var generatedPartNames = map[string]string{
	"application/ics":          "invite.ics",
	"application/pdf":          "attachment.pdf",
	"application/pkcs7-mime":   "smime.p7m",
	"application/x-pkcs7-mime": "smime.p7m",
	"message/rfc822":           "Forwarded message.eml",
	"text/calendar":            "invite.ics",
	"text/vcard":               "contact.vcf",
	"text/x-vcard":             "contact.vcf",

	// Bodies, their alternatives and parts that only describe the others
	"application/pgp-encrypted":        "",
	"application/pgp-signature":        "",
	"application/pkcs7-signature":      "",
	"application/x-pkcs7-signature":    "",
	"message/delivery-status":          "",
	"message/disposition-notification": "",
	"text/enriched":                    "",
	"text/html":                        "",
	"text/plain":                       "",
	"text/rfc822-headers":              "",
	"text/watch-html":                  "",
	"text/x-amp-html":                  "",
}

var generatedPartExtensions = map[string]string{
	"jpeg":    "jpg",
	"svg+xml": "svg",
}

// GeneratedPartName is the filename a part sent without one goes by, so that
// it is listed, opened and forwarded as an attachment like any other. Parts
// that aren't content to open have none.
func GeneratedPartName(mediaType string) string {
	if name, ok := generatedPartNames[mediaType]; ok {
		return name
	}

	kind, subtype, _ := strings.Cut(mediaType, "/")
	switch kind {
	case "image", "audio", "video":
		extension, ok := generatedPartExtensions[subtype]
		if !ok {
			extension = strings.TrimPrefix(subtype, "x-")
		}
		if extension == "" || strings.ContainsAny(extension, ".+") {
			return kind
		}
		return kind + "." + extension
	case "text":
		return "attachment.txt"
	}
	return "attachment"
}

// ExtractBodyParts walks an IMAP BodyStructure and produces the flat Parts
// list plus the preferred text, HTML, and display parts. The first non
// attachment text and HTML parts win: clients like Apple Mail interleave inline
// images with filler text parts (text, image, text, image, text) where only the
// first holds the body. The display heuristic picks the text part over HTML when
// their sizes are within 3x (an email with only <p>-wrapped plaintext is treated
// as plain).
//
// A message with no body of its own shows what it does carry instead: the
// one text or HTML file attached to it, else the body of the one message
// forwarded as an attachment.
func ExtractBodyParts(bs imap.BodyStructure) (parts []BodyPart, textPart, htmlPart, displayPart *BodyPart) {
	if bs == nil {
		return nil, nil, nil, nil
	}

	type forwardedMessage struct {
		path []int
		body imap.BodyStructure
	}
	var attachedBodies []BodyPart
	var forwarded []forwardedMessage

	bs.Walk(func(path []int, body imap.BodyStructure) bool {
		bstruct, ok := body.(*imap.BodyStructureSinglePart)
		if !ok {
			return true
		}
		bPart := NewBodyPartFromStructure(path, bstruct)
		parts = append(parts, bPart)
		if bstruct.MessageRFC822 != nil && bstruct.MessageRFC822.BodyStructure != nil {
			forwarded = append(forwarded, forwardedMessage{slices.Clone(path), bstruct.MessageRFC822.BodyStructure})
		}
		isBody := bPart.Type == "text/plain" || bPart.Type == "text/html"
		if isAttachment(bstruct) {
			if isBody {
				attachedBodies = append(attachedBodies, bPart)
			}
			return true
		}
		switch {
		case textPart == nil && bPart.Type == "text/plain":
			textPart = &bPart
		case htmlPart == nil && bPart.Type == "text/html":
			htmlPart = &bPart
		}
		return true
	})

	if textPart == nil && htmlPart == nil {
		switch {
		case len(attachedBodies) == 1 && attachedBodies[0].Type == "text/plain":
			textPart = &attachedBodies[0]
		case len(attachedBodies) == 1:
			htmlPart = &attachedBodies[0]
		case len(forwarded) == 1:
			_, innerText, innerHTML, _ := ExtractBodyParts(forwarded[0].body)
			textPart = nestedBodyPart(forwarded[0].path, innerText)
			htmlPart = nestedBodyPart(forwarded[0].path, innerHTML)
		}
	}

	switch {
	case htmlPart == nil:
		displayPart = textPart
	case textPart == nil:
		displayPart = htmlPart
	case htmlPart.Size < textPart.Size*3:
		displayPart = textPart
	default:
		displayPart = htmlPart
	}
	return
}

// nestedBodyPart addresses a part of a forwarded message from the message it
// is attached to, where its parts are numbered beneath the attachment's own.
func nestedBodyPart(path []int, part *BodyPart) *BodyPart {
	if part == nil {
		return nil
	}
	nested := *part
	nested.PartID = append(slices.Clone(path), part.PartID...)
	nested.PartStr = util.PartIDToString(nested.PartID)
	return &nested
}

func isAttachment(bs *imap.BodyStructureSinglePart) bool {
	disposition := bs.Disposition()
	return disposition != nil && strings.EqualFold(disposition.Value, "attachment")
}

type Email struct {
	// Internal meta
	AccountID AccountID `json:"accountID"`

	// Actual folder name, and alias name used by frontend
	FolderName      FolderName `json:"-"`
	FolderAliasName FolderName `json:"folderName"`

	// Email info + content to render preview
	UID     imap.UID    `json:"uid"`
	Flags   []imap.Flag `json:"flags"`
	Size    int64       `json:"size"`
	Date    time.Time   `json:"date"`
	Subject string      `json:"subject"`
	Excerpt string      `json:"excerpt"`

	// Address data
	From    []Address `json:"from"`
	To      []Address `json:"to"`
	Sender  []Address `json:"sender"`
	CC      []Address `json:"cc"`
	BCC     []Address `json:"bcc"`
	ReplyTo []Address `json:"replyTo"`

	// Threading
	MessageID  string   `json:"messageId"`
	References []string `json:"references"`

	// Data meta
	Parts       []BodyPart `json:"parts"`
	PartText    *BodyPart  `json:"partText"`
	PartHTML    *BodyPart  `json:"partHTML"`
	PartDisplay *BodyPart  `json:"partDisplay"`

	// List-Unsubscribe support (one click POST URL if provided in headers)
	ListUnsubscribeURL      string `json:"listUnsubscribeURL"`
	ListUnsubscribeOneclick bool   `json:"listUnsubscribeOneClick"`
}

func (e Email) GetAddresses() []Address {
	addrs := make([]Address, 0, len(e.From)+len(e.To)+len(e.Sender)+len(e.CC)+len(e.BCC)+len(e.ReplyTo))
	for _, as := range [][]Address{e.From, e.To, e.Sender, e.CC, e.BCC, e.ReplyTo} {
		addrs = append(addrs, as...)
	}
	return addrs
}
