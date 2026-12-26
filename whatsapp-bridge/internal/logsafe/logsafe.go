// Package logsafe keeps personal data out of the bridge log, because people post
// that log in public issues.
//
// Log what happened, never what was said: counts, message kinds and message ids are
// fine; message text, captions, names and file names are not, at any level. No code can
// recognise those, so a log line must not be given them. Phone numbers and chat ids may be
// passed to a logger made by Wrap, which shortens them, also in the lines of the
// whatsmeow library.
package logsafe

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"

	waBinary "go.mau.fi/whatsmeow/binary"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// minIDDigits is the length from which a run of digits counts as a phone number or chat id.
const minIDDigits = 7

// token matches a version number such as 2.3000.1012345678 (kept, the 405 error needs it)
// or a run of letters and digits. Message ids are hexadecimal and stay whole.
var token = regexp.MustCompile(`\d{1,2}\.\d{1,4}\.\d+|[0-9A-Za-z]+`)

// Redact shortens every phone number and chat id in s to its last four digits, so
// 6500001234@s.whatsapp.net becomes …1234@s.whatsapp.net. The server part stays: it
// tells a phone id from a LID or a group.
func Redact(s string) string {
	return token.ReplaceAllStringFunc(s, func(t string) string {
		if len(t) < minIDDigits || strings.Trim(t, "0123456789") != "" {
			return t
		}
		return "…" + t[len(t)-4:]
	})
}

// Cause returns err without the file path or URL that the standard library puts in
// it: media paths hold the sender's file name, webhook URLs can hold a token.
func Cause(err error) error {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var causes []error
		for _, e := range joined.Unwrap() {
			causes = append(causes, Cause(e))
		}
		return errors.Join(causes...)
	}
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return fmt.Errorf("%s: %w", pathErr.Op, pathErr.Err)
	}
	var linkErr *os.LinkError
	if errors.As(err, &linkErr) {
		return fmt.Errorf("%s: %w", linkErr.Op, linkErr.Err)
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Errorf("%s: %w", urlErr.Op, urlErr.Err)
	}
	return err
}

// Host returns only the host and port of rawURL.
func Host(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return "(invalid URL)"
	}
	return u.Host
}

type logger struct{ out waLog.Logger }

// Wrap returns a logger that writes to out with every line passed through Redact.
func Wrap(out waLog.Logger) waLog.Logger {
	if l, ok := out.(logger); ok {
		return l
	}
	return logger{out}
}

func (l logger) Errorf(msg string, args ...any) { l.out.Errorf("%s", format(msg, args)) }
func (l logger) Warnf(msg string, args ...any)  { l.out.Warnf("%s", format(msg, args)) }
func (l logger) Infof(msg string, args ...any)  { l.out.Infof("%s", format(msg, args)) }
func (l logger) Debugf(msg string, args ...any) { l.out.Debugf("%s", format(msg, args)) }
func (l logger) Sub(module string) waLog.Logger { return logger{l.out.Sub(module)} }

type noDebug struct{ waLog.Logger }

// NoDebug returns out without its debug lines. It is for whatsmeow, whose debug lines
// hold push names as plain text, which Wrap cannot recognise.
func NoDebug(out waLog.Logger) waLog.Logger { return noDebug{out} }

func (noDebug) Debugf(string, ...any)            {}
func (l noDebug) Sub(module string) waLog.Logger { return noDebug{l.Logger.Sub(module)} }

func format(msg string, args []any) string {
	safe := make([]any, len(args))
	for i, arg := range args {
		switch node := arg.(type) {
		case waBinary.Node:
			safe[i] = nodeOutline(node)
		case *waBinary.Node:
			if node != nil {
				safe[i] = nodeOutline(*node)
			}
		default:
			safe[i] = arg
		}
	}
	return Redact(fmt.Sprintf(msg, safe...))
}

// plainAttrs are the attributes of a WhatsApp protocol node whose values describe the
// node itself. Others, such as notify (push name) or subject (group name), are left out.
var plainAttrs = map[string]bool{
	"id": true, "type": true, "code": true, "reason": true, "class": true, "xmlns": true,
	"value": true, "count": true, "t": true, "expire": true, "offline": true, "retry": true,
	"from": true, "to": true, "participant": true, "recipient": true,
}

// nodeOutline prints a protocol node as tags and plainAttrs, without its content.
func nodeOutline(node waBinary.Node) string {
	var b strings.Builder
	b.WriteString("<" + node.Tag)
	keys := make([]string, 0, len(node.Attrs))
	for key := range node.Attrs {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		// A refused connection says why in message and location
		if plainAttrs[key] || node.Tag == "failure" && (key == "message" || key == "location") {
			fmt.Fprintf(&b, ` %s="%v"`, key, node.Attrs[key])
		} else {
			b.WriteString(" " + key + `="…"`)
		}
	}
	children := node.GetChildren()
	if len(children) == 0 {
		b.WriteString("/>")
		return b.String()
	}
	b.WriteString(">")
	for _, child := range children {
		b.WriteString(nodeOutline(child))
	}
	b.WriteString("</" + node.Tag + ">")
	return b.String()
}
