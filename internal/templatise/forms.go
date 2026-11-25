package templatise

import (
	"fmt"
	"slices"
	"strings"

	"github.com/blakepettersson/feanor/internal/templates"
)

// Form is a way a template spells an input's value, named as --spelling
// takes it.
type Form string

const (
	FormPlain      Form = "plain"          // billing-api
	FormSnake      Form = "snake"          // billing_api
	FormCamel      Form = "camel"          // BillingApi
	FormLowerCamel Form = "lower-camel"    // billingApi
	FormUpperSnake Form = "upper-snake"    // BILLING_API
	FormGo         Form = "go-initialisms" // BillingAPI
)

// Forms are every form, plain first: the order init and the leak check
// try them in.
var Forms = []Form{FormPlain, FormSnake, FormCamel, FormLowerCamel, FormUpperSnake, FormGo}

// variant is one of the template functions a form uses.
func variant(name string) func(string) string { return funcs[name].(func(string) string) }

var (
	snake = variant("snakecase")
	camel = variant("camelcase")
	lower = variant("untitle")
	upper = variant("upper")
)

// Apply spells v in form f, as the template action renders it.
func (f Form) Apply(v string) string {
	switch f {
	case FormSnake:
		return snake(v)
	case FormCamel:
		return camel(v)
	case FormLowerCamel:
		return lower(camel(v))
	case FormUpperSnake:
		return upper(snake(v))
	case FormGo:
		return templates.GoInitialisms(v)
	}
	return v
}

// Action is the template action that writes input in form f.
func (f Form) Action(input string) string {
	expr := map[Form]string{
		FormSnake:      "snakecase .%s",
		FormCamel:      "camelcase .%s",
		FormLowerCamel: "untitle (camelcase .%s)",
		FormUpperSnake: "upper (snakecase .%s)",
		FormGo:         "goinitialisms .%s",
	}[f]
	if expr == "" {
		expr = ".%s"
	}
	return "{{ " + fmt.Sprintf(expr, input) + " }}"
}

// ParseForm reads a form's name.
func ParseForm(s string) (Form, error) {
	if f := Form(s); slices.Contains(Forms, f) {
		return f, nil
	}
	names := make([]string, len(Forms))
	for i, f := range Forms {
		names[i] = string(f)
	}
	return "", fmt.Errorf("unknown form %q (one of %s)", s, strings.Join(names, ", "))
}

// Spelling is one way a value is spelt, and the form that spells it so.
type Spelling struct {
	Text string
	Form Form
}

// Spellings are v's distinct, non-empty spellings in every form, the
// first form to give each one naming it: plain first.
func Spellings(v string) []Spelling {
	var out []Spelling
	for _, f := range Forms {
		s := f.Apply(v)
		if s != "" && !slices.ContainsFunc(out, func(o Spelling) bool { return o.Text == s }) {
			out = append(out, Spelling{Text: s, Form: f})
		}
	}
	return out
}

// Variants are v's distinct spellings, v first.
func Variants(v string) []string {
	var out []string
	for _, s := range Spellings(v) {
		out = append(out, s.Text)
	}
	return out
}

// autoForms are the forms init applies without being asked. A value of
// one word is spelt as given only: its other spellings differ from it in
// case alone (Payments, PAYMENTS, or payments for Payments), which is as
// often prose or an unrelated constant, so they wait for --spelling.
// go-initialisms always does, being Go's alone.
func autoForms(v string) []Form {
	// One word has no separator once snake_cased: billing_api is two.
	if !strings.Contains(snake(v), "_") {
		return []Form{FormPlain}
	}
	return []Form{FormPlain, FormSnake, FormCamel, FormLowerCamel, FormUpperSnake}
}
