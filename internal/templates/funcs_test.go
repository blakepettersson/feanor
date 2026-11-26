package templates

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"
	"text/template"

	"github.com/Masterminds/sprig/v3"
)

// served is every function a template may call, reviewed as hermetic (no
// clock, randomness, environment, host or I/O). A Sprig upgrade that adds
// one fails here until it is reviewed and listed, or left out.
var served = strings.Fields(`
abbrev abbrevboth add add1 add1f addf adler32sum all any append atoi b32dec b32enc b64dec b64enc
base biggest buildCustomCert camelcase cat ceil chunk clean coalesce compact concat contains
decryptAES deepCopy deepEqual default derivePassword dict dig dir div divf duration empty ext
fail first float64 floor fromJson get goinitialisms has hasKey hasPrefix hasSuffix hello indent
initial initials int int64 isAbs join kebabcase keys kindIs kindOf last list lower max maxf merge
mergeOverwrite min minf mod mul mulf mustAppend mustChunk mustCompact mustDeepCopy mustFirst
mustFromJson mustHas mustInitial mustLast mustMerge mustMergeOverwrite mustPrepend mustPush
mustRegexFind mustRegexFindAll mustRegexMatch mustRegexReplaceAll mustRegexReplaceAllLiteral
mustRegexSplit mustRest mustReverse mustSlice mustToJson mustToPrettyJson mustToRawJson mustUniq
mustWithout nindent nospace omit pick pluck plural prepend push quote regexFind regexFindAll
regexMatch regexQuoteMeta regexReplaceAll regexReplaceAllLiteral regexSplit repeat replace rest
reverse round semver semverCompare seq set sha1sum sha256sum sha512sum slice snakecase sortAlpha
split splitList splitn squote sub subf substr swapcase ternary title toDecimal toJson
toPrettyJson toRawJson toString toStrings trim trimAll trimPrefix trimSuffix trimall trunc tuple
typeIs typeIsLike typeOf uniq unset until untilStep untitle upper urlJoin urlParse values without
wrap wrapWith`)

func TestFuncsAreReviewed(t *testing.T) {
	got := slices.Sorted(maps.Keys(Funcs()))
	want := slices.Sorted(slices.Values(served))
	if !slices.Equal(got, want) {
		for _, f := range got {
			if !slices.Contains(want, f) {
				t.Errorf("%s is served but not reviewed: list it if hermetic, or add it to notHermetic", f)
			}
		}
		for _, f := range want {
			if !slices.Contains(got, f) {
				t.Errorf("%s is listed but not served", f)
			}
		}
	}
	for _, f := range notHermetic {
		if slices.Contains(got, f) {
			t.Errorf("%s isn't hermetic but is served", f)
		}
	}
}

func render(t *testing.T, src string) (string, error) {
	t.Helper()
	var b strings.Builder
	err := template.Must(template.New("t").Funcs(Funcs()).Parse(src)).Execute(&b, nil)
	return b.String(), err
}

// Functions that build to a size their arguments choose refuse past the
// bounds, and work as Sprig's do below them.
func TestFuncBounds(t *testing.T) {
	for _, tc := range []struct {
		src, want string // want "" means an error
	}{
		{`{{ repeat 3 "ab" }}`, "ababab"},
		{`{{ repeat 1048577 "x" }}`, ""},
		{`{{ repeat 9223372036854775807 "xy" }}`, ""},
		{`{{ len (until 5) }}`, "5"},
		{`{{ len (until -3) }}`, "3"},
		{`{{ until 100001 }}`, ""},
		{`{{ until -100001 }}`, ""},
		{`{{ untilStep 0 10 3 }}`, "[0 3 6 9]"},
		{`{{ untilStep -9223372036854775807 9223372036854775807 1 }}`, ""},
		{`{{ len (untilStep 0 1000000 10) }}`, "100000"},
		{`{{ seq 3 }}`, "1 2 3"},
		{`{{ seq 2 -1 }}`, "2 1 0 -1"},
		{`{{ seq 0 2 6 }}`, "0 2 4 6"},
		{`{{ seq 1000000 }}`, ""},
		{`{{ indent 2 "a\nb" }}`, "  a\n  b"},
		{`{{ nindent 1 "a" }}`, "\n a"},
		{`{{ indent 2000000 "a" }}`, ""},
		{`{{ nindent 600000 "a\nb" }}`, ""},
		{`{{ join ", " (list "a" "b" 3) }}`, "a, b, 3"},
		{`{{ join (repeat 100000 "x") (until 100000) }}`, ""},
		{`{{ replace "-" "_" "a-b-c" }}`, "a_b_c"},
		{`{{ replace "" (repeat 1048576 "y") (repeat 1048576 "x") }}`, ""},
		{`{{ replace "" "-" "ab" }}`, "-a-b-"},
		{`{{ regexReplaceAll "a(x*)b" "-ab-axxb-" "${1}W" }}`, "-W-xxW-"},
		{`{{ regexReplaceAllLiteral "a(x*)b" "-ab-axxb-" "${1}" }}`, "-${1}-${1}-"},
		{`{{ regexReplaceAll "" (repeat 100000 "x") (repeat 100 "y") }}`, ""},
		{`{{ regexReplaceAll "x+" (repeat 1000000 "x") (repeat 3 "$0") }}`, ""},
		{`{{ len (regexReplaceAll "x+" (repeat 1000000 "x") (repeat 2 "$0")) }}`, "2000000"},
		{`{{ len (regexReplaceAll "x" (repeat 600000 "x") "yy") }}`, "1200000"},
		{`{{ mustRegexReplaceAll "" (repeat 100000 "x") (repeat 100 "y") }}`, ""},
		{`{{ mustRegexReplaceAllLiteral "" (repeat 100000 "x") (repeat 100 "y") }}`, ""},
		{`{{ mustRegexReplaceAll "(" "x" "y" }}`, ""},
		{`{{ wrapWith 5 "\t" "Hello World" }}`, "Hello\tWorld"},
		{`{{ wrapWith 1 (repeat 1000 "-") (repeat 10000 "a ") }}`, ""},
		// A short line before every long word: two lines per word.
		{`{{ wrapWith 1000 (repeat 7000 "-") (repeat 100 (print "a " (repeat 1000 "b") " ")) }}`, ""},
	} {
		got, err := render(t, tc.src)
		switch {
		case tc.want == "" && err == nil:
			t.Errorf("%s: no error (%d bytes)", tc.src, len(got))
		case tc.want != "" && (err != nil || got != tc.want):
			t.Errorf("%s = %q, %v; want %q", tc.src, got, err, tc.want)
		}
	}
}

// The bounded until, untilStep and seq give exactly what Sprig's do, below
// the bound.
func TestRangesMatchSprig(t *testing.T) {
	ours, theirs := Funcs(), sprig.TxtFuncMap()
	call := func(fm template.FuncMap, src string) string {
		var b strings.Builder
		if err := template.Must(template.New("t").Funcs(fm).Parse(src)).Execute(&b, nil); err != nil {
			return "error: " + err.Error()
		}
		return b.String()
	}
	vals := []int{-7, -3, -1, 0, 1, 2, 3, 7}
	for _, a := range vals {
		for _, b := range vals {
			srcs := []string{fmt.Sprintf("{{ until %d }}", a), fmt.Sprintf("{{ seq %d }}", a), fmt.Sprintf("{{ seq %d %d }}", a, b)}
			for _, c := range vals {
				srcs = append(srcs, fmt.Sprintf("{{ untilStep %d %d %d }}", a, b, c), fmt.Sprintf("{{ seq %d %d %d }}", a, c, b))
			}
			for _, src := range srcs {
				if got, want := call(ours, src), call(theirs, src); got != want {
					t.Errorf("%s = %q, Sprig gives %q", src, got, want)
				}
			}
		}
	}
}

// Near the int limits Sprig's loops wrap around and never end; these stop
// at the bound, or count exactly.
func TestRangesNearIntLimits(t *testing.T) {
	maxInt, minInt := math.MaxInt, math.MinInt
	for _, tc := range []struct {
		src, want string // want "" means an error
	}{
		{fmt.Sprintf("{{ untilStep %d %d 100 }}", maxInt-7, maxInt), fmt.Sprintf("[%d]", maxInt-7)},
		{fmt.Sprintf("{{ untilStep 0 %d 4611686018427387904 }}", maxInt), "[0 4611686018427387904]"},
		{fmt.Sprintf("{{ len (untilStep %d %d 1) }}", maxInt-3, maxInt), "3"},
		{fmt.Sprintf("{{ untilStep %d %d 1 }}", minInt, maxInt), ""},
		{fmt.Sprintf("{{ untilStep %d %d -1 }}", maxInt, minInt), ""},
		{fmt.Sprintf("{{ seq %d 1000 %d }}", maxInt-1000, maxInt), fmt.Sprintf("%d %d", maxInt-1000, maxInt)},
		{fmt.Sprintf("{{ seq %d %d }}", maxInt-1, maxInt), fmt.Sprintf("%d %d", maxInt-1, maxInt)},
		{fmt.Sprintf("{{ seq %d -1 %d }}", minInt+1, minInt), fmt.Sprintf("%d %d", minInt+1, minInt)},
		{"{{ seq 100000 }}", "ok"},
		{"{{ seq 100001 }}", ""},
		{"{{ untilStep 0 10000000 -1 }}", "[]"},
	} {
		got, err := render(t, tc.src)
		switch {
		case tc.want == "" && err == nil:
			t.Errorf("%s: no error (%d bytes)", tc.src, len(got))
		case tc.want == "ok" && err != nil, tc.want != "" && tc.want != "ok" && (err != nil || got != tc.want):
			t.Errorf("%s = %q, %v; want %q", tc.src, got, err, tc.want)
		}
	}
}
