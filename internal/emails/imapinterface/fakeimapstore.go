package imapinterface

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/brianvoe/gofakeit/v7"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"go.mau.fi/util/exsync"

	"github.com/oxygem/kanmail/internal/constants"
	"github.com/oxygem/kanmail/internal/types"
)

type fakeFolderData struct {
	name        string
	uidValidity uint32
	uidNext     imap.UID
	exists      uint32
	recent      uint32
	// Guards message flag mutation, the counters above and subs; connections in
	// the pool share the store so operate on folders concurrently.
	mu       sync.Mutex
	messages *exsync.Map[imap.UID, *fakeMessage]
	subs     map[*FakeIMAPClient]struct{}
}

func (f *fakeFolderData) subscribe(c *FakeIMAPClient) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.subs == nil {
		f.subs = map[*FakeIMAPClient]struct{}{}
	}
	f.subs[c] = struct{}{}
}

func (f *fakeFolderData) unsubscribe(c *FakeIMAPClient) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.subs, c)
}

// notify delivers a unilateral mailbox update to every subscribed client with a
// handler, mimicking what a real server pushes to IDLE-ing connections.
func (f *fakeFolderData) notify() {
	f.mu.Lock()
	exists := f.exists
	clients := make([]*FakeIMAPClient, 0, len(f.subs))
	for c := range f.subs {
		clients = append(clients, c)
	}
	f.mu.Unlock()

	for _, c := range clients {
		if c.handler != nil && c.handler.Mailbox != nil {
			numMessages := exists
			go c.handler.Mailbox(&imapclient.UnilateralDataMailbox{NumMessages: &numMessages})
		}
	}
}

type fakeMessage struct {
	uid         imap.UID
	flags       []imap.Flag
	size        uint32
	envelope    *imap.Envelope
	date        time.Time
	content     string
	unsubscribe bool
	attachments []fakeAttachment
	structure   string
	// The thread so far, oldest first, as a real References header would carry
	// it - the envelope's InReplyTo alone only ever names the direct parent
	references []string
}

// cloneFakeMessage copies a message for insertion into another folder under a new
// UID. The envelope is shared as it's read-only after creation.
func cloneFakeMessage(msg *fakeMessage, newUID imap.UID) *fakeMessage {
	clone := *msg
	clone.uid = newUID
	clone.flags = slices.Clone(msg.flags)
	return &clone
}

type fakeIMAPStore struct {
	folders      *exsync.Map[string, *fakeFolderData]
	fakeThreads  [][]fakeEmail
	localAddress imap.Address
	// Answer a select of a missing mailbox with a bare NO, no response code, as
	// plenty of real servers do
	bareStatusResponses atomic.Bool
	// Namespaces the server reports and enforces, nil being a flat prefix-less
	// server that accepts any name
	namespaces atomic.Pointer[imap.NamespaceData]
	// Withhold the NAMESPACE capability, as some older servers do
	namespaceUnsupported atomic.Bool
	// Withhold the UIDPLUS capability, and with it the UID an APPEND assigned
	uidPlusUnsupported atomic.Bool
}

// delim is the personal hierarchy delimiter, 0 on a flat server.
func (s *fakeIMAPStore) delim() rune {
	if ns := s.namespaces.Load(); ns != nil && len(ns.Personal) > 0 {
		return ns.Personal[0].Delim
	}
	return 0
}

// namespacesContain reports whether a name is reachable on a server with these
// namespaces: the INBOX always is, anything else must sit inside one of them.
func namespacesContain(ns *imap.NamespaceData, name string) bool {
	return ns == nil || strings.EqualFold(name, "INBOX") ||
		types.NamespacesFromIMAP(ns).Contains(types.FolderName(name))
}

// getFolder looks a mailbox up by name, matching its INBOX segment case
// insensitively as real servers must (RFC 9051) - clients are free to spell the
// INBOX, and so anything under it, any way they like.
func (s *fakeIMAPStore) getFolder(name string) (*fakeFolderData, bool) {
	if folder, exists := s.folders.Get(name); exists {
		return folder, true
	}

	delim := ""
	if d := s.delim(); d != 0 {
		delim = string(d)
	}
	head := name
	if delim != "" {
		head, _, _ = strings.Cut(name, delim)
	}
	if !types.FolderName(head).IsInbox() {
		return nil, false
	}

	// Should more than one spelling be stored, pick the same one every time
	canonical := types.FolderName(name).Canonical(delim)
	var match *fakeFolderData
	for stored, folder := range s.folders.CopyData() {
		if types.FolderName(stored).Canonical(delim) == canonical && (match == nil || stored < match.name) {
			match = folder
		}
	}
	return match, match != nil
}

var (
	fakeStores     = map[string]*fakeIMAPStore{}
	fakeStoresLock sync.Mutex
)

func init() {
	switch constants.ENV_DEBUG_FAKE_IMAP {
	case "":
	case "gallery", "threads":
		loadFakeData(constants.ENV_DEBUG_FAKE_IMAP, &fakeGalleryData)
	default:
		// Load the thread pool once up front; per-account stores draw from it.
		fakeThreadPool = buildFakeThreadPool()
	}
}

// getOrCreateFakeStore returns the store for an account, allocating it a disjoint
// slice of the shared thread pool on first access so accounts don't share emails.
func getOrCreateFakeStore(accountKey string) *fakeIMAPStore {
	fakeStoresLock.Lock()
	defer fakeStoresLock.Unlock()

	if store, ok := fakeStores[accountKey]; ok {
		return store
	}

	store := &fakeIMAPStore{
		folders:      exsync.NewMap[string, *fakeFolderData](),
		fakeThreads:  allocateAccountThreads(),
		localAddress: makeIMAPAddress(),
	}
	if threads, staged := fakeGalleryData.Accounts[accountKey]; staged {
		store.fakeThreads = threads
		store.localAddress = fakeGalleryData.ownerAddress(accountKey)
	}
	store.createAllFoldersFromThreads()
	fakeStores[accountKey] = store
	return store
}

// CreateFakeFolder creates an empty folder in an account's fake store, for
// tests that need a mailbox to exist without any messages in it.
func CreateFakeFolder(accountKey, name string) {
	getOrCreateFakeStore(accountKey).createEmptyFolderData(name)
}

// DeleteFakeFolder removes a folder from an account's fake store, simulating a
// mailbox deleted by another client.
func DeleteFakeFolder(accountKey, name string) {
	store := getOrCreateFakeStore(accountKey)
	if folder, exists := store.getFolder(name); exists {
		store.folders.Delete(folder.name)
	}
}

// SetFakeBareStatusResponses makes an account's fake server reject a select of a
// missing mailbox with a bare NO instead of tagging it NONEXISTENT, matching
// servers whose absent mailboxes are only identifiable via LIST.
func SetFakeBareStatusResponses(accountKey string, bare bool) {
	getOrCreateFakeStore(accountKey).bareStatusResponses.Store(bare)
}

// SetFakeNamespaces shapes an account's fake server's namespaces: what it
// reports via NAMESPACE, where LIST finds mailboxes and which names it accepts
// at all - anything outside them is rejected outright, the way Courier does.
// No personal namespace restores the default flat, prefix-less server.
func SetFakeNamespaces(accountKey string, data imap.NamespaceData) {
	store := getOrCreateFakeStore(accountKey)
	if len(data.Personal) == 0 {
		store.namespaces.Store(nil)
		return
	}
	store.namespaces.Store(&data)
}

// SetFakeNamespaceSupported toggles whether an account's fake server advertises
// the NAMESPACE capability at all.
func SetFakeNamespaceSupported(accountKey string, supported bool) {
	getOrCreateFakeStore(accountKey).namespaceUnsupported.Store(!supported)
}

// SetFakeUIDPlusSupported toggles whether an account's fake server advertises
// UIDPLUS, without which it doesn't say which UID an appended message got.
func SetFakeUIDPlusSupported(accountKey string, supported bool) {
	getOrCreateFakeStore(accountKey).uidPlusUnsupported.Store(!supported)
}

var standardFakeFolders = []string{"inbox", "sent", "drafts", "archive", "trash"}

// threadFolderPatterns returns the patterns used to spread each thread's emails
// across folders. Any extra seeded folders get a pattern of their own so threads
// are shared out between them as well as the standard folders.
func threadFolderPatterns(extraFolders []string) [][]string {
	patterns := [][]string{
		// Normal conversation: inbox -> sent -> inbox
		{"inbox", "sent", "inbox", "sent", "inbox"},
		// Draft scenario: some emails in drafts
		{"inbox", "drafts", "sent", "inbox"},
		// Trashed thread w/later replies
		{"trash", "inbox", "sent", "inbox"},
		// Archive scenario: older conversation
		{"archive", "sent", "archive"},
	}

	for _, name := range extraFolders {
		patterns = append(patterns, []string{name, "sent", name})
	}

	return patterns
}

func newFakeFolderData(folderName string) *fakeFolderData {
	return &fakeFolderData{
		name:        folderName,
		uidValidity: 1234567890,
		uidNext:     1,
		exists:      0,
		recent:      0,
		messages:    exsync.NewMap[imap.UID, *fakeMessage](),
	}
}

// createEmptyFolderData (re)creates an empty mailbox. The INBOX is one mailbox
// however it's spelt, so any other spelling already stored gives way to it and
// the clients sitting in it follow it to the new spelling.
func (s *fakeIMAPStore) createEmptyFolderData(folderName string) {
	folder := newFakeFolderData(folderName)
	if existing, exists := s.getFolder(folderName); exists && existing.name != folderName {
		s.folders.Delete(existing.name)
		existing.mu.Lock()
		folder.subs = existing.subs
		existing.subs = nil
		existing.mu.Unlock()
		for c := range folder.subs {
			c.mu.Lock()
			c.currentFolder = folderName
			c.mu.Unlock()
		}
	}
	s.folders.Set(folderName, folder)
}

// createAllFoldersFromThreads uses the realistic fake email threads to populate all folders
// Each email in a thread is distributed across different folders to simulate conversation flow
func (s *fakeIMAPStore) createAllFoldersFromThreads() {
	// Create the standard folders plus any extras requested via the env var
	extraFolders := fakeExtraFolders()
	folderData := make(map[string]*fakeFolderData)

	for _, folderName := range slices.Concat(standardFakeFolders, extraFolders) {
		folderData[folderName] = newFakeFolderData(folderName)
	}

	patterns := threadFolderPatterns(extraFolders)

	// Messages are collected first and given UIDs afterwards, oldest first, so
	// a higher UID always means a newer message, as on a real server. Clients
	// page a mailbox from the highest UID down: numbering in thread order
	// (newest thread first) made the first page the oldest mail, and the
	// newest arrived last, popping in above what was already on screen.
	type pendingMessage struct {
		folder *fakeFolderData
		msg    *fakeMessage
	}
	var pending []pendingMessage

	// Process each thread
	for threadIdx, thread := range s.fakeThreads {
		folderPattern := patterns[threadIdx%len(patterns)]

		// A single email in the drafts pattern is just an unsent draft
		if len(thread) == 1 && slices.Contains(folderPattern, "drafts") {
			folderPattern = []string{"drafts"}
		}

		// Track message IDs for InReplyTo references
		var threadMessageIDs []string
		correspondent := makeIMAPAddress()

		// Generate messages from thread
		for emailIdx, email := range thread {
			// No angle brackets: a real client's envelope parse strips them,
			// keeping only the bare msgid
			messageID := fmt.Sprintf("thread%d.email%d@kanmail", threadIdx, emailIdx)
			threadMessageIDs = append(threadMessageIDs, messageID)

			targetFolder := folderPattern[emailIdx%len(folderPattern)]
			if _, seeded := folderData[email.Folder]; seeded {
				targetFolder = email.Folder
			}
			folder := folderData[targetFolder]

			if email.From != "" {
				correspondent = parseFakeAddress(email.From)
			}

			var from, to []imap.Address

			if targetFolder == "sent" || targetFolder == "drafts" {
				// For sent items and drafts, we are the sender
				from = []imap.Address{s.localAddress}
				to = []imap.Address{correspondent}
			} else {
				from = []imap.Address{correspondent}
				to = []imap.Address{s.localAddress}
			}

			// Calculate message date (spread over last 30 days, with thread emails closer together)
			baseDaysAgo := (threadIdx * 3) + len(thread)
			emailDaysAgo := baseDaysAgo - emailIdx
			msgDate := time.Now().AddDate(0, 0, -emailDaysAgo)
			if ago, err := time.ParseDuration(email.Ago); err == nil {
				msgDate = time.Now().Add(-ago)
				emailDaysAgo = int(ago.Hours() / 24)
			}

			// Create envelope with InReplyTo for reply messages
			var cc []imap.Address
			for _, value := range email.Cc {
				cc = append(cc, parseFakeAddress(value))
			}

			envelope := &imap.Envelope{
				Subject:   email.Subject,
				MessageID: messageID,
				From:      from,
				To:        to,
				Cc:        cc,
				Date:      msgDate,
			}

			// Set InReplyTo for replies (any email after the first in a thread)
			if emailIdx > 0 {
				envelope.InReplyTo = []string{threadMessageIDs[emailIdx-1]} // Reply to previous message
			}

			msg := &fakeMessage{
				flags:       []imap.Flag{},
				size:        uint32(len(email.Content) + len(email.Subject) + 500),
				date:        msgDate,
				envelope:    envelope,
				content:     email.Content,
				unsubscribe: email.Unsubscribe,
				attachments: email.Attachments,
				structure:   email.Structure,
				references:  slices.Clone(threadMessageIDs[:emailIdx]),
			}

			// Set flags based on folder and message characteristics
			switch targetFolder {
			case "drafts":
				msg.flags = append(msg.flags, imap.FlagDraft)
			case "sent":
				msg.flags = append(msg.flags, imap.FlagSeen) // Sent items are always seen
			default:
				// Mark some messages as read (older ones more likely)
				if email.Unread != nil {
					if !*email.Unread {
						msg.flags = append(msg.flags, imap.FlagSeen)
					}
				} else if emailDaysAgo > 7 || rand.Intn(3) == 0 {
					msg.flags = append(msg.flags, imap.FlagSeen)
				}

				// Mark some recent messages as recent
				if emailDaysAgo < 2 && folder.recent < 3 {
					msg.flags = append(msg.flags, "\\Recent")
					folder.recent++
				}

				// Mark some messages as answered (if they're part of a thread with replies)
				if len(thread) > emailIdx+1 {
					msg.flags = append(msg.flags, imap.FlagAnswered)
				}
			}

			pending = append(pending, pendingMessage{folder: folder, msg: msg})
		}
	}

	slices.SortStableFunc(pending, func(a, b pendingMessage) int {
		return a.msg.date.Compare(b.msg.date)
	})

	var uidCounter imap.UID = 1
	for _, p := range pending {
		p.msg.uid = uidCounter
		p.folder.messages.Set(uidCounter, p.msg)
		p.folder.exists++
		uidCounter++
	}

	// Update uidNext for all folders and store them
	for _, folder := range folderData {
		folder.uidNext = uidCounter
		s.folders.Set(folder.name, folder)
	}
}

// moveOrCopyMessages clones messages matching uidSet from src into dest under
// fresh UIDs, removing them from src when remove is set. Folders are locked one
// at a time to avoid lock ordering issues.
func (s *fakeIMAPStore) moveOrCopyMessages(src, dest *fakeFolderData, uidSet imap.UIDSet, remove bool) (srcUIDs, destUIDs imap.UIDSet) {
	src.mu.Lock()
	var matched []imap.UID
	for uid := range src.messages.CopyData() {
		if uidSet.Contains(uid) {
			matched = append(matched, uid)
		}
	}
	slices.Sort(matched)

	messages := make([]*fakeMessage, 0, len(matched))
	for _, uid := range matched {
		msg, _ := src.messages.Get(uid)
		messages = append(messages, msg)
		if remove {
			src.messages.Delete(uid)
			src.exists--
		}
	}
	src.mu.Unlock()

	dest.mu.Lock()
	for i, msg := range messages {
		newUID := dest.uidNext
		dest.uidNext++
		dest.messages.Set(newUID, cloneFakeMessage(msg, newUID))
		dest.exists++
		srcUIDs.AddNum(matched[i])
		destUIDs.AddNum(newUID)
	}
	dest.mu.Unlock()

	if len(matched) > 0 {
		if remove {
			src.notify()
		}
		dest.notify()
	}

	return srcUIDs, destUIDs
}

func makeIMAPAddress() imap.Address {
	name := gofakeit.Name()
	nameParts := strings.SplitN(name, " ", 2)
	username := strings.ToLower(nameParts[0]) + strings.ToLower(nameParts[1])
	domain := companyDomains[rand.Intn(len(companyDomains))]
	return imap.Address{
		Name:    name,
		Mailbox: username,
		Host:    domain,
	}
}
