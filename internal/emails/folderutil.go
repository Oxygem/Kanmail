package emails

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime/quotedprintable"
	"net/textproto"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/rs/zerolog"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/ianaindex"

	"github.com/oxygem/kanmail/internal/emails/imapinterface"
	"github.com/oxygem/kanmail/internal/types"
)

var tempDirForFailedDecodes string

func InitTempDirForFailedDecodes(path string) {
	if err := os.MkdirAll(path, 0o755); err != nil {
		panic(err)
	}
	tempDirForFailedDecodes = path
}

func connFunc(conn imapinterface.IMAPClient) func(context.Context, types.FolderName, func(conn imapinterface.IMAPClient) error) error {
	return func(_ context.Context, _ types.FolderName, fn func(conn imapinterface.IMAPClient) error) error {
		return fn(conn)
	}
}

func imapAddrsToAddrs(imapAddrs []imap.Address) []types.Address {
	addrs := make([]types.Address, len(imapAddrs))
	for i, iAddr := range imapAddrs {
		addrs[i] = types.Address{
			Name:  iAddr.Name,
			Email: iAddr.Mailbox + "@" + iAddr.Host,
		}
	}
	return addrs
}

func (f *Folder) imapMessageToEmail(ctx context.Context, msg *imapclient.FetchMessageBuffer) *types.Email {
	email := types.Email{
		AccountID:  f.AccountID,
		FolderName: f.Name,
		UID:        msg.UID,
		Flags:      msg.Flags,
		Size:       msg.RFC822Size,
	}

	if msg.Envelope != nil {
		email.Date = msg.Envelope.Date
		email.Subject = msg.Envelope.Subject
		email.MessageID = msg.Envelope.MessageID
		email.From = imapAddrsToAddrs(msg.Envelope.From)
		email.To = imapAddrsToAddrs(msg.Envelope.To)
		email.Sender = imapAddrsToAddrs(msg.Envelope.Sender)
		email.CC = imapAddrsToAddrs(msg.Envelope.Cc)
		email.BCC = imapAddrsToAddrs(msg.Envelope.Bcc)
		email.ReplyTo = imapAddrsToAddrs(msg.Envelope.ReplyTo)
	}

	for _, data := range msg.BodySection {
		// Parse the headers body section in the response
		if data.Section.Specifier == imap.PartSpecifierHeader {
			tp := textproto.NewReader(bufio.NewReader(bytes.NewReader(data.Bytes)))
			hdr, err := tp.ReadMIMEHeader()
			if err != nil {
				zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to parse email headers")
				continue
			}

			// Extract reference headers, we want to pull a list of the messageIDs without <>
			refHeaders := hdr.Values("REFERENCES")
			for _, refHeader := range refHeaders {
				refs := strings.Fields(refHeader)
				for _, ref := range refs {
					if strings.HasPrefix(ref, "=?") {
						// Skip RFC2047 "name" parts of the header
						// https://stackoverflow.com/questions/20032959
						continue
					}
					ref = strings.Trim(ref, "<>")
					if ref == "" {
						continue
					}
					email.References = append(email.References, ref)
				}
			}

			unsubHeaders := hdr.Values("LIST-UNSUBSCRIBE")
			unsubPostHeaders := hdr.Values("LIST-UNSUBSCRIBE-POST")

			for _, unsubURLs := range unsubHeaders {
				for _, unsubURL := range strings.Split(unsubURLs, ",") {
					unsubURL = strings.Trim(unsubURL, "<>")
					if strings.HasPrefix(unsubURL, "https://") {
						email.ListUnsubscribeURL = unsubURL
						email.ListUnsubscribeOneclick = len(unsubPostHeaders) == 1 && unsubPostHeaders[0] == "List-Unsubscribe=One-Click"
					}
				}
			}
		}
	}

	// For each in-reply-to value append to the references list if it doesn't already exist. This
	// assumes that the in-reply-to values are "later" in the thread. Ultimately the order should
	// not make a significant difference when calculating the thread.
	if msg.Envelope != nil {
		for _, msgid := range slices.Backward(msg.Envelope.InReplyTo) {
			if msgid == "" || slices.Contains(email.References, msgid) {
				continue
			}
			zerolog.Ctx(ctx).Warn().
				Strs("in_reply_to", msg.Envelope.InReplyTo).
				Strs("references", email.References).
				Msg("Found in-reply-to msgid that is not in references")
			email.References = append(email.References, msgid)
		}
	}

	return &email
}

var isFullHTMLTokens = [][]byte{
	[]byte("<!DOCTYPE"),
	[]byte("<html"),
	[]byte("<HTML"),
	[]byte("<body"),
	[]byte("<BODY"),
}

func isFullHTML(b []byte) bool {
	for _, t := range isFullHTMLTokens {
		if bytes.Contains(b, t) {
			return true
		}
	}
	return false
}

// Mail base64 is line wrapped, so DecodedLen (which counts the CRLFs the decoder skips) is
// only an upper bound and the output must be trimmed to the bytes actually written.
func decodeBase64(in []byte) ([]byte, error) {
	d := make([]byte, base64.StdEncoding.DecodedLen(len(in)))
	n, err := base64.StdEncoding.Decode(d, in)
	if err == nil {
		return d[:n], nil
	}
	return decodeBase64Leniently(in)
}

const base64Whitespace = "\r\n\t "

func isBase64Char(c byte) bool {
	return 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '+' || c == '/'
}

func isBase64Line(line []byte) bool {
	line = bytes.TrimRight(line, "="+base64Whitespace)
	return len(line) > 0 && bytes.IndexFunc(line, func(r rune) bool { return r > 0x7f || !isBase64Char(byte(r)) }) < 0
}

// decodeBase64Leniently reads base64 the strict decoder gives up on part way
// through, which would otherwise cut the message short there: missing padding,
// characters that don't belong (RFC 2045 says to ignore them) and padding in
// the middle from senders that encode in chunks. Padding followed by anything
// but more base64 is the end, as with a footer a mailing list appended. Data
// that doesn't start as base64 at all is left alone.
func decodeBase64Leniently(in []byte) ([]byte, error) {
	in = bytes.TrimLeft(in, base64Whitespace)
	if len(in) > 0 && !isBase64Char(in[0]) {
		return nil, errors.New("not base64 data")
	}

	out := make([]byte, 0, base64.RawStdEncoding.DecodedLen(len(in)))
	chunk := make([]byte, 0, len(in))
	flush := func() {
		if len(chunk)%4 == 1 {
			chunk = chunk[:len(chunk)-1]
		}
		out, _ = base64.RawStdEncoding.AppendDecode(out, chunk)
		chunk = chunk[:0]
	}

	for i := 0; i < len(in); i++ {
		switch c := in[i]; {
		case isBase64Char(c):
			chunk = append(chunk, c)
		case c == '=':
			flush()
			rest := bytes.TrimLeft(in[i:], "="+base64Whitespace)
			line, _, _ := bytes.Cut(rest, []byte("\n"))
			if !isBase64Line(line) {
				return out, nil
			}
			i = len(in) - len(rest) - 1
		}
	}
	flush()
	return out, nil
}

// decodeQuotedPrintableLeniently reads quoted-printable the strict decoder
// gives up on part way through, which would otherwise cut the message short
// there: it stops at control characters (a form feed, the escapes ISO-2022-JP
// is written with) and at an escape cut off by a partial fetch. Anything that
// isn't an escape or a soft line break is kept as it is.
func decodeQuotedPrintableLeniently(in []byte) []byte {
	out := make([]byte, 0, len(in))
	for i := 0; i < len(in); i++ {
		if in[i] != '=' {
			out = append(out, in[i])
			continue
		}

		rest := in[i+1:]
		if len(rest) >= 2 {
			var escaped [1]byte
			if _, err := hex.Decode(escaped[:], rest[:2]); err == nil {
				out = append(out, escaped[0])
				i += 2
				continue
			}
		}

		lineEnd := len(rest) - len(bytes.TrimLeft(rest, " \t\r"))
		switch {
		case lineEnd == len(rest):
			return out
		case rest[lineEnd] == '\n':
			i += lineEnd + 1
		default:
			out = append(out, '=')
		}
	}
	return out
}

// charsetReader decodes text in a named charset as a browser would, which
// reads the Latin-1 labels as Windows-1252 as mail using them often is, before
// the wider set of names mail goes by.
func charsetReader(label string, input io.Reader) (io.Reader, error) {
	enc, err := htmlindex.Get(label)
	if err != nil {
		enc, err = ianaindex.MIME.Encoding(label)
	}
	if err != nil {
		return nil, err
	}
	if enc == nil {
		return nil, fmt.Errorf("unsupported charset: %s", label)
	}
	return enc.NewDecoder().Reader(input), nil
}

func decodeCharset(b []byte, label string) ([]byte, error) {
	r, err := charsetReader(label, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

// withoutPartialRune drops a character cut off at the end, as a partial fetch
// leaves, so that it doesn't make UTF-8 look like something else.
func withoutPartialRune(b []byte) []byte {
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return b[:i]
			}
			break
		}
	}
	return b
}

func isASCII(b []byte) bool {
	for _, c := range b {
		if c >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// toUTF8 converts text from the charset its part declares. Parts that don't
// say, which servers report as us-ascii, are usually UTF-8 and Windows-1252
// when they aren't, as are those in a charset we don't know.
func toUTF8(b []byte, label string) []byte {
	label = strings.ToLower(strings.TrimSpace(label))
	switch label {
	case "utf-8", "utf8":
		return b
	case "", "us-ascii", "ascii":
	default:
		if decoded, err := decodeCharset(b, label); err == nil {
			return decoded
		}
	}

	// A character cut off at the end is only taken for UTF-8 when there is more of it before
	if whole := withoutPartialRune(b); utf8.Valid(whole) && (len(whole) == len(b) || !isASCII(whole)) {
		return b
	}
	if decoded, err := decodeCharset(b, "windows-1252"); err == nil {
		return decoded
	}
	return b
}

func (f *Folder) decodePart(ctx context.Context, in bodyPartResp) []byte {
	var d []byte
	var err error

	// Decode body
	switch strings.ToUpper(in.Encoding) {
	case "7BIT", "8BIT", "BINARY":
		// Not encoded, good as-is
		d = in.Bytes
	case "BASE64":
		d, err = decodeBase64(in.Bytes)
	case "QUOTED-PRINTABLE":
		d, err = io.ReadAll(quotedprintable.NewReader(bytes.NewReader(in.Bytes)))
		if err != nil {
			d, err = decodeQuotedPrintableLeniently(in.Bytes), nil
		}
	default:
		err = fmt.Errorf("unknown encoding: %s", in.Encoding)
	}

	log := zerolog.Ctx(ctx).With().
		Str("encoding", in.Encoding).
		Str("media_type", in.Type).
		Uint32("size", in.Size).
		Logger()

	if err == nil {
		log.Trace().Msg("Body part decoded")
		return d
	}

	if tempDirForFailedDecodes == "" {
		zerolog.Ctx(ctx).Err(err).
			Str("encoding", in.Encoding).
			Str("media_type", in.Type).
			Uint32("size", in.Size).
			Msg("Body part decode failed")
	} else {
		timeStr := strconv.Itoa(int(time.Now().UnixMilli()))
		encoding := in.Encoding
		if encoding == "" {
			encoding = "unknown"
		}
		filename := path.Join(tempDirForFailedDecodes, timeStr+"."+encoding)
		// Raw undecodable mail content - keep it private to the user
		if err := os.WriteFile(filename, in.Bytes, 0o600); err != nil {
			panic(err)
		}
		zerolog.Ctx(ctx).Err(err).
			Str("encoding", in.Encoding).
			Str("media_type", in.Type).
			Uint32("size", in.Size).
			Msgf("Body part decode failed, file saved to: %s", filename)
	}

	// Decode failed: return whatever we got
	return d
}

func (f *Folder) makeBodyPartResp(ctx context.Context, in bodyPartResp) *BodyPartResp {
	log := zerolog.Ctx(ctx).With().
		Str("type", in.Type).
		Str("encoding", in.Encoding).
		Uint32("size", in.Size).
		Logger()

	out := &BodyPartResp{bodyPartResp: in}
	decoded := f.decodePart(ctx, in)
	if strings.HasPrefix(in.Type, "text/") {
		decoded = toUTF8(decoded, in.Charset)
	}

	switch in.Type {
	case "text/html":
		if isFullHTML(decoded) {
			// Full HTML doc: strip script vectors but keep untrusted so the
			// frontend renders it in the isolated iframe
			out.Data = string(fullHTMLCleaner.SanitizeBytes(decoded))
			log.Debug().Msg("Sanitized full HTML document (untrusted)")
		} else {
			// Otherwise sanitize it and flag trusted
			out.Data = string(htmlCleaner.SanitizeBytes(decoded))
			out.Trusted = true
			log.Debug().Msg("Converted HTML -> trusted HTML")
		}
	case "text/plain":
		// Convert any plain text -> HTML via Markdown
		var buf bytes.Buffer
		if err := markdownConverter.Convert(decoded, &buf); err == nil {
			out.Data = buf.String()
			out.Trusted = true
			log.Debug().Msg("Converted plaintext -> trusted markdown")
		} else {
			// Pass as-is, but not trusted so it gets wrapped in an iframe
			out.Data = string(decoded)
			log.Warn().Err(err).Msg("Failed to convert text as mardown -> HTML")
		}
	default:
		// Pass as base64, but not trusted
		out.Data = base64.RawStdEncoding.EncodeToString(decoded)
		log.Warn().Msg("Unknown type for frontend content, passing as-is")
	}

	return out
}

var errMailboxMissing = errors.New("mailbox does not exist")

var missingMailboxTexts = []string{
	"doesn't exist",   // Dovecot <2.4, Exchange online
	"does not exist",  // Cyrus, Courier, Dbmail
	"no such mailbox", // UW-IMAP/MailEnable/Apache James
	"unknown mailbox", // Gmail/Yahoo
}

// isMissingMailboxErr reports a "that mailbox isn't there" failure: the
// NONEXISTENT (SELECT, RFC 5530) or TRYCREATE (APPEND/COPY/MOVE, RFC 9051)
// response codes, or a codeless NO whose text matches known server wordings.
// Any other response code is trusted over the text.
func isMissingMailboxErr(err error) bool {
	if errors.Is(err, errMailboxMissing) {
		return true
	}
	var imapErr *imap.Error
	if !errors.As(err, &imapErr) {
		return false
	}
	if imapErr.Code != "" {
		return imapErr.Code == imap.ResponseCodeNonExistent || imapErr.Code == imap.ResponseCodeTryCreate
	}
	if imapErr.Type != imap.StatusResponseTypeNo {
		return false
	}
	text := strings.ToLower(imapErr.Text)
	return slices.ContainsFunc(missingMailboxTexts, func(fragment string) bool {
		return strings.Contains(text, fragment)
	})
}

// statusUIDNext asks the server for a mailbox's UIDNEXT, for when SELECT didn't
// report it - RFC 3501 says SHOULD, and Courier doesn't. Returns 0 when the
// server won't say either way, leaving the caller to fall back.
func statusUIDNext(ctx context.Context, conn imapinterface.IMAPClient, name types.FolderName) imap.UID {
	data, err := conn.Status(string(name), &imap.StatusOptions{UIDNext: true}).Wait()
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).
			Str("folder", string(name)).
			Msg("Failed to get UIDNEXT from status")
		return 0
	}
	return data.UIDNext
}

func selectFolder(
	ctx context.Context,
	conn imapinterface.IMAPClient,
	name types.FolderName,
) (data *imap.SelectData, missing bool, err error) {
	data, err = conn.Select(string(name), nil).Wait()
	if err == nil {
		return data, false, nil
	}
	if isMissingMailboxErr(err) {
		return nil, true, nil
	}
	return nil, false, err
}
