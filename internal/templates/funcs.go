package templates

import (
	"slices"
	"strings"
	"text/template"
	"unicode"

	"github.com/Masterminds/sprig/v3"
)

// Funcs are the functions every template may call: Sprig's hermetic set,
// plus goinitialisms. It is the one function map: the server, every
// `feanor templates` command and templatise use it, so a template that
// validates is one the server can render. Each call returns a fresh map.
//
// Everything here must stay hermetic (no clock, randomness, environment or
// I/O), or rendering stops being deterministic and previews stop pinning
// what create_project makes.
func Funcs() template.FuncMap {
	fm := sprig.HermeticTxtFuncMap()
	fm["goinitialisms"] = GoInitialisms
	return fm
}

// goInitialisms are the words Go names spell in capitals, from the Go
// style guide's list (as staticcheck's ST1003 checks it).
var goInitialisms = []string{
	"ACL", "API", "ASCII", "CPU", "CSS", "DNS", "EOF", "GUID", "HTML", "HTTP", "HTTPS", "ID",
	"IP", "JSON", "QPS", "RAM", "RPC", "SLA", "SMTP", "SQL", "SSH", "TCP", "TLS", "TTL",
	"UDP", "UI", "GID", "UID", "UUID", "URI", "URL", "UTF8", "VM", "XML", "XMPP", "XSRF", "XSS",
}

// GoInitialisms spells s as an exported Go name: words joined in
// CamelCase, with initialisms in capitals (billing-api becomes BillingAPI,
// user_id UserID). Words are separated by anything but letters and digits.
func GoInitialisms(s string) string {
	var b strings.Builder
	for _, w := range strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if up := strings.ToUpper(w); slices.Contains(goInitialisms, up) {
			b.WriteString(up)
			continue
		}
		r := []rune(w)
		b.WriteString(strings.ToUpper(string(r[0])) + string(r[1:]))
	}
	return b.String()
}
