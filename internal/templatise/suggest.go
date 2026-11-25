package templatise

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/blakepettersson/feanor/internal/templates"
)

// Suggestions are what a source's .feanor/answers.json says about the
// inputs of the template that made it: a starting point for --replace,
// never applied on their own.
type Suggestions struct {
	// Template is the template that made the source, as name@version.
	Template string `json:"template"`
	// Replace are the string and int inputs, as --replace flags, name first.
	Replace []string `json:"replace"`
	// ByHand are the inputs --replace can't take (bools, empty values, a
	// value another input has, anything else), to add to feanor.yaml by hand.
	ByHand []string `json:"by_hand"`
}

// Suggest reads a source's answers. No answers means no suggestions.
func Suggest(answers []byte) (Suggestions, error) {
	if len(answers) == 0 {
		return Suggestions{}, nil
	}
	var a templates.Answers
	if err := json.Unmarshal(answers, &a); err != nil {
		return Suggestions{}, fmt.Errorf("%s: %w", templates.AnswersPath, err)
	}
	if a.Template == "" {
		return Suggestions{}, fmt.Errorf("%s: names no template", templates.AnswersPath)
	}
	s := Suggestions{Template: a.Template + "@" + a.Version, Replace: []string{}, ByHand: []string{}}
	keys := slices.Sorted(maps.Keys(a.Inputs))
	if i := slices.Index(keys, "name"); i > 0 {
		keys = append([]string{"name"}, slices.Delete(keys, i, i+1)...)
	}
	// --replace refuses a value given twice, so an input sharing another's
	// value is added by hand.
	values := map[string]bool{}
	for _, k := range keys {
		switch v := a.Inputs[k].(type) {
		case string:
			if v != "" && !values[v] {
				values[v] = true
				s.Replace = append(s.Replace, v+"="+k)
				continue
			}
		case float64: // JSON numbers; an int input's value is whole
			if n := strconv.FormatInt(int64(v), 10); v == float64(int64(v)) && !values[n] {
				values[n] = true
				s.Replace = append(s.Replace, n+"="+k+":int")
				continue
			}
		}
		s.ByHand = append(s.ByHand, k)
	}
	return s, nil
}
