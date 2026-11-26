package templatise

import (
	"slices"
	"strings"
	"testing"

	"github.com/blakepettersson/feanor/internal/templates"
)

// Each form's action renders, through the real engine, to what Apply says.
func TestFormsRender(t *testing.T) {
	for _, v := range []string{"billing-api", "payments", "user_id"} {
		for _, f := range Forms {
			if got := renderString(t, f.Action("name"), map[string]any{"name": v}); got != f.Apply(v) {
				t.Errorf("%s of %q: action renders %q, Apply says %q", f, v, got, f.Apply(v))
			}
		}
	}
	want := map[Form]string{FormPlain: "billing-api", FormSnake: "billing_api", FormCamel: "BillingApi", FormLowerCamel: "billingApi", FormUpperSnake: "BILLING_API", FormGo: "BillingAPI"}
	for f, w := range want {
		if got := f.Apply("billing-api"); got != w {
			t.Errorf("%s: %q, want %q", f, got, w)
		}
	}
}

func TestParseFormAndSpelling(t *testing.T) {
	if f, err := ParseForm("go-initialisms"); err != nil || f != FormGo {
		t.Errorf("ParseForm = %v, %v", f, err)
	}
	if _, err := ParseForm("kebab"); err == nil || !strings.Contains(err.Error(), "lower-camel") {
		t.Errorf("unknown form: %v", err)
	}
	got, err := ParseSpelling("Billing=API=name:camel")
	if want := (Replacement{Value: "Billing=API", Input: "name", Type: templates.TypeString, Form: FormCamel}); err != nil || got != want {
		t.Errorf("ParseSpelling = %+v, %v", got, err)
	}
	for _, bad := range []string{"BillingAPI=name", "=name:camel", "BillingAPI=:camel", "BillingAPI=name:kebab"} {
		if _, err := ParseSpelling(bad); err == nil {
			t.Errorf("ParseSpelling(%q) accepted", bad)
		}
	}
}

func TestAutoForms(t *testing.T) {
	// Several words: every form but go-initialisms.
	if got := autoForms("billing-api"); !slices.Equal(got, []Form{FormPlain, FormSnake, FormCamel, FormLowerCamel, FormUpperSnake}) {
		t.Errorf("billing-api: %v", got)
	}
	// Already snake_case is still two words.
	if got := autoForms("my_svc"); !slices.Contains(got, FormCamel) || !slices.Contains(got, FormUpperSnake) {
		t.Errorf("my_svc: %v", got)
	}
	// One word: Payments and PAYMENTS wait for --spelling, and so does
	// payments when the value is Payments.
	for _, v := range []string{"payments", "Payments"} {
		if got := autoForms(v); !slices.Equal(got, []Form{FormPlain}) {
			t.Errorf("%s: %v", v, got)
		}
	}
}

func spellingsOf(rs replacing, input string) []string {
	var out []string
	for _, r := range rs.reps {
		if r.Input == input {
			out = append(out, r.Value+":"+string(r.Form))
		}
	}
	slices.Sort(out)
	return out
}

func TestCheckReplacementsSpellings(t *testing.T) {
	reps := []Replacement{
		{Value: "billing-api", Input: "name", Type: templates.TypeString},
		{Value: "payments", Input: "owner", Type: templates.TypeString},
		{Value: "8081", Input: "port", Type: templates.TypeInt},
	}
	rs, err := checkReplacements(reps, []Replacement{
		{Value: "BillingAPI", Input: "name", Form: FormGo},
		{Value: "PAYMENTS", Input: "owner", Form: FormUpperSnake},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := spellingsOf(rs, "name"), []string{"BILLING_API:upper-snake", "BillingAPI:go-initialisms", "BillingApi:camel", "billing-api:plain", "billingApi:lower-camel", "billing_api:snake"}; !slices.Equal(got, want) {
		t.Errorf("name: %v, want %v", got, want)
	}
	if got, want := spellingsOf(rs, "owner"), []string{"PAYMENTS:upper-snake", "payments:plain"}; !slices.Equal(got, want) {
		t.Errorf("owner: %v, want %v", got, want)
	}
	if got := spellingsOf(rs, "port"); !slices.Equal(got, []string{"8081:plain"}) {
		t.Errorf("port: %v", got)
	}
	for i := 1; i < len(rs.reps); i++ {
		if len(rs.reps[i].Value) > len(rs.reps[i-1].Value) {
			t.Errorf("not longest first: %v", rs.reps)
		}
	}

	// An automatic spelling that clashes with one the author gave is left
	// out, with a warning: name's snake spelling is billing_api, which is
	// team's value (and team's own automatic spellings are name's).
	rs, err = checkReplacements([]Replacement{
		{Value: "billing-api", Input: "name", Type: templates.TypeString},
		{Value: "billing_api", Input: "team", Type: templates.TypeString},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := spellingsOf(rs, "name"), []string{"BILLING_API:upper-snake", "BillingApi:camel", "billing-api:plain", "billingApi:lower-camel"}; !slices.Equal(got, want) {
		t.Errorf("name: %v, want %v", got, want)
	}
	if got := spellingsOf(rs, "team"); !slices.Equal(got, []string{"billing_api:plain"}) {
		t.Errorf("team: %v", got)
	}
	// One warning per pair of inputs, naming every spelling left out.
	want := []string{
		`spellings of name left as they are, being spellings of team too: "billing_api"`,
		`spellings of team left as they are, being spellings of name too: "BillingApi", "billingApi", "BILLING_API"`,
	}
	if !slices.Equal(rs.warnings, want) {
		t.Errorf("warnings = %q, want %q", rs.warnings, want)
	}
	// A capitalised one-word value leaves its lower-case spelling alone.
	rs, err = checkReplacements([]Replacement{
		{Value: "billing-api", Input: "name", Type: templates.TypeString},
		{Value: "Payments", Input: "owner", Type: templates.TypeString},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := spellingsOf(rs, "owner"); !slices.Equal(got, []string{"Payments:plain"}) {
		t.Errorf("owner: %v", got)
	}

	for _, tc := range []struct {
		reps, spellings []Replacement
		want            string
	}{
		{reps, []Replacement{{Value: "BillingApi2", Input: "name", Form: FormCamel}}, `spells "billing-api" as "BillingApi", not "BillingApi2"`},
		{reps, []Replacement{{Value: "Region", Input: "region", Form: FormCamel}}, "no --replace declares region"},
		{reps, []Replacement{{Value: "8081", Input: "port", Form: FormPlain}}, "an int, which has one spelling"},
		// Two spellings the author gave can't share a value.
		{append(slices.Clone(reps), Replacement{Value: "billing_api", Input: "team", Type: templates.TypeString}), []Replacement{{Value: "billing_api", Input: "name", Form: FormSnake}}, `--spelling billing_api=name:snake: "billing_api" is also a spelling of team (plain)`},
		{append(slices.Clone(reps), Replacement{Value: "billing", Input: "name"}), nil, "take --spelling"},
	} {
		if _, err := checkReplacements(tc.reps, tc.spellings); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v, want %q", tc.spellings, err, tc.want)
		}
	}
}

// A source spelling its name every way round-trips and leaks nothing once
// each spelling is templated; a spelling left out is a leak that names
// the --spelling to add.
func TestPlanInitSpellings(t *testing.T) {
	src := source(map[string]string{
		"main.go": "package billing_api\n\ntype BillingAPI struct{}\n\nconst BILLING_API_URL = \"${BILLING_API_URL}\"\nvar billingApi = \"billing-api\" // BillingApi\n",
	})
	opts := InitOptions{Name: "svc", Replacements: []Replacement{{Value: "billing-api", Input: "name", Type: templates.TypeString}}}
	plan, err := PlanInit(src, opts)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := CheckPlan(plan, src, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.RoundTrip.OK() {
		t.Errorf("round trip: %+v", rep.RoundTrip)
	}
	if want := []Leak{{Path: "main.go", Input: "name", Value: "BillingAPI", Form: FormGo, Line: 3}}; !slices.Equal(rep.LeakCheck.Leaks, want) {
		t.Errorf("leaks = %+v, want %+v", rep.LeakCheck.Leaks, want)
	}
	if !slices.ContainsFunc(plan.Hits, func(h Hit) bool { return h.Value == "BILLING_API" && h.Form == FormUpperSnake && h.Count == 2 }) {
		t.Errorf("hits = %+v", plan.Hits)
	}

	opts.Spellings = []Replacement{{Value: "BillingAPI", Input: "name", Form: FormGo}, {Value: "BillingNope", Input: "name", Form: FormPlain}}
	if _, err := PlanInit(src, opts); err == nil {
		t.Error("a --spelling its form doesn't make was accepted")
	}
	opts.Spellings = opts.Spellings[:1]
	plan, err = PlanInit(src, opts)
	if err != nil {
		t.Fatal(err)
	}
	if rep, err := CheckPlan(plan, src, nil, nil); err != nil || !rep.OK() {
		t.Errorf("with --spelling: %+v, %v", rep, err)
	}
}

func TestSuggest(t *testing.T) {
	s, err := Suggest([]byte(`{"template":"go-service","version":"0.3.0","inputs":{"app":"web","owner":"payments","name":"ledger","port":8081,"ratio":0.5,"with_docker":true,"description":""}}`))
	if err != nil {
		t.Fatal(err)
	}
	if s.Template != "go-service@0.3.0" || !slices.Equal(s.Replace, []string{"ledger=name", "web=app", "payments=owner", "8081=port:int"}) || !slices.Equal(s.Input, []string{"with_docker:bool=true"}) || !slices.Equal(s.ByHand, []string{"description", "ratio"}) {
		t.Errorf("suggestions = %+v", s)
	}
	// An int sharing a string input's value is added by hand too.
	s, err = Suggest([]byte(`{"template":"t","version":"1","inputs":{"name":"8081","port":8081}}`))
	if err != nil || !slices.Equal(s.Replace, []string{"8081=name"}) || len(s.Input) != 0 || !slices.Equal(s.ByHand, []string{"port"}) {
		t.Errorf("shared int value: %+v, %v", s, err)
	}
	if s, err := Suggest(nil); err != nil || s.Template != "" {
		t.Errorf("no answers: %+v, %v", s, err)
	}
	if _, err := Suggest([]byte("{")); err == nil {
		t.Error("bad JSON was accepted")
	}
	if _, err := Suggest([]byte(`{"inputs":{"name":"ledger"}}`)); err == nil {
		t.Error("answers naming no template were accepted")
	}
	// Neither flag takes a value given twice, so the second input sharing
	// it is added by hand.
	s, err = Suggest([]byte(`{"template":"t","version":"1.0.0","inputs":{"name":"ledger","app":"ledger","owner":"books"}}`))
	if err != nil || !slices.Equal(s.Replace, []string{"ledger=name", "books=owner"}) || len(s.Input) != 0 || !slices.Equal(s.ByHand, []string{"app"}) {
		t.Errorf("shared value: %+v, %v", s, err)
	}
}

// The made-up sample's camel and go-initialisms spellings differ, so a path
// rendered with either maps back to the source spelling of the same form.
func TestBackMapperGoInitialisms(t *testing.T) {
	m := &templates.Manifest{Inputs: []templates.Input{{Name: "name", Type: templates.TypeString}}}
	s, err := Samples(m, map[string]any{"name": "billing-api"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	back := backMapper(s.Values)
	sample := s.Values[0].Sample
	for f, want := range map[Form]string{FormCamel: "cmd/BillingApi/x.go", FormGo: "cmd/BillingAPI/x.go"} {
		if got := back.Replace("cmd/" + f.Apply(sample) + "/x.go"); got != want {
			t.Errorf("%s: %s, want %s", f, got, want)
		}
	}
}
