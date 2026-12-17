package main

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

var stateLabel = map[string]string{"ok": "OK", "warning": "WARNUNG", "error": "FEHLER"}

func mailSubject(s Summary) string {
	return fmt.Sprintf("[Proxmox-Backup] %s – %d OK, %d Warnung, %d Fehler, %d nicht geschützt",
		stateLabel[s.State], s.OK, s.Warning, s.Error, s.Unprotected)
}

func buildMessage(m MailConfig, subject string, html []byte) []byte {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "From: %s\r\n", m.From)
	fmt.Fprintf(&buf, "To: %s\r\n", strings.Join(m.To, ", "))
	fmt.Fprintf(&buf, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", subject))
	fmt.Fprintf(&buf, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	buf.WriteString("MIME-Version: 1.0\r\nContent-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
	qp := quotedprintable.NewWriter(&buf)
	qp.Write(html)
	qp.Close()
	return buf.Bytes()
}

// sendMail verschickt den Bericht. security: starttls (Pflicht), try (wenn angeboten), tls (direkt, z. B. 465), none.
func sendMail(m MailConfig, subject string, html []byte) error {
	addr := net.JoinHostPort(m.Host, strconv.Itoa(m.Port))
	tlsCfg := &tls.Config{ServerName: m.Host}
	var client *smtp.Client
	if m.Security == "tls" {
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 30 * time.Second}, "tcp", addr, tlsCfg)
		if err != nil {
			return err
		}
		if client, err = smtp.NewClient(conn, m.Host); err != nil {
			return err
		}
	} else {
		conn, err := net.DialTimeout("tcp", addr, 30*time.Second)
		if err != nil {
			return err
		}
		if client, err = smtp.NewClient(conn, m.Host); err != nil {
			return err
		}
	}
	defer client.Close()
	if m.Security == "starttls" || m.Security == "try" {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(tlsCfg); err != nil {
				return err
			}
		} else if m.Security == "starttls" {
			return fmt.Errorf("%s bietet kein STARTTLS an", addr)
		}
	}
	if m.Username != "" {
		// PlainAuth verweigert unverschlüsselte Übertragung außer zu localhost.
		if err := client.Auth(smtp.PlainAuth("", m.Username, m.Password, m.Host)); err != nil {
			return err
		}
	}
	if err := client.Mail(m.From); err != nil {
		return err
	}
	for _, to := range m.To {
		if err := client.Rcpt(to); err != nil {
			return err
		}
	}
	w, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(buildMessage(m, subject, html)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return client.Quit()
}
