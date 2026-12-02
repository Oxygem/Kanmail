package types

import (
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func singlePart(mediaType, subtype string, size uint32) *imap.BodyStructureSinglePart {
	return &imap.BodyStructureSinglePart{Type: mediaType, Subtype: subtype, Size: size}
}

func attachmentPart(mediaType, subtype, filename string, size uint32) *imap.BodyStructureSinglePart {
	part := singlePart(mediaType, subtype, size)
	part.Extended = &imap.BodyStructureSinglePartExt{
		Disposition: &imap.BodyStructureDisposition{
			Value:  "attachment",
			Params: map[string]string{"filename": filename},
		},
	}
	return part
}

func TestExtractBodyPartsPrefersFirstTextPart(t *testing.T) {
	bs := &imap.BodyStructureMultiPart{
		Subtype: "mixed",
		Children: []imap.BodyStructure{
			singlePart("text", "plain", 700),
			singlePart("image", "png", 482252),
			singlePart("text", "plain", 6),
			singlePart("image", "png", 499264),
			singlePart("text", "plain", 10),
		},
	}

	parts, textPart, htmlPart, displayPart := ExtractBodyParts(bs)

	assert.Len(t, parts, 5)
	require.NotNil(t, textPart)
	assert.Equal(t, "1", textPart.PartStr)
	assert.Nil(t, htmlPart)
	assert.Equal(t, textPart, displayPart)
}

func TestExtractBodyPartsPrefersFirstHTMLPart(t *testing.T) {
	bs := &imap.BodyStructureMultiPart{
		Subtype: "mixed",
		Children: []imap.BodyStructure{
			&imap.BodyStructureMultiPart{
				Subtype: "alternative",
				Children: []imap.BodyStructure{
					singlePart("text", "plain", 100),
					singlePart("text", "html", 5000),
				},
			},
			singlePart("image", "png", 482252),
			singlePart("text", "html", 20),
		},
	}

	_, textPart, htmlPart, displayPart := ExtractBodyParts(bs)

	require.NotNil(t, textPart)
	assert.Equal(t, "1.1", textPart.PartStr)
	require.NotNil(t, htmlPart)
	assert.Equal(t, "1.2", htmlPart.PartStr)
	assert.Equal(t, htmlPart, displayPart)
}

func TestExtractBodyPartsIgnoresAttachments(t *testing.T) {
	bs := &imap.BodyStructureMultiPart{
		Subtype: "mixed",
		Children: []imap.BodyStructure{
			singlePart("text", "html", 2000),
			attachmentPart("text", "plain", "server.log", 50000),
			attachmentPart("text", "html", "export.html", 9000),
		},
	}

	parts, textPart, htmlPart, displayPart := ExtractBodyParts(bs)

	assert.Len(t, parts, 3)
	assert.Equal(t, "server.log", parts[1].Description)
	assert.Nil(t, textPart)
	require.NotNil(t, htmlPart)
	assert.Equal(t, "1", htmlPart.PartStr)
	assert.Equal(t, htmlPart, displayPart)
}

func forwardedPart(inner imap.BodyStructure) *imap.BodyStructureSinglePart {
	part := singlePart("message", "rfc822", 4000)
	part.MessageRFC822 = &imap.BodyStructureMessageRFC822{BodyStructure: inner}
	return part
}

func TestExtractBodyPartsWithoutABodyShowsTheOnlyAttachedText(t *testing.T) {
	_, textPart, htmlPart, displayPart := ExtractBodyParts(attachmentPart("text", "html", "message.html", 9000))

	assert.Nil(t, textPart)
	require.NotNil(t, htmlPart)
	assert.Equal(t, "1", htmlPart.PartStr)
	assert.Equal(t, htmlPart, displayPart)

	_, textPart, htmlPart, _ = ExtractBodyParts(&imap.BodyStructureMultiPart{
		Subtype: "mixed",
		Children: []imap.BodyStructure{
			attachmentPart("text", "plain", "a.log", 100),
			attachmentPart("text", "plain", "b.log", 100),
		},
	})

	assert.Nil(t, textPart)
	assert.Nil(t, htmlPart)
}

func TestExtractBodyPartsWithoutABodyShowsTheForwardedMessage(t *testing.T) {
	bs := &imap.BodyStructureMultiPart{
		Subtype: "mixed",
		Children: []imap.BodyStructure{
			attachmentPart("application", "pdf", "scan.pdf", 50000),
			forwardedPart(&imap.BodyStructureMultiPart{
				Subtype: "alternative",
				Children: []imap.BodyStructure{
					singlePart("text", "plain", 100),
					singlePart("text", "html", 5000),
				},
			}),
		},
	}

	parts, textPart, htmlPart, displayPart := ExtractBodyParts(bs)

	assert.Len(t, parts, 2)
	assert.Equal(t, "Forwarded message.eml", parts[1].Description)
	require.NotNil(t, textPart)
	assert.Equal(t, "2.1", textPart.PartStr)
	assert.Equal(t, []int{2, 1}, textPart.PartID)
	require.NotNil(t, htmlPart)
	assert.Equal(t, "2.2", htmlPart.PartStr)
	assert.Equal(t, htmlPart, displayPart)

	_, textPart, _, _ = ExtractBodyParts(forwardedPart(singlePart("text", "plain", 100)))

	require.NotNil(t, textPart)
	assert.Equal(t, "1.1", textPart.PartStr)
}

func TestExtractBodyPartsKeepsItsOwnBodyOverAForwardedMessage(t *testing.T) {
	bs := &imap.BodyStructureMultiPart{
		Subtype: "mixed",
		Children: []imap.BodyStructure{
			singlePart("text", "plain", 40),
			forwardedPart(singlePart("text", "plain", 4000)),
		},
	}

	_, textPart, _, _ := ExtractBodyParts(bs)

	require.NotNil(t, textPart)
	assert.Equal(t, "1", textPart.PartStr)
}

func TestPartsSentWithoutAFilenameAreNamed(t *testing.T) {
	for mediaType, name := range map[string]string{
		"image/jpeg":                "image.jpg",
		"image/png":                 "image.png",
		"image/svg+xml":             "image.svg",
		"image/vnd.microsoft.icon":  "image",
		"message/rfc822":            "Forwarded message.eml",
		"text/calendar":             "invite.ics",
		"application/octet-stream":  "attachment",
		"text/csv":                  "attachment.txt",
		"text/plain":                "",
		"text/html":                 "",
		"application/pgp-signature": "",
	} {
		kind, subtype, _ := strings.Cut(mediaType, "/")
		assert.Equal(t, name, NewBodyPartFromStructure([]int{1}, singlePart(kind, subtype, 10)).Description, mediaType)
	}

	named := attachmentPart("image", "png", "photo.png", 10)
	assert.Equal(t, "photo.png", NewBodyPartFromStructure([]int{1}, named).Description)
}
