package templatise

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blakepettersson/feanor/internal/templates"
)

// Each form's action renders, through the real engine, to what Apply says.
func TestFormsRender(t *testing.T) {
	for _, v := range []string{"billing-api", "payments", "user_id"} {
		for _, f := range Forms {
			got := renderString(t, f.Action("name"), map[string]any{"name": v})
			assert.Equal(t, f.Apply(v), got, "%s of %q: what the action renders", f, v)
		}
	}
	want := map[Form]string{FormPlain: "billing-api", FormSnake: "billing_api", FormCamel: "BillingApi", FormLowerCamel: "billingApi", FormUpperSnake: "BILLING_API", FormGo: "BillingAPI"}
	for f, w := range want {
		assert.Equal(t, w, f.Apply("billing-api"), "%s", f)
	}
}

func TestParseFormAndSpelling(t *testing.T) {
	f, err := ParseForm("go-initialisms")
	require.NoError(t, err)
	assert.Equal(t, FormGo, f)
	_, err = ParseForm("kebab")
	require.ErrorContains(t, err, "lower-camel", "unknown form")
	got, err := ParseSpelling("Billing=API=name:camel")
	require.NoError(t, err)
	assert.Equal(t, Replacement{Value: "Billing=API", Input: "name", Type: templates.TypeString, Form: FormCamel}, got)
	for _, bad := range []string{"BillingAPI=name", "=name:camel", "BillingAPI=:camel", "BillingAPI=name:kebab"} {
		_, err := ParseSpelling(bad)
		assert.Error(t, err, "ParseSpelling(%q) accepted", bad)
	}
}

func TestAutoForms(t *testing.T) {
	// Several words: every form but go-initialisms.
	assert.Equal(t, []Form{FormPlain, FormSnake, FormCamel, FormLowerCamel, FormUpperSnake}, autoForms("billing-api"), "billing-api")
	// Already snake_case is still two words.
	got := autoForms("my_svc")
	assert.Contains(t, got, FormCamel, "my_svc")
	assert.Contains(t, got, FormUpperSnake, "my_svc")
	// One word: Payments and PAYMENTS wait for --spelling, and so does
	// payments when the value is Payments.
	for _, v := range []string{"payments", "Payments"} {
		assert.Equal(t, []Form{FormPlain}, autoForms(v), v)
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
	require.NoError(t, err)
	assert.Equal(t, []string{"BILLING_API:upper-snake", "BillingAPI:go-initialisms", "BillingApi:camel", "billing-api:plain", "billingApi:lower-camel", "billing_api:snake"}, spellingsOf(rs, "name"), "name")
	assert.Equal(t, []string{"PAYMENTS:upper-snake", "payments:plain"}, spellingsOf(rs, "owner"), "owner")
	assert.Equal(t, []string{"8081:plain"}, spellingsOf(rs, "port"), "port")
	for i := 1; i < len(rs.reps); i++ {
		assert.LessOrEqual(t, len(rs.reps[i].Value), len(rs.reps[i-1].Value), "not longest first: %v", rs.reps)
	}

	// An automatic spelling that clashes with one the author gave is left
	// out, with a warning: name's snake spelling is billing_api, which is
	// team's value (and team's own automatic spellings are name's).
	rs, err = checkReplacements([]Replacement{
		{Value: "billing-api", Input: "name", Type: templates.TypeString},
		{Value: "billing_api", Input: "team", Type: templates.TypeString},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"BILLING_API:upper-snake", "BillingApi:camel", "billing-api:plain", "billingApi:lower-camel"}, spellingsOf(rs, "name"), "name")
	assert.Equal(t, []string{"billing_api:plain"}, spellingsOf(rs, "team"), "team")
	// One warning per pair of inputs, naming every spelling left out.
	want := []string{
		`spellings of name left as they are, being spellings of team too: "billing_api"`,
		`spellings of team left as they are, being spellings of name too: "BillingApi", "billingApi", "BILLING_API"`,
	}
	assert.Equal(t, want, rs.warnings)
	// A capitalised one-word value leaves its lower-case spelling alone.
	rs, err = checkReplacements([]Replacement{
		{Value: "billing-api", Input: "name", Type: templates.TypeString},
		{Value: "Payments", Input: "owner", Type: templates.TypeString},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"Payments:plain"}, spellingsOf(rs, "owner"), "owner")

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
		_, err := checkReplacements(tc.reps, tc.spellings)
		assert.ErrorContains(t, err, tc.want, "%+v", tc.spellings)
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
	require.NoError(t, err)
	rep, err := CheckPlan(plan, src, nil, nil)
	require.NoError(t, err)
	assert.True(t, rep.RoundTrip.OK(), "round trip: %+v", rep.RoundTrip)
	assert.Equal(t, []Leak{{Path: "main.go", Input: "name", Value: "BillingAPI", Form: FormGo, Line: 3}}, rep.LeakCheck.Leaks)
	assert.True(t, slices.ContainsFunc(plan.Hits, func(h Hit) bool { return h.Value == "BILLING_API" && h.Form == FormUpperSnake && h.Count == 2 }), "hits = %+v", plan.Hits)

	opts.Spellings = []Replacement{{Value: "BillingAPI", Input: "name", Form: FormGo}, {Value: "BillingNope", Input: "name", Form: FormPlain}}
	_, err = PlanInit(src, opts)
	require.Error(t, err, "a --spelling its form doesn't make was accepted")
	opts.Spellings = opts.Spellings[:1]
	plan, err = PlanInit(src, opts)
	require.NoError(t, err)
	rep, err = CheckPlan(plan, src, nil, nil)
	require.NoError(t, err, "with --spelling")
	assert.True(t, rep.OK(), "with --spelling: %+v", rep)
}

func TestSuggest(t *testing.T) {
	s, err := Suggest([]byte(`{"template":"go-service","version":"0.3.0","inputs":{"app":"web","owner":"payments","name":"ledger","port":8081,"ratio":0.5,"with_docker":true,"description":""}}`))
	require.NoError(t, err)
	assert.Equal(t, "go-service@0.3.0", s.Template)
	assert.Equal(t, []string{"ledger=name", "web=app", "payments=owner", "8081=port:int"}, s.Replace)
	assert.Equal(t, []string{"with_docker:bool=true"}, s.Input)
	assert.Equal(t, []string{"description", "ratio"}, s.ByHand)
	// An int sharing a string input's value is added by hand too.
	s, err = Suggest([]byte(`{"template":"t","version":"1","inputs":{"name":"8081","port":8081}}`))
	require.NoError(t, err, "shared int value")
	assert.Equal(t, []string{"8081=name"}, s.Replace, "shared int value")
	assert.Empty(t, s.Input, "shared int value")
	assert.Equal(t, []string{"port"}, s.ByHand, "shared int value")
	s, err = Suggest(nil)
	require.NoError(t, err, "no answers")
	assert.Empty(t, s.Template, "no answers")
	_, err = Suggest([]byte("{"))
	require.Error(t, err, "bad JSON was accepted")
	_, err = Suggest([]byte(`{"inputs":{"name":"ledger"}}`))
	require.Error(t, err, "answers naming no template were accepted")
	// Neither flag takes a value given twice, so the second input sharing
	// it is added by hand.
	s, err = Suggest([]byte(`{"template":"t","version":"1.0.0","inputs":{"name":"ledger","app":"ledger","owner":"books"}}`))
	require.NoError(t, err, "shared value")
	assert.Equal(t, []string{"ledger=name", "books=owner"}, s.Replace, "shared value")
	assert.Empty(t, s.Input, "shared value")
	assert.Equal(t, []string{"app"}, s.ByHand, "shared value")
}

// The made-up sample's camel and go-initialisms spellings differ, so a path
// rendered with either maps back to the source spelling of the same form.
func TestBackMapperGoInitialisms(t *testing.T) {
	m := &templates.Manifest{Inputs: []templates.Input{{Name: "name", Type: templates.TypeString}}}
	s, err := Samples(m, map[string]any{"name": "billing-api"}, nil, nil)
	require.NoError(t, err)
	back := backMapper(s.Values)
	sample := s.Values[0].Sample
	for f, want := range map[Form]string{FormCamel: "cmd/BillingApi/x.go", FormGo: "cmd/BillingAPI/x.go"} {
		assert.Equal(t, want, back.Replace("cmd/"+f.Apply(sample)+"/x.go"), "%s", f)
	}
}
