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
	// Input are the bool inputs, as --input flags.
	Input []string `json:"input"`
	// ByHand are the inputs neither flag takes (empty values, a value
	// another input has, numbers that aren't whole, anything but a string,
	// number or bool), to add to feanor.yaml by hand.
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
	s := Suggestions{Template: a.Template + "@" + a.Version, Replace: []string{}, Input: []string{}, ByHand: []string{}}
	keys := slices.Sorted(maps.Keys(a.Inputs))
	if i := slices.Index(keys, "name"); i > 0 {
		keys = append([]string{"name"}, slices.Delete(keys, i, i+1)...)
	}
	// Neither flag takes a value another input has (the checks couldn't
	// tell them apart), so such an input is added by hand.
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
			if v == float64(int64(v)) {
				n := strconv.FormatInt(int64(v), 10)
				if !values[n] {
					values[n] = true
					s.Replace = append(s.Replace, n+"="+k+":int")
					continue
				}
			}
		case bool:
			s.Input = append(s.Input, k+":bool="+strconv.FormatBool(v))
			continue
		}
		s.ByHand = append(s.ByHand, k)
	}
	return s, nil
}
