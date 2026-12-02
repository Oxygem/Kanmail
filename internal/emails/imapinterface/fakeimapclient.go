package imapinterface

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"hash/fnv"
	"html"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"math/rand"
	"net/mail"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	gomail "github.com/emersion/go-message/mail"
	"github.com/emersion/go-sasl"
	"github.com/rs/zerolog"

	"github.com/oxygem/kanmail/internal/constants"
	"github.com/oxygem/kanmail/internal/types"
)

// Our fake imap client implements IMAPClient
var _ IMAPClient = (*FakeIMAPClient)(nil)

// FakeIMAPClient implements the IMAPClient interface with fake data
// for testing and development purposes
type FakeIMAPClient struct {
	log zerolog.Logger

	store   *fakeIMAPStore
	caps    imap.CapSet
	handler *imapclient.UnilateralDataHandler

	// The real imapclient.Client is safe for concurrent use (eg a watcher
	// closing a connection mid-IDLE), so guard our mutable state to match
	mu            sync.Mutex
	state         imap.ConnState
	currentFolder string
}

func (c *FakeIMAPClient) getCurrentFolder() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.currentFolder
}

// Simple fake command that just returns success
type FakeCommand struct {
	err error
}

func (c *FakeCommand) Wait() error {
	if constants.ENV_DEBUG_FAKE_JITTER != "" {
		// Sleep anywhere between 0-1s
		time.Sleep(time.Millisecond * time.Duration(rand.Intn(1000)))
	}
	return c.err
}

func (c *FakeCommand) Close() error {
	return nil
}

// FakeSearchCommand implements SearchCommand interface
var _ SearchCommand = (*FakeSearchCommand)(nil)

type FakeSearchCommand struct {
	*FakeCommand
	data *imap.SearchData
}

func (c *FakeSearchCommand) Wait() (*imap.SearchData, error) {
	if err := c.FakeCommand.Wait(); err != nil {
		return nil, err
	}
	return c.data, nil
}

// FakeFetchCommand implements FetchCommand interface
var _ FetchCommand = (*FakeFetchCommand)(nil)

type FakeFetchCommand struct {
	*FakeCommand
	messages []*imapclient.FetchMessageBuffer
}

func (c *FakeFetchCommand) Collect() ([]*imapclient.FetchMessageBuffer, error) {
	if err := c.Wait(); err != nil {
		return nil, c.err
	}
	return c.messages, nil
}

// FakeExpungeCommand implements ExpungeCommand interface
var _ ExpungeCommand = (*FakeExpungeCommand)(nil)

type FakeExpungeCommand struct {
	*FakeCommand
	uids []imap.UID
}

func (c *FakeExpungeCommand) Collect() ([]uint32, error) {
	if err := c.Wait(); err != nil {
		return nil, err
	}
	uids := make([]uint32, len(c.uids))
	for i, id := range c.uids {
		uids[i] = uint32(id)
	}
	return uids, nil
}

// FakeSelectCommand implements SelectCommand interface
var _ SelectCommand = (*FakeSelectCommand)(nil)

type FakeSelectCommand struct {
	*FakeCommand
	data *imap.SelectData
}

func (c *FakeSelectCommand) Wait() (*imap.SelectData, error) {
	if err := c.FakeCommand.Wait(); err != nil {
		return nil, err
	}
	return c.data, nil
}

type FakeStatusCommand struct {
	*FakeCommand
	data *imap.StatusData
}

func (c *FakeStatusCommand) Wait() (*imap.StatusData, error) {
	if err := c.FakeCommand.Wait(); err != nil {
		return nil, err
	}
	return c.data, nil
}

// FakeListCommand implements ListCommand interface
var _ ListCommand = (*FakeListCommand)(nil)

type FakeListCommand struct {
	*FakeCommand
	data []*imap.ListData
}

func (c *FakeListCommand) Collect() ([]*imap.ListData, error) {
	if err := c.Wait(); err != nil {
		return nil, err
	}
	return c.data, nil
}

// FakeNamespaceCommand implements NamespaceCommand interface
var _ NamespaceCommand = (*FakeNamespaceCommand)(nil)

type FakeNamespaceCommand struct {
	*FakeCommand
	data *imap.NamespaceData
}

func (c *FakeNamespaceCommand) Wait() (*imap.NamespaceData, error) {
	if err := c.FakeCommand.Wait(); err != nil {
		return nil, err
	}
	return c.data, nil
}

// FakeMoveCommand implements MoveCommand interface
var _ MoveCommand = (*FakeMoveCommand)(nil)

type FakeMoveCommand struct {
	*FakeCommand
	data *imapclient.MoveData
}

func (c *FakeMoveCommand) Wait() (*imapclient.MoveData, error) {
	if err := c.FakeCommand.Wait(); err != nil {
		return nil, err
	}
	return c.data, nil
}

// FakeCopyCommand implements CopyCommand interface
var _ CopyCommand = (*FakeCopyCommand)(nil)

type FakeCopyCommand struct {
	*FakeCommand
	data *imap.CopyData
}

func (c *FakeCopyCommand) Wait() (*imap.CopyData, error) {
	if err := c.FakeCommand.Wait(); err != nil {
		return nil, err
	}
	return c.data, nil
}

// FakeAppendCommand implements AppendCommand interface
var _ AppendCommand = (*FakeAppendCommand)(nil)

type FakeAppendCommand struct {
	*FakeCommand
	store  *fakeIMAPStore
	folder string
	flags  []imap.Flag
	buf    bytes.Buffer
	data   *imap.AppendData
}

func (c *FakeAppendCommand) Wait() (*imap.AppendData, error) {
	if err := c.FakeCommand.Wait(); err != nil {
		return nil, err
	}
	if c.data != nil {
		return c.data, nil
	}

	folder, exists := c.store.getFolder(c.folder)
	if !exists {
		return nil, missingMailboxErr(c.folder)
	}

	msg := parseAppendedMessage(c.buf.Bytes())
	if len(c.flags) > 0 {
		msg.flags = slices.Clone(c.flags)
	}

	folder.mu.Lock()
	msg.uid = folder.uidNext
	folder.uidNext++
	folder.messages.Set(msg.uid, msg)
	folder.exists++
	folder.mu.Unlock()
	folder.notify()

	c.data = &imap.AppendData{}
	if !c.store.uidPlusUnsupported.Load() {
		c.data = &imap.AppendData{UID: msg.uid, UIDValidity: folder.uidValidity}
	}
	return c.data, nil
}

func (c *FakeAppendCommand) Close() error {
	return nil
}

func (c *FakeAppendCommand) Write(b []byte) (int, error) {
	return c.buf.Write(b)
}

// parseAppendedMessage builds a fakeMessage from a raw RFC822 message, falling
// back to a minimal message if parsing fails - fake mode should stay forgiving.
func parseAppendedMessage(raw []byte) *fakeMessage {
	now := time.Now()
	msg := &fakeMessage{
		flags:    []imap.Flag{imap.FlagSeen},
		size:     uint32(len(raw)),
		date:     now,
		envelope: &imap.Envelope{Date: now},
	}

	parsed, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return msg
	}

	header := parsed.Header
	msg.envelope.Subject = header.Get("Subject")
	// Envelope msgids are bare - a real client's parse strips the brackets
	msg.envelope.MessageID = strings.Trim(header.Get("Message-Id"), "<>")
	if inReplyTo := strings.Trim(header.Get("In-Reply-To"), "<>"); inReplyTo != "" {
		msg.envelope.InReplyTo = []string{inReplyTo}
	}
	for _, ref := range strings.Fields(header.Get("References")) {
		if ref = strings.Trim(ref, "<>"); ref != "" {
			msg.references = append(msg.references, ref)
		}
	}
	if date, err := header.Date(); err == nil {
		msg.date = date
		msg.envelope.Date = date
	}
	msg.envelope.From = parseAddressList(header, "From")
	msg.envelope.To = parseAddressList(header, "To")
	msg.envelope.Cc = parseAddressList(header, "Cc")
	msg.envelope.Bcc = parseAddressList(header, "Bcc")

	if body, err := io.ReadAll(parsed.Body); err == nil {
		msg.content = string(body)
	}
	if content, attachments, ok := appendedMessageParts(raw); ok {
		msg.content = content
		msg.attachments = attachments
	}
	return msg
}

// appendedMessageParts picks out of a MIME message what the fake serves back
// for it: the HTML body, or failing that the plain text one, and the
// attachments it names. Their content isn't kept, as with seeded attachments.
func appendedMessageParts(raw []byte) (content string, attachments []fakeAttachment, ok bool) {
	reader, err := gomail.CreateReader(bytes.NewReader(raw))
	if err != nil {
		return "", nil, false
	}

	// Never nil, so fakeMessageAttachments doesn't make one up for the message
	attachments = []fakeAttachment{}
	var text, html string
	for {
		part, err := reader.NextPart()
		if err != nil {
			break
		}
		switch header := part.Header.(type) {
		case *gomail.InlineHeader:
			body, err := io.ReadAll(part.Body)
			if err != nil {
				continue
			}
			switch contentType, _, _ := header.ContentType(); contentType {
			case "text/html":
				html = string(body)
			case "text/plain":
				text = string(body)
			}
		case *gomail.AttachmentHeader:
			filename, _ := header.Filename()
			contentType, _, _ := header.ContentType()
			attachments = append(attachments, fakeAttachment{Filename: filename, Type: contentType})
		}
	}

	if html != "" {
		return html, attachments, true
	}
	return text, attachments, true
}

func parseAddressList(header mail.Header, key string) []imap.Address {
	addrs, err := header.AddressList(key)
	if err != nil {
		return nil
	}
	result := make([]imap.Address, 0, len(addrs))
	for _, addr := range addrs {
		mailbox, host, _ := strings.Cut(addr.Address, "@")
		result = append(result, imap.Address{Name: addr.Name, Mailbox: mailbox, Host: host})
	}
	return result
}

// NewFakeIMAPClient creates a new fake IMAP client backed by the given account's
// store, so each account sees its own distinct set of sample emails.
func NewFakeIMAPClient(accountKey string) *FakeIMAPClient {
	return NewFakeIMAPClientWithHandler(accountKey, nil)
}

// NewFakeIMAPClientWithHandler additionally receives unilateral mailbox updates
// when the selected folder changes, mirroring a real connection's dial options.
func NewFakeIMAPClientWithHandler(accountKey string, handler *imapclient.UnilateralDataHandler) *FakeIMAPClient {
	log := zerolog.Ctx(context.TODO()).With().
		Str("component", "FakeIMAPClient").
		Str("account", accountKey).
		Logger()

	client := &FakeIMAPClient{
		store: getOrCreateFakeStore(accountKey),
		state: imap.ConnStateAuthenticated,
		caps: imap.CapSet{
			imap.CapIMAP4rev1: {},
			imap.CapNamespace: {},
			imap.CapMove:      {},
			imap.CapUIDPlus:   {},
			imap.CapIdle:      {},
		},
		log:     log,
		handler: handler,
	}
	if client.store.namespaceUnsupported.Load() {
		delete(client.caps, imap.CapNamespace)
	}
	if client.store.uidPlusUnsupported.Load() {
		delete(client.caps, imap.CapUIDPlus)
	}

	return client
}

// IMAPClient interface implementation

func (c *FakeIMAPClient) Close() error {
	c.unsubscribeCurrentFolder()
	c.mu.Lock()
	c.currentFolder = ""
	c.state = imap.ConnStateLogout
	c.mu.Unlock()
	return nil
}

func (c *FakeIMAPClient) unsubscribeCurrentFolder() {
	current := c.getCurrentFolder()
	if current == "" {
		return
	}
	if folder, exists := c.store.folders.Get(current); exists {
		folder.unsubscribe(c)
	}
}

func (c *FakeIMAPClient) State() imap.ConnState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

func (c *FakeIMAPClient) Noop() Command {
	return &FakeCommand{err: nil}
}

func (c *FakeIMAPClient) Login(username, password string) Command {
	c.mu.Lock()
	c.state = imap.ConnStateAuthenticated
	c.mu.Unlock()
	return &FakeCommand{err: nil}
}

func (c *FakeIMAPClient) Authenticate(sasl sasl.Client) error {
	c.mu.Lock()
	c.state = imap.ConnStateAuthenticated
	c.mu.Unlock()
	return nil
}

func (c *FakeIMAPClient) Caps() imap.CapSet {
	return c.caps
}

func (c *FakeIMAPClient) Namespace() NamespaceCommand {
	data := c.store.namespaces.Load()
	if data == nil {
		data = &imap.NamespaceData{Personal: []imap.NamespaceDescriptor{{}}}
	}
	return &FakeNamespaceCommand{
		FakeCommand: &FakeCommand{err: nil},
		data:        data,
	}
}

// missingMailboxErr matches a real server rejecting a write to a mailbox that
// isn't there, which clients are expected to handle by creating it.
func missingMailboxErr(name string) *imap.Error {
	return &imap.Error{
		Type: imap.StatusResponseTypeNo,
		Code: imap.ResponseCodeTryCreate,
		Text: fmt.Sprintf("folder %s does not exist", name),
	}
}

func (c *FakeIMAPClient) Select(name string, options *imap.SelectOptions) SelectCommand {
	if err := c.outsideNamespaceErr(name); err != nil {
		return &FakeSelectCommand{FakeCommand: &FakeCommand{err: err}}
	}

	folder, exists := c.store.getFolder(name)
	if !exists {
		// Match the real client: a failed SELECT surfaces as a NO status response,
		// carrying a response code only when the server bothers to send one
		selectErr := &imap.Error{
			Type: imap.StatusResponseTypeNo,
			Code: imap.ResponseCodeNonExistent,
			Text: fmt.Sprintf("folder %s does not exist", name),
		}
		if c.store.bareStatusResponses.Load() {
			selectErr.Code = ""
		}
		return &FakeSelectCommand{FakeCommand: &FakeCommand{err: selectErr}}
	}

	c.unsubscribeCurrentFolder()
	c.mu.Lock()
	// Track however the store spells it, not however the client asked for it
	c.currentFolder = folder.name
	c.mu.Unlock()
	folder.subscribe(c)
	folder.mu.Lock()
	data := &imap.SelectData{
		UIDValidity: folder.uidValidity,
		UIDNext:     folder.uidNext,
		NumMessages: folder.exists,
		Flags:       []imap.Flag{imap.FlagSeen, imap.FlagAnswered, imap.FlagDeleted, imap.FlagDraft},
	}
	folder.mu.Unlock()

	cmd := &FakeSelectCommand{
		FakeCommand: &FakeCommand{err: nil},
		data:        data,
	}

	return cmd
}

func (c *FakeIMAPClient) Status(name string, options *imap.StatusOptions) StatusCommand {
	if err := c.outsideNamespaceErr(name); err != nil {
		return &FakeStatusCommand{FakeCommand: &FakeCommand{err: err}}
	}

	folder, exists := c.store.getFolder(name)
	if !exists {
		return &FakeStatusCommand{FakeCommand: &FakeCommand{err: &imap.Error{
			Type: imap.StatusResponseTypeNo,
			Code: imap.ResponseCodeNonExistent,
			Text: fmt.Sprintf("folder %s does not exist", name),
		}}}
	}

	folder.mu.Lock()
	numMessages := folder.exists
	data := &imap.StatusData{
		Mailbox:     folder.name,
		UIDValidity: folder.uidValidity,
		UIDNext:     folder.uidNext,
		NumMessages: &numMessages,
	}
	folder.mu.Unlock()

	return &FakeStatusCommand{FakeCommand: &FakeCommand{err: nil}, data: data}
}

func (c *FakeIMAPClient) Unselect() Command {
	c.unsubscribeCurrentFolder()
	c.mu.Lock()
	c.currentFolder = ""
	c.mu.Unlock()
	cmd := &FakeCommand{err: nil}
	return cmd
}

// FakeIdleCommand mimics the real IdleCommand lifecycle: Wait blocks until
// Close. Fake change delivery happens via the folder subscription, which is
// active whenever a folder is selected.
type FakeIdleCommand struct {
	once sync.Once
	done chan struct{}
}

func (c *FakeIdleCommand) Close() error {
	c.once.Do(func() { close(c.done) })
	return nil
}

func (c *FakeIdleCommand) Wait() error {
	<-c.done
	return nil
}

func (c *FakeIMAPClient) Idle() (IdleCommand, error) {
	if c.getCurrentFolder() == "" {
		return nil, fmt.Errorf("no folder selected")
	}
	return &FakeIdleCommand{done: make(chan struct{})}, nil
}

// outsideNamespaceErr rejects a mailbox name that isn't the INBOX and doesn't
// sit inside any namespace, matching Courier's refusal - a bare NO rather than
// a TRYCREATE inviting the client to create it.
func (c *FakeIMAPClient) outsideNamespaceErr(name string) error {
	ns := c.store.namespaces.Load()
	if namespacesContain(ns, name) {
		return nil
	}
	return &imap.Error{
		Type: imap.StatusResponseTypeNo,
		Text: fmt.Sprintf(
			"Client tried to access nonexistent namespace. (Mailbox name should probably be prefixed with: %s)",
			types.NamespacesFromIMAP(ns).PersonalRoot(),
		),
	}
}

func (c *FakeIMAPClient) List(reference, pattern string, options *imap.ListOptions) ListCommand {
	ns := c.store.namespaces.Load()
	delim := c.store.delim()

	// LIST "" "" asks for the hierarchy delimiter alone (RFC 3501 6.3.8)
	if reference == "" && pattern == "" {
		return &FakeListCommand{
			FakeCommand: &FakeCommand{err: nil},
			data:        []*imap.ListData{{Attrs: []imap.MailboxAttr{imap.MailboxAttrNoSelect}, Delim: delim}},
		}
	}

	// Candidates are every mailbox in the namespaces plus, when the pattern ends
	// in "%" (RFC 3501 6.3.8), the hierarchy levels above them - reported as
	// \Noselect where no mailbox exists at that level
	selectable := map[string]bool{}
	// Over a copy: getFolder below reads the same map, and exsync.Map holds its
	// read lock for the whole of an Iter, so nesting the two deadlocks
	for name := range c.store.folders.CopyData() {
		if !namespacesContain(ns, name) {
			continue
		}
		selectable[name] = true
		if delim == 0 || !strings.HasSuffix(pattern, "%") {
			continue
		}
		for i, r := range name {
			if r != delim || i == 0 {
				continue
			}
			// A level that is the INBOX under another spelling is that mailbox,
			// not a phantom beside it
			parent := name[:i]
			if folder, exists := c.store.getFolder(parent); exists {
				parent = folder.name
			}
			if _, seen := selectable[parent]; !seen {
				selectable[parent] = false
			}
		}
	}

	var data []*imap.ListData
	for name, isSelectable := range selectable {
		if !imapserver.MatchList(name, delim, reference, pattern) &&
			// The INBOX matches case insensitively (RFC 9051)
			!(strings.EqualFold(reference+pattern, "INBOX") && strings.EqualFold(name, "INBOX")) {
			continue
		}
		attrs := []imap.MailboxAttr{}
		if !isSelectable {
			attrs = append(attrs, imap.MailboxAttrNoSelect)
		}
		data = append(data, &imap.ListData{Attrs: attrs, Mailbox: name, Delim: delim})
	}
	slices.SortFunc(data, func(a, b *imap.ListData) int {
		return strings.Compare(a.Mailbox, b.Mailbox)
	})

	return &FakeListCommand{
		FakeCommand: &FakeCommand{err: nil},
		data:        data,
	}
}

func (c *FakeIMAPClient) Create(name string, options *imap.CreateOptions) Command {
	if err := c.outsideNamespaceErr(name); err != nil {
		return &FakeCommand{err: err}
	}

	if _, exists := c.store.getFolder(name); exists {
		return &FakeCommand{err: &imap.Error{
			Type: imap.StatusResponseTypeNo,
			Code: imap.ResponseCodeAlreadyExists,
			Text: fmt.Sprintf("folder %s already exists", name),
		}}
	}

	// As per a real server: a created mailbox starts empty
	c.store.createEmptyFolderData(name)

	return &FakeCommand{err: nil}
}

func (c *FakeIMAPClient) UIDSearch(criteria *imap.SearchCriteria, options *imap.SearchOptions) SearchCommand {
	if c.getCurrentFolder() == "" {
		cmd := &FakeSearchCommand{
			FakeCommand: &FakeCommand{err: fmt.Errorf("no folder selected")},
		}
		return cmd
	}

	folder, exists := c.store.folders.Get(c.getCurrentFolder())
	if !exists {
		panic("folder does not exist but is current")
	}
	var matchingUIDs []imap.UID

	folder.mu.Lock()
	for uid, msg := range folder.messages.CopyData() {
		if matchesCriteria(uid, msg, criteria) {
			matchingUIDs = append(matchingUIDs, uid)
		}
	}
	folder.mu.Unlock()
	slices.Sort(matchingUIDs)

	data := &imap.SearchData{
		All: imap.UIDSetNum(matchingUIDs...),
	}

	cmd := &FakeSearchCommand{
		FakeCommand: &FakeCommand{err: nil},
		data:        data,
	}
	return cmd
}

// matchesCriteria evaluates the search criteria the app actually uses against a
// message; all set fields must match (zero values are skipped).
func matchesCriteria(uid imap.UID, msg *fakeMessage, criteria *imap.SearchCriteria) bool {
	if criteria == nil {
		return true
	}

	for _, uidSet := range criteria.UID {
		// Contains handles dynamic ranges (eg 123:*), unlike Nums
		if !uidSet.Contains(uid) {
			return false
		}
	}

	if !criteria.Since.IsZero() && msg.date.Before(criteria.Since) {
		return false
	}
	if !criteria.Before.IsZero() && !msg.date.Before(criteria.Before) {
		return false
	}
	if !criteria.SentSince.IsZero() && msg.envelope.Date.Before(criteria.SentSince) {
		return false
	}
	if !criteria.SentBefore.IsZero() && !msg.envelope.Date.Before(criteria.SentBefore) {
		return false
	}

	for _, header := range criteria.Header {
		if !matchesHeader(msg, header) {
			return false
		}
	}
	for _, body := range criteria.Body {
		if !containsFold(msg.content, body) {
			return false
		}
	}
	for _, text := range criteria.Text {
		if !matchesText(msg, text) {
			return false
		}
	}

	for _, flag := range criteria.Flag {
		if !containsFlag(msg.flags, flag) {
			return false
		}
	}
	for _, flag := range criteria.NotFlag {
		if containsFlag(msg.flags, flag) {
			return false
		}
	}

	if criteria.Larger > 0 && int64(msg.size) <= criteria.Larger {
		return false
	}
	if criteria.Smaller > 0 && int64(msg.size) >= criteria.Smaller {
		return false
	}

	for _, not := range criteria.Not {
		if matchesCriteria(uid, msg, &not) {
			return false
		}
	}
	for _, or := range criteria.Or {
		if !matchesCriteria(uid, msg, &or[0]) && !matchesCriteria(uid, msg, &or[1]) {
			return false
		}
	}

	return true
}

func matchesHeader(msg *fakeMessage, field imap.SearchCriteriaHeaderField) bool {
	switch strings.ToLower(field.Key) {
	// Real servers substring-match the raw bracketed msgid headers, where the
	// envelope holds bare msgids - so match the msgid fields bracket-blind
	case "message-id":
		return containsFold(msg.envelope.MessageID, strings.Trim(field.Value, "<>"))
	case "in-reply-to":
		value := strings.Trim(field.Value, "<>")
		return slices.ContainsFunc(msg.envelope.InReplyTo, func(id string) bool {
			return containsFold(id, value)
		})
	case "references":
		value := strings.Trim(field.Value, "<>")
		return slices.ContainsFunc(msg.references, func(id string) bool {
			return containsFold(id, value)
		})
	case "subject":
		return containsFold(msg.envelope.Subject, field.Value)
	case "from":
		return matchesAddresses(msg.envelope.From, field.Value)
	case "to":
		return matchesAddresses(msg.envelope.To, field.Value)
	case "cc":
		return matchesAddresses(msg.envelope.Cc, field.Value)
	case "bcc":
		return matchesAddresses(msg.envelope.Bcc, field.Value)
	default:
		return false
	}
}

func matchesAddresses(addrs []imap.Address, text string) bool {
	return slices.ContainsFunc(addrs, func(addr imap.Address) bool {
		return containsFold(addr.Name, text) || containsFold(addr.Addr(), text)
	})
}

func matchesText(msg *fakeMessage, text string) bool {
	if containsFold(msg.content, text) || containsFold(msg.envelope.Subject, text) {
		return true
	}
	return matchesAddresses(msg.envelope.From, text) || matchesAddresses(msg.envelope.To, text)
}

func containsFold(s, substr string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(substr))
}

// fakeMessageHTML is the text/html alternative a real sender would pair with
// the plain content: escaped, with its paragraphs and line breaks kept, and
// "> " quoted paragraphs in a blockquote as a mail client would write them.
// Content that is already HTML is served as-is.
func fakeMessageHTML(content string) []byte {
	if strings.HasPrefix(content, "<") {
		return []byte(content)
	}

	var b strings.Builder
	for _, paragraph := range strings.Split(content, "\n\n") {
		lines := strings.Split(paragraph, "\n")
		quoted := !slices.ContainsFunc(lines, func(line string) bool {
			return !strings.HasPrefix(line, ">")
		})
		if quoted {
			for i, line := range lines {
				lines[i] = strings.TrimSpace(strings.TrimPrefix(line, ">"))
			}
			b.WriteString("<blockquote><p>")
			b.WriteString(html.EscapeString(strings.Join(lines, "\n")))
			b.WriteString("</p></blockquote>")
			continue
		}
		b.WriteString("<p>")
		b.WriteString(strings.ReplaceAll(html.EscapeString(paragraph), "\n", "<br>"))
		b.WriteString("</p>")
	}
	return []byte(b.String())
}

// fakeMessageAttachments is a message's own attachments, or for 1/10 seeded
// emails without any a generic image so attachments show up across the fake
// mailbox
func fakeMessageAttachments(msg *fakeMessage) []fakeAttachment {
	if msg.attachments != nil {
		return msg.attachments
	}
	if msg.uid%10 == 0 {
		return []fakeAttachment{{Filename: fmt.Sprintf("image-%d.png", msg.uid), Type: "image/png"}}
	}
	return nil
}

// fakeBodyStructure describes a message as a server would: a text and an HTML
// part followed by its attachments, unless it is one of the shapes that has no
// body of its own.
func fakeBodyStructure(msg *fakeMessage) imap.BodyStructure {
	text := func(subtype string) *imap.BodyStructureSinglePart {
		return &imap.BodyStructureSinglePart{Type: "text", Subtype: subtype, Encoding: "7BIT", Size: msg.size}
	}

	var attachments []imap.BodyStructure
	for _, attachment := range fakeMessageAttachments(msg) {
		mediaType, subtype, _ := strings.Cut(attachment.Type, "/")
		attachments = append(attachments, &imap.BodyStructureSinglePart{
			Type:        mediaType,
			Subtype:     subtype,
			Encoding:    "BASE64",
			Description: attachment.Filename,
			Size:        uint32(len(fakeAttachmentBytes(attachment))),
		})
	}

	switch msg.structure {
	case "attachments":
		return &imap.BodyStructureMultiPart{Subtype: "mixed", Children: attachments}
	case "encrypted":
		return &imap.BodyStructureMultiPart{Subtype: "encrypted", Children: []imap.BodyStructure{
			&imap.BodyStructureSinglePart{Type: "application", Subtype: "pgp-encrypted", Encoding: "7BIT", Size: 12},
			&imap.BodyStructureSinglePart{
				Type:     "application",
				Subtype:  "octet-stream",
				Params:   map[string]string{"name": "encrypted.asc"},
				Encoding: "7BIT",
				Size:     msg.size,
			},
		}}
	case "forwarded":
		return &imap.BodyStructureMultiPart{Subtype: "mixed", Children: []imap.BodyStructure{
			&imap.BodyStructureSinglePart{
				Type:          "message",
				Subtype:       "rfc822",
				Encoding:      "7BIT",
				Size:          msg.size,
				MessageRFC822: &imap.BodyStructureMessageRFC822{BodyStructure: text("plain")},
			},
		}}
	case "attached":
		html := text("html")
		html.Extended = &imap.BodyStructureSinglePartExt{Disposition: &imap.BodyStructureDisposition{
			Value:  "attachment",
			Params: map[string]string{"filename": "message.html"},
		}}
		return html
	}

	return &imap.BodyStructureMultiPart{
		Children: append([]imap.BodyStructure{text("plain"), text("html")}, attachments...),
	}
}

// fakeBodySection is the content of one part of the structure above
func fakeBodySection(msg *fakeMessage, part []int) []byte {
	attachment := func(index int) []byte {
		if attachments := fakeMessageAttachments(msg); index >= 0 && index < len(attachments) {
			return fakeAttachmentBytes(attachments[index])
		}
		return []byte(msg.content)
	}

	switch msg.structure {
	case "attachments":
		if len(part) == 1 {
			return attachment(part[0] - 1)
		}
	case "encrypted":
		if slices.Equal(part, []int{1}) {
			return []byte("Version: 1\r\n")
		}
		return []byte("-----BEGIN PGP MESSAGE-----\r\n\r\nhQEMA0tGPFlbbcYJAQf+\r\n-----END PGP MESSAGE-----\r\n")
	case "forwarded":
		if slices.Equal(part, []int{1}) {
			return []byte("Subject: " + msg.envelope.Subject + "\r\n\r\n" + msg.content)
		}
	case "attached":
		return fakeMessageHTML(msg.content)
	default:
		switch {
		case slices.Equal(part, []int{2}):
			return fakeMessageHTML(msg.content)
		case len(part) == 1 && part[0] > 2:
			return attachment(part[0] - 3)
		}
	}
	return []byte(msg.content)
}

var (
	fakeAttachmentCache = map[string][]byte{}
	fakeAttachmentLock  sync.Mutex
)

// fakeAttachmentBytes is the base64 body section for an attachment: a
// gradient PNG coloured by the filename for images, placeholder text otherwise
func fakeAttachmentBytes(attachment fakeAttachment) []byte {
	fakeAttachmentLock.Lock()
	defer fakeAttachmentLock.Unlock()

	key := attachment.Type + ":" + attachment.Filename
	if data, ok := fakeAttachmentCache[key]; ok {
		return data
	}

	raw := []byte("Kanmail fake attachment: " + attachment.Filename)
	if strings.HasPrefix(attachment.Type, "image/") {
		raw = fakeGradientPNG(attachment.Filename)
	}

	data := []byte(base64.StdEncoding.EncodeToString(raw))
	fakeAttachmentCache[key] = data
	return data
}

func fakeGradientPNG(seed string) []byte {
	hash := fnv.New32a()
	hash.Write([]byte(seed))
	hue := float64(hash.Sum32() % 360)

	const width, height = 480, 300
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			shift := (float64(x)/width + float64(y)/height) * 30
			img.Set(x, y, hslColor(hue+shift, 0.55, 0.62+float64(y)/height*0.2))
		}
	}

	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		panic(err)
	}
	return b.Bytes()
}

func hslColor(hue, saturation, lightness float64) color.RGBA {
	hue = math.Mod(hue, 360) / 360
	channel := func(t float64) uint8 {
		q := lightness + saturation - lightness*saturation
		if lightness < 0.5 {
			q = lightness * (1 + saturation)
		}
		p := 2*lightness - q
		t = math.Mod(t+1, 1)
		var v float64
		switch {
		case t < 1.0/6:
			v = p + (q-p)*6*t
		case t < 0.5:
			v = q
		case t < 2.0/3:
			v = p + (q-p)*(2.0/3-t)*6
		default:
			v = p
		}
		return uint8(math.Round(v * 255))
	}
	return color.RGBA{channel(hue + 1.0/3), channel(hue), channel(hue - 1.0/3), 255}
}

// fakeMessageHeaderBytes synthesizes the header body section for a message -
// just the headers the app parses out of it, which the plain text content the
// other sections serve doesn't contain.
func fakeMessageHeaderBytes(msg *fakeMessage) []byte {
	var b strings.Builder
	b.WriteString("Subject: " + msg.envelope.Subject + "\r\n")
	b.WriteString("Message-Id: <" + msg.envelope.MessageID + ">\r\n")
	if len(msg.references) > 0 {
		b.WriteString("References: <" + strings.Join(msg.references, "> <") + ">\r\n")
	}
	if msg.unsubscribe {
		b.WriteString("List-Unsubscribe: <https://lists.example.com/unsubscribe>\r\n")
		b.WriteString("List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n")
	}
	b.WriteString("\r\n")
	return []byte(b.String())
}

func (c *FakeIMAPClient) Fetch(numSet imap.NumSet, options *imap.FetchOptions) FetchCommand {
	if c.getCurrentFolder() == "" {
		cmd := &FakeFetchCommand{
			FakeCommand: &FakeCommand{err: fmt.Errorf("no folder selected")},
		}
		return cmd
	}

	c.log.Debug().Str("current_folder", c.getCurrentFolder()).Msg("Fetch email headers")

	folder, exists := c.store.folders.Get(c.getCurrentFolder())
	if !exists {
		panic("folder does not exist but is current")
	}

	uidSet, ok := numSet.(imap.UIDSet)
	if !ok {
		cmd := &FakeFetchCommand{
			FakeCommand: &FakeCommand{err: fmt.Errorf("fake client only supports UID sets")},
		}
		return cmd
	}

	folder.mu.Lock()
	defer folder.mu.Unlock()

	allMessages := folder.messages.CopyData()
	var uids []imap.UID
	for uid := range allMessages {
		if uidSet.Contains(uid) {
			uids = append(uids, uid)
		}
	}
	slices.Sort(uids)

	var messages []*imapclient.FetchMessageBuffer
	for _, uid := range uids {
		msg := allMessages[uid]
		fetchMsg := &imapclient.FetchMessageBuffer{
			UID:           msg.uid,
			Flags:         slices.Clone(msg.flags),
			RFC822Size:    int64(msg.size),
			Envelope:      msg.envelope,
			BodyStructure: fakeBodyStructure(msg),
		}

		// Add sample body sections if requested
		if options.BodySection != nil {
			fetchMsg.BodySection = make([]imapclient.FetchBodySectionBuffer, len(options.BodySection))
			for i, section := range options.BodySection {
				bytes := fakeBodySection(msg, section.Part)
				if section.Specifier == imap.PartSpecifierHeader {
					bytes = fakeMessageHeaderBytes(msg)
				}
				fetchMsg.BodySection[i] = imapclient.FetchBodySectionBuffer{
					Section: section,
					Bytes:   bytes,
				}
			}
		}

		messages = append(messages, fetchMsg)
	}

	cmd := &FakeFetchCommand{
		FakeCommand: &FakeCommand{err: nil},
		messages:    messages,
	}
	return cmd
}

func (c *FakeIMAPClient) Store(numSet imap.NumSet, flags *imap.StoreFlags, options *imap.StoreOptions) FetchCommand {
	if c.getCurrentFolder() == "" {
		cmd := &FakeFetchCommand{
			FakeCommand: &FakeCommand{err: fmt.Errorf("no folder selected")},
		}
		return cmd
	}

	folder, exists := c.store.folders.Get(c.getCurrentFolder())
	if !exists {
		panic("folder does not exist but is current")
	}

	uidSet, ok := numSet.(imap.UIDSet)
	if !ok {
		cmd := &FakeFetchCommand{
			FakeCommand: &FakeCommand{err: fmt.Errorf("fake client only supports UID sets")},
		}
		return cmd
	}

	// Only update the messages included in numSet
	folder.mu.Lock()
	for uid, msg := range folder.messages.CopyData() {
		if !uidSet.Contains(uid) {
			continue
		}

		// Update flags based on operation
		switch flags.Op {
		case imap.StoreFlagsSet:
			msg.flags = slices.Clone(flags.Flags)
		case imap.StoreFlagsAdd:
			for _, flag := range flags.Flags {
				if !containsFlag(msg.flags, flag) {
					msg.flags = append(msg.flags, flag)
				}
			}
		case imap.StoreFlagsDel:
			msg.flags = removeFlags(msg.flags, flags.Flags)
		}
	}
	folder.mu.Unlock()
	folder.notify()

	// Return empty fetch command as store doesn't return data by default
	cmd := &FakeFetchCommand{
		FakeCommand: &FakeCommand{err: nil},
		messages:    []*imapclient.FetchMessageBuffer{},
	}
	return cmd
}

func (c *FakeIMAPClient) Expunge() ExpungeCommand {
	return c.expunge(nil)
}

func (c *FakeIMAPClient) UIDExpunge(uids imap.UIDSet) ExpungeCommand {
	return c.expunge(uids)
}

// expunge removes messages marked as deleted, restricted to the given UID set if not nil
func (c *FakeIMAPClient) expunge(uids imap.UIDSet) ExpungeCommand {
	if c.getCurrentFolder() == "" {
		cmd := &FakeExpungeCommand{
			FakeCommand: &FakeCommand{err: fmt.Errorf("no folder selected")},
		}
		return cmd
	}

	folder, exists := c.store.folders.Get(c.getCurrentFolder())
	if !exists {
		panic("folder does not exist but is current")
	}
	var expungedUIDs []imap.UID

	folder.mu.Lock()
	for uid, msg := range folder.messages.CopyData() {
		if uids != nil && !uids.Contains(uid) {
			continue
		}
		if containsFlag(msg.flags, imap.FlagDeleted) {
			folder.messages.Delete(uid)
			expungedUIDs = append(expungedUIDs, uid)
			folder.exists--
		}
	}
	folder.mu.Unlock()
	slices.Sort(expungedUIDs)
	if len(expungedUIDs) > 0 {
		folder.notify()
	}

	cmd := &FakeExpungeCommand{
		FakeCommand: &FakeCommand{err: nil},
		uids:        expungedUIDs,
	}
	return cmd
}

// moveOrCopyFolders resolves and validates the source/dest folders and UID set
// shared by Move and Copy.
func (c *FakeIMAPClient) moveOrCopyFolders(numSet imap.NumSet, dest string) (*fakeFolderData, *fakeFolderData, imap.UIDSet, error) {
	if c.getCurrentFolder() == "" {
		return nil, nil, nil, fmt.Errorf("no folder selected")
	}
	uidSet, ok := numSet.(imap.UIDSet)
	if !ok {
		return nil, nil, nil, fmt.Errorf("fake client only supports UID sets")
	}
	srcFolder, exists := c.store.folders.Get(c.getCurrentFolder())
	if !exists {
		panic("folder does not exist but is current")
	}
	if err := c.outsideNamespaceErr(dest); err != nil {
		return nil, nil, nil, err
	}
	destFolder, exists := c.store.getFolder(dest)
	if !exists {
		return nil, nil, nil, missingMailboxErr(dest)
	}
	return srcFolder, destFolder, uidSet, nil
}

func (c *FakeIMAPClient) Move(numSet imap.NumSet, dest string) MoveCommand {
	srcFolder, destFolder, uidSet, err := c.moveOrCopyFolders(numSet, dest)
	if err != nil {
		return &FakeMoveCommand{FakeCommand: &FakeCommand{err: err}}
	}

	srcUIDs, destUIDs := c.store.moveOrCopyMessages(srcFolder, destFolder, uidSet, true)
	cmd := &FakeMoveCommand{
		FakeCommand: &FakeCommand{err: nil},
		data: &imapclient.MoveData{
			UIDValidity: destFolder.uidValidity,
			SourceUIDs:  srcUIDs,
			DestUIDs:    destUIDs,
		},
	}
	return cmd
}

func (c *FakeIMAPClient) Copy(numSet imap.NumSet, dest string) CopyCommand {
	srcFolder, destFolder, uidSet, err := c.moveOrCopyFolders(numSet, dest)
	if err != nil {
		return &FakeCopyCommand{FakeCommand: &FakeCommand{err: err}}
	}

	srcUIDs, destUIDs := c.store.moveOrCopyMessages(srcFolder, destFolder, uidSet, false)
	cmd := &FakeCopyCommand{
		FakeCommand: &FakeCommand{err: nil},
		data: &imap.CopyData{
			UIDValidity: destFolder.uidValidity,
			SourceUIDs:  srcUIDs,
			DestUIDs:    destUIDs,
		},
	}
	return cmd
}

func (c *FakeIMAPClient) Append(name string, size int64, options *imap.AppendOptions) AppendCommand {
	cmd := &FakeAppendCommand{
		FakeCommand: &FakeCommand{err: c.outsideNamespaceErr(name)},
		store:       c.store,
		folder:      name,
	}
	if options != nil {
		cmd.flags = options.Flags
	}
	return cmd
}

// AddCap advertises an extra capability, for tests exercising cap-dependent paths
func (c *FakeIMAPClient) AddCap(cap imap.Cap) {
	c.caps[cap] = struct{}{}
}

// Helper functions

func containsFlag(flags []imap.Flag, flag imap.Flag) bool {
	return slices.Contains(flags, flag)
}

func removeFlags(flags []imap.Flag, toRemove []imap.Flag) []imap.Flag {
	var result []imap.Flag
	for _, flag := range flags {
		if !slices.Contains(toRemove, flag) {
			result = append(result, flag)
		}
	}
	return result
}
