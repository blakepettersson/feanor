package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/blakepettersson/feanor/internal/catalog"
	"github.com/blakepettersson/feanor/internal/templates"
)

// Files is what a connector read from one repository's files: the claims
// of the file sources, each listed in Sources even when the file is absent,
// so an earlier claim from a deleted file goes.
type Files struct {
	Sources  []string
	Claims   []catalog.Claim
	Problems []string
}

// fileSources are the sources a repository's files make claims for.
var fileSources = []string{catalog.FromGitHubAnswers, catalog.FromGitHubCodeowners}

// codeownersPaths are where GitHub looks for CODEOWNERS, in its order: the
// first one present is the one it uses.
var codeownersPaths = []string{".github/CODEOWNERS", "CODEOWNERS", "docs/CODEOWNERS"}

// maxAnswers bounds .feanor/answers.json, as templatise does when reading
// one: a generated project's answers are a few KiB.
const maxAnswers = 1 << 20

// blob is a file as GraphQL returns it; Text is null for a binary file,
// and cut short (IsTruncated) or null for a large one.
type blob struct {
	Typename    string  `json:"__typename"`
	Text        *string `json:"text"`
	ByteSize    int     `json:"byteSize"`
	IsBinary    bool    `json:"isBinary"`
	IsTruncated bool    `json:"isTruncated"`
}

// isBlob reports whether b is a file: a path naming a directory or a
// submodule is another kind of object, which counts as no file there.
func (b *blob) isBlob() bool { return b != nil && b.Typename == "Blob" }

// readable is b's text, or why it can't be used.
func (b *blob) readable(path string, limit int) (string, error) {
	switch {
	case b.IsBinary:
		return "", fmt.Errorf("%s isn't text", path)
	case b.IsTruncated || b.ByteSize > limit:
		return "", fmt.Errorf("%s is %d bytes; the limit is %d", path, b.ByteSize, limit)
	case b.Text == nil:
		return "", fmt.Errorf("%s isn't text", path)
	}
	return *b.Text, nil
}

// repoFiles is one repository's files, as filesQuery returns them.
type repoFiles struct {
	Answers *blob `json:"answers"`
	Co0     *blob `json:"co0"`
	Co1     *blob `json:"co1"`
	Co2     *blob `json:"co2"`
}

// fileClaims turns a repository's files into claims: answers.json's
// template, and CODEOWNERS' owner and rules. An unusable file is described
// in Problems and makes no claims, as if absent.
func fileClaims(org string, f repoFiles) Files {
	out := Files{Sources: fileSources}
	add := func(source, attr string, v any) {
		c, err := catalog.NewClaim(source, attr, v)
		if err != nil {
			out.Problems = append(out.Problems, err.Error())
			return
		}
		out.Claims = append(out.Claims, c)
	}
	if f.Answers.isBlob() {
		if t, err := answersClaim(f.Answers); err != nil {
			out.Problems = append(out.Problems, err.Error())
		} else {
			add(catalog.FromGitHubAnswers, catalog.AttrTemplate, t)
		}
	}
	for i, b := range []*blob{f.Co0, f.Co1, f.Co2} {
		if !b.isBlob() {
			continue
		}
		rules, problems, err := codeownersRules(org, codeownersPaths[i], b)
		out.Problems = append(out.Problems, problems...)
		if err != nil {
			out.Problems = append(out.Problems, err.Error())
			break
		}
		if len(rules) > 0 {
			add(catalog.FromGitHubCodeowners, catalog.AttrOwnersByPath, rules)
		}
		if owner := catalog.CatchAllOwner(rules); owner != "" {
			add(catalog.FromGitHubCodeowners, catalog.AttrOwner, owner)
		}
		break // GitHub uses the first CODEOWNERS it finds
	}
	return out
}

func answersClaim(b *blob) (catalog.TemplateClaim, error) {
	text, err := b.readable(templates.AnswersPath, maxAnswers)
	if err != nil {
		return catalog.TemplateClaim{}, err
	}
	var a templates.Answers
	if err := json.Unmarshal([]byte(text), &a); err != nil {
		return catalog.TemplateClaim{}, fmt.Errorf("%s isn't valid JSON: %w", templates.AnswersPath, err)
	}
	if a.Template == "" {
		return catalog.TemplateClaim{}, fmt.Errorf("%s names no template", templates.AnswersPath)
	}
	return catalog.TemplateClaim{Name: a.Template, Version: a.Version, Digest: a.Digest, Inputs: a.Inputs}, nil
}

// codeownersRules parses the CODEOWNERS at path; problems are the lines
// left out, as GitHub leaves them out too.
func codeownersRules(org, path string, b *blob) (rules []catalog.CodeownersRule, problems []string, err error) {
	text, err := b.readable(path, catalog.MaxCodeownersBytes)
	if err != nil {
		return nil, nil, err
	}
	rules, skipped, err := catalog.ParseCodeowners([]byte(text))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, p := range skipped {
		problems = append(problems, path+": "+p)
	}
	for i := range rules {
		for j, o := range rules[i].Owners {
			rules[i].Owners[j] = ownerName(org, o)
		}
	}
	return rules, problems, nil
}

// ownerName is a CODEOWNERS owner as the catalog names owners: a team of
// the org being scanned is its bare name ("@acme/payments" in acme is
// "payments"; GitHub's team slugs are lower case, and it matches them
// regardless of case), as Feanor's owner input names it, so the two compare; any
// other owner (a user, another org's team, an email) stays as written.
func ownerName(org, owner string) string {
	if team, ok := strings.CutPrefix(owner, "@"); ok {
		if o, name, ok := strings.Cut(team, "/"); ok && strings.EqualFold(o, org) && name != "" {
			return strings.ToLower(name)
		}
	}
	return owner
}

// filesBatch is how many repositories one files query reads. Each costs a
// little of the query's node budget; 20 keeps a query well under it.
const filesBatch = 20

// FilesRead is what ReadFiles read: Files by external ID, and what the
// reads cost (GraphQL points for GitHub). A response over the size limit
// reports no cost, so Cost leaves out the few such requests a split makes.
type FilesRead struct {
	Files map[string]Files
	Cost  int
}

// ReadFiles reads the files of repos (observations from List, which carry
// each repository's name and head) at their head commit, by external ID. A
// repository missing from the result couldn't be read: its head isn't
// recorded, so the next scan tries again. A repository GitHub reports an
// error for is left out alone, a failed batch doesn't stop the ones after
// it, and one whose files alone overflow a response reads as unusable
// (readBatch).
func (g GitHub) ReadFiles(ctx context.Context, org string, repos []catalog.Observation) (FilesRead, error) {
	out := FilesRead{Files: map[string]Files{}}
	var errs []error
	for start := 0; start < len(repos); start += filesBatch {
		batch := repos[start:min(start+filesBatch, len(repos))]
		if err := g.readBatch(ctx, org, batch, &out, &errs); err != nil {
			return out, err
		}
	}
	return out, errors.Join(errs...)
}

// readBatch reads one batch's files into out, adding what failed to errs;
// it returns an error only when ctx is done. A response over maxResponse is
// split in halves until the repository it comes from is alone: that one's
// files are all unusable, and the rest are read. Its writers chose the
// sizes, and could as well delete the files, so losing all its file claims
// costs no one else.
func (g GitHub) readBatch(ctx context.Context, org string, batch []catalog.Observation, out *FilesRead, errs *[]error) error {
	query, vars, ids := filesQuery(org, batch)
	if len(ids) == 0 {
		return nil
	}
	var data map[string]json.RawMessage
	fieldErrs, err := g.graphqlPartial(ctx, query, vars, &data, true)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, errTooLarge) && len(ids) > 1:
		mid := len(batch) / 2
		if err := g.readBatch(ctx, org, batch[:mid], out, errs); err != nil {
			return err
		}
		return g.readBatch(ctx, org, batch[mid:], out, errs)
	case errors.Is(err, errTooLarge):
		for _, id := range ids {
			out.Files[id] = Files{Sources: fileSources, Problems: []string{fmt.Sprintf("its files are over %d bytes together", maxResponse)}}
		}
		return nil
	case err != nil:
		*errs = append(*errs, err)
		return nil
	}
	read, failed := batchFiles(org, ids, data, fieldErrs)
	maps.Copy(out.Files, read.Files)
	out.Cost += read.Cost
	*errs = append(*errs, failed...)
	return nil
}

// batchFiles is what a files response (data, with the field errors GitHub
// returned beside it) says, for the repositories ids maps its aliases to:
// each readable repository's files by external ID and the query's cost,
// and what failed. A repository with an error anywhere in its files (one the
// token can't read, or one gone since listing) is left out whole: a field
// that failed reads as null, which would otherwise mean the file is absent
// and drop its claims.
func batchFiles(org string, ids map[string]string, data map[string]json.RawMessage, fieldErrs []gqlError) (read FilesRead, errs []error) {
	read.Files = map[string]Files{}
	failed := map[string]bool{}
	others := 0
	for _, e := range fieldErrs {
		alias, _ := e.Path[0].(string)
		switch id, ok := ids[alias]; {
		case failed[alias]: // its first error is reported already
		case ok:
			errs = append(errs, fmt.Errorf("repository %s: %s", id, e.message()))
			failed[alias] = true
		default:
			// Not a repository's field (rateLimit): say so, rather than
			// read its null as nothing. Each repository is reported once
			// above, so only these could grow with the server's response.
			if others < maxGQLErrors {
				errs = append(errs, fmt.Errorf("github graphql: %s: %s", e.path(), e.message()))
			}
			others++
		}
	}
	if n := others - maxGQLErrors; n > 0 {
		errs = append(errs, fmt.Errorf("github graphql: and %d more errors", n))
	}
	var rl rateLimit
	if err := json.Unmarshal(data["rateLimit"], &rl); err == nil {
		read.Cost = rl.Cost
	}
	// Sorted, so errors come out in the same order every time.
	for _, alias := range slices.Sorted(maps.Keys(ids)) {
		id := ids[alias]
		if failed[alias] {
			continue
		}
		var f *repoFiles
		if err := json.Unmarshal(data[alias], &f); err != nil {
			errs = append(errs, fmt.Errorf("repository %s: %w", id, err))
			continue
		}
		if f != nil {
			read.Files[id] = fileClaims(org, *f)
		}
	}
	return read, errs
}

// filesQuery reads each repository's files at its head commit, one aliased
// repository field per repository; every value is a variable, never
// spliced into the query. ids maps each alias to its external ID.
func filesQuery(org string, repos []catalog.Observation) (query string, vars map[string]any, ids map[string]string) {
	vars = map[string]any{"org": org}
	ids = map[string]string{}
	var params, fields strings.Builder
	params.WriteString("$org: String!")
	for i, o := range repos {
		name, head := catalog.ObservedName(o), observedHead(o)
		if name == "" || head == "" {
			continue
		}
		alias := fmt.Sprintf("r%d", i)
		ids[alias] = o.ExternalID
		vars[alias+"n"] = name
		vars[alias+"a"] = head + ":" + templates.AnswersPath
		fmt.Fprintf(&params, ", $%sn: String!, $%sa: String!", alias, alias)
		fmt.Fprintf(&fields, "  %s: repository(owner: $org, name: $%sn) {\n    answers: object(expression: $%sa) { ...blob }\n", alias, alias, alias)
		for j, p := range codeownersPaths {
			v := fmt.Sprintf("%sc%d", alias, j)
			vars[v] = head + ":" + p
			fmt.Fprintf(&params, ", $%s: String!", v)
			fmt.Fprintf(&fields, "    co%d: object(expression: $%s) { ...blob }\n", j, v)
		}
		fields.WriteString("  }\n")
	}
	query = "query(" + params.String() + ") {\n" + fields.String() + "  rateLimit { cost }\n}\n" +
		"fragment blob on GitObject { __typename ... on Blob { text byteSize isBinary isTruncated } }"
	return query, vars, ids
}

// observedHead is the head commit o claims, or "".
func observedHead(o catalog.Observation) string {
	for _, c := range o.Claims {
		if c.Attribute == catalog.AttrHead {
			var s string
			_ = json.Unmarshal(c.Value, &s)
			return s
		}
	}
	return ""
}
