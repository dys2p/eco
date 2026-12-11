// Package email implements email submission.
package email

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"net/mail"
	"net/textproto"
	"strings"
	"time"

	"github.com/dys2p/eco/id"
)

var ErrInvalidAddress = errors.New("invalid address")

type Emailer interface {
	Send(em Email) error
}

// AddressValid returns true if addr is a well-formed email address, and if it exactly one email address and not a list.
// Use AddressValid to check the email address in your application.
func AddressValid(addr string) bool {
	_, err := mail.ParseAddress(addr)
	return err == nil
}

func getDomain(address string) (string, error) {
	addr, err := mail.ParseAddress(address)
	if err != nil {
		return "", err
	}
	if at := strings.LastIndex(addr.Address, "@"); at >= 0 {
		return addr.Address[at+1:], nil
	} else {
		return "", fmt.Errorf("addr contains no @: %s", addr)
	}
}

// newMessageId creates a new RFC5322 compliant Message-Id with the given domain as "id-right".
func newMessageId(domain string) string {
	idLeft := id.New(16, id.AlphanumCaseSensitiveDigits) // RFC5322 "atext"
	// RFC 5322: The message identifier (msg-id) syntax is a limited version of the addr-spec construct enclosed in the angle bracket characters, "<" and ">".
	// mail.Address.String() encloses the result in angle brackets.
	return (&mail.Address{Address: idLeft + "@" + domain}).String()
}

type Email struct {
	To          string
	Cc          string
	Subject     string
	Body        []byte
	Attachments []File
}

func (em Email) bytes(from string) (*bytes.Buffer, error) {
	fromDomain, err := getDomain(from)
	if err != nil {
		return nil, err
	}

	if !AddressValid(em.To) {
		return nil, ErrInvalidAddress
	}
	if em.Cc != "" && !AddressValid(em.Cc) {
		return nil, ErrInvalidAddress
	}

	var msg = &bytes.Buffer{}
	msg.WriteString("MIME-Version: 1.0" + "\r\n")
	msg.WriteString("Date: " + time.Now().Format("2 Jan 2006 15:04:05 -0700") + "\r\n")
	msg.WriteString("Message-ID: " + newMessageId(fromDomain) + "\r\n") //
	msg.WriteString("From: " + mime.QEncoding.Encode("utf-8", from) + "\r\n")
	msg.WriteString("Subject: " + mime.QEncoding.Encode("utf-8", em.Subject) + "\r\n")
	msg.WriteString("To: " + mime.QEncoding.Encode("utf-8", em.To) + "\r\n")
	if em.Cc != "" {
		msg.WriteString("Cc: " + mime.QEncoding.Encode("utf-8", em.Cc) + "\r\n")
	}

	if len(em.Attachments) == 0 {
		msg.WriteString("Content-Type: text/plain; charset=utf-8" + "\r\n")
		msg.WriteString("\r\n")
		msg.Write(em.Body)
	} else {
		var multipartWriter = multipart.NewWriter(msg)
		msg.WriteString("Content-Type: " + mime.FormatMediaType("multipart/mixed", map[string]string{"boundary": multipartWriter.Boundary()}) + "\r\n")
		msg.WriteString("\r\n")

		part, err := multipartWriter.CreatePart(textproto.MIMEHeader{"Content-Type": []string{"text/plain; charset=utf-8"}})
		if err != nil {
			return nil, err
		}
		part.Write(em.Body)

		for _, attachment := range em.Attachments {
			var ctype = mime.TypeByExtension(attachment.Name)
			if ctype == "" {
				ctype = "application/octet-stream"
			}
			part, err := multipartWriter.CreatePart(textproto.MIMEHeader{
				"Content-Type":              []string{ctype},
				"Content-Disposition":       []string{mime.FormatMediaType("attachment", map[string]string{"filename": attachment.Name})}, // "Media types are the values in Content-Type and Content-Disposition headers"
				"Content-Transfer-Encoding": []string{"base64"},
			})
			if err != nil {
				return nil, err
			}
			enc := base64.NewEncoder(base64.StdEncoding, part)
			enc.Write(attachment.Content)
			enc.Close()
		}
		multipartWriter.Close()
	}
	return msg, nil
}

type File struct {
	Name    string
	Content []byte
}
