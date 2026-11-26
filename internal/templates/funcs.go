package templates

import (
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"unicode"

	"github.com/Masterminds/sprig/v3"
)

// Funcs are the functions every template may call: Sprig's hermetic set,
// less the ones that aren't (notHermetic), with the ones that build to a
// size their arguments choose bounded, plus goinitialisms. It is the one function map: the server, every
// `feanor templates` command and templatise use it, so a template that
// validates is one the server can render. Each call returns a fresh map.
//
// Everything here must stay hermetic (no clock, randomness, environment or
// I/O), or rendering stops being deterministic and previews stop pinning
// what create_project makes.
func Funcs() template.FuncMap {
	fm := sprig.HermeticTxtFuncMap()
	for _, name := range notHermetic {
		delete(fm, name)
	}
	bound(fm)
	fm["goinitialisms"] = GoInitialisms
	return fm
}

// notHermetic are functions Sprig's hermetic set keeps that aren't: they
// read the clock or the local time zone, draw random numbers (salts, keys,
// serials, IVs, shuffles), or follow the host's path separator. Dates go
// with them, since every way to get a time is one of these.
var notHermetic = []string{
	"ago", "toDate", "mustToDate", "durationRound", "unixEpoch", "mustDateModify", "must_date_modify",
	"randInt", "shuffle", "bcrypt", "htpasswd", "encryptAES",
	"genPrivateKey", "genCA", "genCAWithKey", "genSelfSignedCert", "genSelfSignedCertWithKey", "genSignedCert", "genSignedCertWithKey",
	"osBase", "osClean", "osDir", "osExt", "osIsAbs",
}

// Bounds on what one function call may build, which a count (an input,
// or a template's constant) otherwise sets without limit: far past what a
// project's files need, well short of exhausting a replica's memory.
const (
	maxFuncString = 1 << 20
	maxFuncList   = 100_000
)

// bound replaces the functions that build a string or list of a size their
// arguments choose with ones that refuse past maxFuncString or maxFuncList,
// so inputs, however chosen, can't make one call build without end.
func bound(fm template.FuncMap) {
	repeat := fm["repeat"].(func(int, string) string)
	fm["repeat"] = func(count int, s string) (string, error) {
		if count > 0 && float64(count)*float64(len(s)) > maxFuncString {
			return "", fmt.Errorf("repeat: %d copies of %d bytes is over %d bytes", count, len(s), maxFuncString)
		}
		return repeat(count, s), nil
	}
	for _, name := range []string{"indent", "nindent"} {
		indent := fm[name].(func(int, string) string)
		fm[name] = func(spaces int, s string) (string, error) {
			lines := strings.Count(s, "\n") + 1
			if spaces > 0 && float64(spaces)*float64(lines)+float64(len(s)) > maxFuncString {
				return "", fmt.Errorf("%s: %d spaces on %d lines is over %d bytes", name, spaces, lines, maxFuncString)
			}
			return indent(spaces, s), nil
		}
	}
	// These build from two values, each bounded on its own, a result as
	// large as their product (a separator between a list's every element,
	// a replacement at every match): what they would add is worked out
	// first, from lengths and counts, before anything is built.
	join := fm["join"].(func(string, any) string)
	fm["join"] = func(sep string, v any) (string, error) {
		n := 1
		if rv := reflect.ValueOf(v); rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
			n = rv.Len()
		}
		if err := added("join", float64(max(n-1, 0))*float64(len(sep))); err != nil {
			return "", err
		}
		return join(sep, v), nil
	}
	replace := fm["replace"].(func(string, string, string) string)
	fm["replace"] = func(old, repl, src string) (string, error) {
		n := strings.Count(src, old) // for "", every rune boundary
		if err := added("replace", float64(n)*float64(len(repl)-len(old))); err != nil {
			return "", err
		}
		return replace(old, repl, src), nil
	}
	wrapWith := fm["wrapWith"].(func(int, string, string) string)
	fm["wrapWith"] = func(width int, sep, s string) (string, error) {
		// A line can be short only when the word after it fills the next
		// one, so every two lines take at least width bytes; and each
		// line takes at least one.
		lines := min(len(s)+1, 2*len(s)/max(width, 1)+2)
		if err := added("wrapWith", float64(lines)*float64(len(sep))); err != nil {
			return "", err
		}
		return wrapWith(width, sep, s), nil
	}
	for _, name := range []string{"regexReplaceAll", "mustRegexReplaceAll", "regexReplaceAllLiteral", "mustRegexReplaceAllLiteral"} {
		literal := strings.HasSuffix(name, "Literal")
		check := func(regex, s, repl string) error {
			re, err := regexp.Compile(regex)
			if err != nil {
				return err // as Sprig's do, by error or panic
			}
			// Counted without keeping every match's indices, which for a
			// pattern matching "" would be many times the size of s.
			var n, matched int
			re.ReplaceAllStringFunc(s, func(m string) string {
				n++
				matched += len(m)
				return ""
			})
			// Each match is replaced by repl, in which a template reference
			// ($1, ${name}) expands to at most that match.
			grow := float64(n)*float64(len(repl)) - float64(matched)
			if !literal {
				grow += float64(strings.Count(repl, "$")) * float64(matched)
			}
			return added(name, grow)
		}
		switch f := fm[name].(type) {
		case func(string, string, string) string:
			fm[name] = func(regex, s, repl string) (string, error) {
				if err := check(regex, s, repl); err != nil {
					return "", err
				}
				return f(regex, s, repl), nil
			}
		case func(string, string, string) (string, error):
			fm[name] = func(regex, s, repl string) (string, error) {
				if err := check(regex, s, repl); err != nil {
					return "", err
				}
				return f(regex, s, repl)
			}
		default:
			panic(fmt.Sprintf("bound: %s has an unexpected signature %T", name, f))
		}
	}
	fm["until"] = func(count int) ([]int, error) {
		step := 1
		if count < 0 {
			step = -1
		}
		return stepRange("until", 0, count, step, false)
	}
	fm["untilStep"] = func(start, stop, step int) ([]int, error) {
		return stepRange("untilStep", start, stop, step, false)
	}
	fm["seq"] = func(params ...int) (string, error) {
		var start, step, end int
		switch len(params) {
		case 1:
			start, end = 1, params[0]
		case 2:
			start, end = params[0], params[1]
		case 3:
			start, step, end = params[0], params[1], params[2]
		default:
			return "", nil
		}
		if len(params) < 3 {
			step = 1
			if end < start {
				step = -1
			}
		}
		v, err := stepRange("seq", start, end, step, true)
		if err != nil {
			return "", err
		}
		out := make([]string, len(v))
		for i, n := range v {
			out[i] = strconv.Itoa(n)
		}
		return strings.Join(out, " "), nil
	}
}

// added refuses a call that would add more than maxFuncString bytes to
// what it was given.
func added(name string, n float64) error {
	if n > maxFuncString {
		return fmt.Errorf("%s: the result would grow by %.0f bytes, over %d", name, n, maxFuncString)
	}
	return nil
}

// stepRange is Sprig's untilStep (stop excluded) and seq (end included)
// with the count worked out first, exactly: Sprig steps an int until it
// passes stop, so a range near the int limits wraps around and never ends,
// and a float estimate can't see that. A step against the direction, or a
// zero one, gives nothing, as Sprig's does.
func stepRange(name string, start, stop, step int, inclusive bool) ([]int, error) {
	if step == 0 || (stop >= start) != (step > 0) {
		return []int{}, nil
	}
	// Two's complement differences are exact in uint64, whatever the signs:
	// the wrap-around gosec warns of is what makes them exact.
	span, size := uint64(stop)-uint64(start), uint64(step) //nolint:gosec // see above
	if step < 0 {
		span, size = uint64(start)-uint64(stop), -uint64(step) //nolint:gosec // see above
	}
	n := span / size
	switch {
	case inclusive:
		n++
	case span%size != 0:
		n++
	}
	if n > maxFuncList {
		return nil, fmt.Errorf("%s: %d numbers is over %d", name, n, maxFuncList)
	}
	v := make([]int, 0, n)
	for i := start; uint64(len(v)) < n; i += step {
		v = append(v, i)
	}
	return v, nil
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
