package templates

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"sort"
	"strings"
	"text/template"
)

// File is one rendered project file.
type File struct {
	Path       string `json:"path"`
	Content    []byte `json:"-"`
	Executable bool   `json:"executable,omitempty"`
}

// RepoSpec is the rendered repository settings.
type RepoSpec struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Private     bool     `json:"private"`
	Topics      []string `json:"topics,omitempty"`
}

// Rendered is the full output of rendering a template.
type Rendered struct {
	Template string         `json:"template"`
	Version  string         `json:"version"`
	Digest   string         `json:"digest"`
	Inputs   map[string]any `json:"inputs"`
	Repo     RepoSpec       `json:"repo"`
	Files    []File         `json:"files"`
}

// Answers is the content of AnswersPath in every generated project.
type Answers struct {
	Template string         `json:"template"`
	Version  string         `json:"version"`
	Digest   string         `json:"digest"`
	Inputs   map[string]any `json:"inputs"`
}

// Render resolves inputs and renders the template. funcs is usually
// sprig.HermeticTxtFuncMap(); it may be nil.
func Render(t *Template, inputs map[string]any, funcs template.FuncMap) (*Rendered, error) {
	m := t.Manifest
	resolved, err := m.ResolveInputs(inputs)
	if err != nil {
		return nil, err
	}
	data := make(map[string]any, len(resolved)+1)
	maps.Copy(data, resolved)
	data["_template"] = map[string]any{"name": m.Name, "version": m.Version, "digest": t.Digest}

	r := &renderer{funcs: funcs, data: data}
	out := &Rendered{Template: m.Name, Version: m.Version, Digest: t.Digest, Inputs: resolved}

	out.Repo.Name = r.str("repo.name", m.Repo.Name)
	out.Repo.Description = r.str("repo.description", m.Repo.Description)
	out.Repo.Private = m.Repo.Private == nil || *m.Repo.Private
	for i, topic := range m.Repo.Topics {
		if s := r.str(fmt.Sprintf("repo.topics[%d]", i), topic); s != "" {
			out.Repo.Topics = append(out.Repo.Topics, s)
		}
	}
	out.Repo.Name = strings.TrimSpace(out.Repo.Name)

	seen := map[string]bool{}
	walkErr := fs.WalkDir(t.FS, FilesDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel := strings.TrimPrefix(p, FilesDir+"/")
		if expr, ok := m.Conditions[rel]; ok {
			switch v := strings.TrimSpace(r.str("condition "+rel, expr)); v {
			case "true":
			case "false", "":
				return nil
			default:
				r.fail(fmt.Errorf("condition %s: want true or false, got %q", rel, v))
				return nil
			}
		}
		content, err := fs.ReadFile(t.FS, p)
		if err != nil {
			return err
		}
		outPath := rel
		if before, ok := strings.CutSuffix(rel, TemplateSuffix); ok {
			outPath = before
			content = []byte(r.str(rel, string(content)))
		}
		if strings.Contains(outPath, "{{") {
			outPath = r.str("path "+rel, outPath)
		}
		if outPath == "" {
			return nil // a path that renders empty is skipped
		}
		clean := path.Clean(outPath)
		if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
			r.fail(fmt.Errorf("%s: path %q escapes the project", rel, outPath))
			return nil
		}
		// Writing into .git would plant hooks or config in the new repo.
		if slices.Contains(strings.Split(clean, "/"), ".git") {
			r.fail(fmt.Errorf("%s: path %q is inside .git", rel, clean))
			return nil
		}
		if clean == AnswersPath {
			r.fail(fmt.Errorf("%s: %s is reserved", rel, AnswersPath))
			return nil
		}
		if seen[clean] {
			r.fail(fmt.Errorf("%s: duplicate output path %q", rel, clean))
			return nil
		}
		seen[clean] = true
		exec := false
		if fi, err := fs.Stat(t.FS, p); err == nil && fi.Mode().Perm()&0o111 != 0 {
			exec = true
		}
		out.Files = append(out.Files, File{Path: clean, Content: content, Executable: exec})
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	if r.err != nil {
		return nil, r.err
	}

	answers, err := json.MarshalIndent(Answers{Template: m.Name, Version: m.Version, Digest: t.Digest, Inputs: resolved}, "", "  ")
	if err != nil {
		return nil, err
	}
	out.Files = append(out.Files, File{Path: AnswersPath, Content: append(answers, '\n')})
	sort.Slice(out.Files, func(i, j int) bool { return out.Files[i].Path < out.Files[j].Path })
	return out, nil
}

// renderer keeps the first error so callers can render many strings and
// check once.
type renderer struct {
	funcs template.FuncMap
	data  map[string]any
	err   error
}

func (r *renderer) fail(err error) {
	if r.err == nil {
		r.err = err
	}
}

func (r *renderer) str(name, text string) string {
	if r.err != nil || !strings.Contains(text, "{{") {
		return text
	}
	tpl := template.New(name).Option("missingkey=error")
	if r.funcs != nil {
		tpl = tpl.Funcs(r.funcs)
	}
	tpl, err := tpl.Parse(text)
	if err != nil {
		r.fail(fmt.Errorf("parse %s: %w", name, err))
		return ""
	}
	var buf bytes.Buffer
	if err := tpl.Execute(&buf, r.data); err != nil {
		r.fail(fmt.Errorf("render %s: %w", name, err))
		return ""
	}
	return buf.String()
}
