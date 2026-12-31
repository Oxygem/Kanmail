// Command mailserver is the fake IMAP server for the release smoke test: an
// in-memory mailbox of fixed emails, served over TLS from a throwaway CA.
//
// It writes the CA certificate to -ca, which the caller has to trust, prints the
// port it is listening on and serves until killed.
package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"flag"
	"fmt"
	"log"
	"math/big"
	"net"
	"os"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

// Must match ACCOUNT_* and COLUMNS in smoke.py
const (
	username = "smoke@example.com"
	password = "smoke"
)

var mailboxes = []struct {
	name       string
	specialUse imap.MailboxAttr
	emails     int
}{
	{name: "INBOX", emails: 6},
	{name: "Todo", emails: 4},
	{name: "Done", emails: 5},
	{name: "Sent", specialUse: imap.MailboxAttrSent},
	{name: "Drafts", specialUse: imap.MailboxAttrDrafts},
	{name: "Archive", specialUse: imap.MailboxAttrArchive},
	{name: "Trash", specialUse: imap.MailboxAttrTrash},
	{name: "Junk", specialUse: imap.MailboxAttrJunk},
	{name: "Flagged", specialUse: imap.MailboxAttrFlagged},
	{name: "Important", specialUse: imap.MailboxAttrImportant},
}

var senders = []string{"Ada Lovelace", "Grace Hopper", "Alan Turing", "Katherine Johnson"}

func newUser() (*imapmemserver.User, error) {
	user := imapmemserver.NewUser(username, password)
	for _, mailbox := range mailboxes {
		options := &imap.CreateOptions{}
		if mailbox.specialUse != "" {
			options.SpecialUse = []imap.MailboxAttr{mailbox.specialUse}
		}
		if err := user.Create(mailbox.name, options); err != nil {
			return nil, err
		}
		if err := user.Subscribe(mailbox.name); err != nil {
			return nil, err
		}

		for i := range mailbox.emails {
			date := time.Now().Add(-time.Duration(i+1) * time.Hour)
			message := fmt.Sprintf(
				"From: %s <sender%d@example.com>\r\nTo: %s\r\nSubject: %s test email %d\r\n"+
					"Date: %s\r\nMessage-ID: <%s-%d@example.com>\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n"+
					"This is test email %d in %s.\r\n",
				senders[i%len(senders)], i%len(senders), username, mailbox.name, i+1,
				date.Format(time.RFC1123Z), mailbox.name, i, i+1, mailbox.name,
			)
			if _, err := user.Append(mailbox.name, bytes.NewReader([]byte(message)), &imap.AppendOptions{Time: date}); err != nil {
				return nil, err
			}
		}
	}
	return user, nil
}

// newCertificate returns a server certificate for localhost and the PEM of the
// CA that signed it
func newCertificate() (tls.Certificate, []byte, error) {
	notBefore := time.Now().Add(-time.Hour)
	notAfter := notBefore.Add(48 * time.Hour)

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	ca := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "Kanmail smoke test CA"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	server := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano() + 1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, server, ca, &key.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}

	return tls.Certificate{Certificate: [][]byte{serverDER}, PrivateKey: key},
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		nil
}

func main() {
	caPath := flag.String("ca", "ca.pem", "where to write the CA certificate")
	flag.Parse()

	certificate, caPEM, err := newCertificate()
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(*caPath, caPEM, 0o644); err != nil {
		log.Fatal(err)
	}

	user, err := newUser()
	if err != nil {
		log.Fatal(err)
	}
	memory := imapmemserver.New()
	memory.AddUser(user)

	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return memory.NewSession(), nil, nil
		},
		Caps: imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapIMAP4rev2: {}},
	})

	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(listener.Addr().(*net.TCPAddr).Port)
	log.Fatal(server.Serve(listener))
}
