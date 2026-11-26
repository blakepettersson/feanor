package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// releases is where Feanor's release binaries are published, with
// checksums.txt and its keyless signature (.github/workflows/release.yml).
const releases = "https://github.com/blakepettersson/feanor/releases/download"

// releaseSigner is the certificate subject of a release's signatures: the
// release workflow on a version tag.
const releaseSigner = `^https://github\.com/blakepettersson/feanor/\.github/workflows/release\.yml@refs/tags/v`

// releaseVersion matches the versions release builds carry; anything else
// (dev, a hash) has no published binaries.
var releaseVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)

// maxPromptArg bounds each argument the caller fills into the prompt.
const maxPromptArg = 1024

const templatiseDescription = "Turn an existing project (a directory, or a git repository to clone) into a Feanor template with the feanor CLI on the user's machine, check it reproduces the project, and publish it."

// templatiseIn are the templatise tool's arguments, the prompt's too.
type templatiseIn struct {
	Source string `json:"source,omitempty" jsonschema:"the project to start from: a directory on the user's machine, or a git URL to clone"`
	Name   string `json:"name,omitempty" jsonschema:"the template's name, as developers will ask for it (lowercase letters, digits and dashes)"`
}

type templatiseOut struct {
	// Instructions are the steps to follow, the templatise prompt's text.
	Instructions string `json:"instructions"`
}

// addTemplatise offers the templatise steps twice, from one text: as a
// prompt, which a user starts from their client, and as a read-only tool,
// since an agent can't fetch a prompt itself.
func addTemplatise(s *mcp.Server, version string) {
	s.AddPrompt(&mcp.Prompt{
		Name:        "templatise",
		Title:       "Make a template from a project",
		Description: templatiseDescription,
		Arguments: []*mcp.PromptArgument{
			{Name: "source", Description: "the project to start from: a directory on the user's machine, or a git URL to clone"},
			{Name: "name", Description: "the template's name, as developers will ask for it (lowercase letters, digits and dashes)"},
		},
	}, func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		args := req.Params.Arguments
		for k := range args {
			if k != "source" && k != "name" {
				return nil, errors.New("templatise takes only the arguments source and name")
			}
		}
		in := templatiseIn{Source: args["source"], Name: args["name"]}
		if err := checkTemplatiseArgs(in); err != nil {
			return nil, err
		}
		return &mcp.GetPromptResult{
			Description: templatiseDescription,
			Messages: []*mcp.PromptMessage{{
				Role:    "user",
				Content: &mcp.TextContent{Text: templatisePrompt(version, in.Source, in.Name)},
			}},
		}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "templatise_instructions",
		Title:       "How to make a template from a project",
		Description: "Get the steps for turning an existing project into a Feanor template with the feanor CLI on the user's machine, then follow them with the user. Call it when the user wants a template made from a project of theirs. The same text as the templatise prompt.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, in templatiseIn) (*mcp.CallToolResult, templatiseOut, error) {
		if err := checkTemplatiseArgs(in); err != nil {
			return nil, templatiseOut{}, err
		}
		return nil, templatiseOut{Instructions: templatisePrompt(version, in.Source, in.Name)}, nil
	})
}

// checkTemplatiseArgs bounds the arguments spliced into the instructions:
// a line break (a control character, or U+2028/U+2029) would let one add
// steps of its own.
func checkTemplatiseArgs(in templatiseIn) error {
	for k, v := range map[string]string{"source": in.Source, "name": in.Name} {
		if len(v) > maxPromptArg {
			return fmt.Errorf("argument %s is %d bytes; at most %d", k, len(v), maxPromptArg)
		}
		if strings.ContainsFunc(v, func(r rune) bool { return unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp) }) {
			return fmt.Errorf("argument %s has a line break or control character; give a single-line value", k)
		}
	}
	return nil
}

// templatisePrompt is the templatise prompt's text. It only instructs: the
// agent runs every step with the feanor CLI on the user's machine, which
// this server can't see, and asks before installing or publishing anything.
func templatisePrompt(version, source, name string) string {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }

	p("Help me turn an existing project into a Feanor template")
	if source != "" {
		p(", starting from %s", source)
	}
	if name != "" {
		p(", named %s", name)
	}
	p(".\n\n")
	p("Do every step with the `feanor` CLI on my machine (this Feanor server can't see it). Ask me before installing anything, before using `--allow-file`, and before pushing. Never print a secret's value.\n\n")

	p("## 1. The feanor CLI\n\nRun `feanor version`. ")
	if releaseVersion.MatchString(version) {
		p("This server is %[1]s; if the CLI is missing or another version, offer to install %[1]s, and only with my approval:\n\n", version)
		p("- Pick the file for this machine: `feanor_%[1]s_<os>_<arch>`, with os `linux` (arch `amd64` or `arm64`), `darwin` (arm64) or `windows` (amd64, with `.exe`). There is no binary for an Intel Mac or Windows on Arm: there, build it with `go install -ldflags \"-X main.version=%[1]s\" github.com/blakepettersson/feanor/cmd/feanor@%[1]s`, which stamps the version as a release does, and skip the download and checks below.\n", version)
		p("- Download it, `checksums.txt` and `checksums.txt.sigstore.json` from %s/%s/.\n", releases, version)
		p("- Verify the checksums with `cosign verify-blob checksums.txt --bundle checksums.txt.sigstore.json --certificate-identity-regexp '%s' --certificate-oidc-issuer https://token.actions.githubusercontent.com`. If `cosign` isn't installed, tell me the signature can't be checked and ask whether to go on without it.\n", releaseSigner)
		p("- Check the binary against its line in `checksums.txt` (`grep -F FILE checksums.txt | shasum -a 256 -c`, or `| sha256sum -c`, or compare with `Get-FileHash`; checking the whole file fails on the binaries you didn't download), make it executable outside Windows, and ask me where on my PATH to put it.\n\n")
	} else {
		if version == "" {
			version = "dev"
		}
		p("This server is a development build (%q), with no release binaries: if the CLI is missing, ask me to build it from the Feanor repository (`make build`, or `go install ./cmd/feanor`).\n\n", version)
	}
	p("If I'd rather not install it, stop and point me to docs/templates.md in the Feanor repository.\n\n")

	p("## 2. The source\n\nUse the directory I named, or `git clone --depth 1` the repository I named into a temporary directory. In a git repository, init reads tracked files only, so mention uncommitted changes and untracked files that should be in the template.\n\n")

	p("## 3. The inputs\n\nRead the project and propose with me which values become inputs: its repository and service name (the input `name`, required), the owning team (`owner`), and other per-project values such as a module path, port or description. An input with no value in the project to replace (an `owner` only the catalog uses, a feature flag) takes `--input NAME=VALUE` (`NAME:bool=true` for a flag). Check `list_templates` on this server, so the template's name doesn't clash with an existing one.\n\n")

	p("## 4. init\n\nRun `feanor templates init SRC OUT --name NAME --replace VALUE=INPUT ... --json`, with OUT a new directory for this template outside SRC (for example `<my templates directory>/NAME`; init refuses an existing directory it didn't make). `:int` declares a number (`--replace 8081=port:int`). Snake, camel and upper-case spellings of each value are replaced too, in paths as well: check the report's `renamed` list. `--exclude GLOB` leaves out files that shouldn't be in every project (tutorial scripts, screenshots; a pattern matching a directory leaves out what's under it). If the project was made by Feanor, `init` without `--replace` suggests flags from its answers.\n\n")
	p("If init refuses likely secrets, show me where (file, line, rule) and ask: they should leave the project (`--exclude PATH`, or untracking it), or, only if I say the file belongs in every project, pass `--allow-file PATH`.\n\n")

	p("## 5. The checks\n\nRead the report. `round_trip` must be ok. For each leak in `leak_check`: a spelling of an input, use `--spelling VALUE=INPUT:FORM` with the form the leak names; a value that belongs where it is, `--keep VALUE:PATH` (it is still replaced elsewhere); text that isn't about the input but contains its value (an org inside a CRD group such as `kargo.akuity.io`), `--literal TEXT`, which stops it being replaced there too; a value that should be an input, another `--replace`. Check the `replacements` too: a value replaced inside unrelated text needs a `--literal`, though no leak shows it. Rerun init, with every earlier flag plus the new ones (init doesn't read them back from OUT.init.json), until both checks pass; a rerun replaces OUT, so make hand edits after the last one.\n\n")

	p("## 6. The manifest\n\nIn OUT/feanor.yaml, write each input's description for the developer who will fill it in, replacing the TODOs; add patterns and conditions where they help. After each edit, run `feanor templates render OUT --compare SRC` (OUT.init.json keeps the values) and `feanor templates validate OUT`.\n\n")

	p("## 7. A sample\n\nRun `feanor templates render OUT --set name=example ...` with new values and show me the file list and the key files.\n\n")

	p("## 8. Publish, if I want to\n\nAsk for the registry reference (for example `ghcr.io/<org>/feanor-templates/<name>`) and where my deployment repository keeps the packages file my servers read (`feanor serve --packages`), then check I'm logged in to the registry (`docker login`) and, with my approval, run `feanor templates push OUT REF --packages PATH/packages.yaml`, which adds or updates this template's entry. GHCR may refuse push's lookup of a repository that doesn't exist yet. Only when the repository is confirmed not to exist (not among my packages on GitHub), ask me before rerunning with `--force`: it skips the check that keeps a released version from being replaced, which a new repository doesn't need. If it exists, the refusal is an access problem to fix, never a reason for `--force`. If my servers verify signatures, sign the pinned reference push prints (`cosign sign`, usually from CI). A new GHCR package is private: remind me to make it public or give my servers pull credentials. Then I commit the packages file; don't deploy it yourself.\n")
	return b.String()
}
