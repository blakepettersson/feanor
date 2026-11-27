package main

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/blakepettersson/feanor/internal/delivery"
	"github.com/blakepettersson/feanor/internal/gitprovider"
	"github.com/blakepettersson/feanor/internal/safehttp"
)

// providerNameRe is the form of a provider name, which callers pass to
// preview_project.
var providerNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// providerSpec is one --provider value: [name=]kind[,key=value...].
type providerSpec struct {
	name, kind string
	// github only; empty means --github-org, --github-api and GITHUB_TOKEN.
	org, api, tokenEnv string
}

// parseProviderSpec reads "local", "github,org=acme" or
// "work=github,org=acme-internal,token-env=WORK_GITHUB_TOKEN". A bare kind
// is also the provider's name. Tokens are never flag values, only the names
// of the variables holding them, so they stay out of process listings.
func parseProviderSpec(s string) (providerSpec, error) {
	head, rest, _ := strings.Cut(s, ",")
	var p providerSpec
	if name, kind, ok := strings.Cut(head, "="); ok {
		p.name, p.kind = name, kind
	} else {
		p.name, p.kind = head, head
	}
	if !providerNameRe.MatchString(p.name) {
		return p, fmt.Errorf("--provider %q: the name %q must be lowercase letters, digits and dashes", s, p.name)
	}
	allowed := map[string][]string{"local": nil, "github": {"org", "api", "token-env"}, "client": nil}
	keys, ok := allowed[p.kind]
	if !ok {
		return p, fmt.Errorf("--provider %q: unknown kind %q, want local, github or client", s, p.kind)
	}
	if rest == "" {
		return p, nil
	}
	for kv := range strings.SplitSeq(rest, ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !slices.Contains(keys, k) || v == "" {
			if len(keys) == 0 {
				from := "its directories come from --out and --local-root"
				if p.kind == "client" {
					from = "it is set up with --public-url, --delivery-ttl, --max-deliveries and --draft-ttl"
				}
				return p, fmt.Errorf("--provider %q: a %s provider takes no settings (%s)", s, p.kind, from)
			}
			return p, fmt.Errorf("--provider %q: %q isn't a setting; a %s provider takes %s, as key=value", s, kv, p.kind, strings.Join(keys, ", "))
		}
		switch k {
		case "org":
			p.org = v
		case "api":
			p.api = v
		case "token-env":
			p.tokenEnv = v
		}
	}
	return p, nil
}

// providerSpecs parses every --provider, defaulting the github settings to
// the single-provider flags so that `--provider github --github-org acme`
// keeps working.
func (o *serveOptions) providerSpecs() ([]providerSpec, error) {
	var specs []providerSpec
	var errs []error
	seen := map[string]bool{}
	for _, s := range o.providers {
		p, err := parseProviderSpec(s)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if seen[p.name] {
			errs = append(errs, fmt.Errorf("--provider %q: the name %q is used twice; name one with name=kind", s, p.name))
			continue
		}
		seen[p.name] = true
		if p.kind == "github" {
			p.org = cmp.Or(p.org, o.githubOrg)
			p.api = cmp.Or(p.api, o.githubAPI)
			p.tokenEnv = cmp.Or(p.tokenEnv, "GITHUB_TOKEN")
			if os.Getenv(p.tokenEnv) == "" {
				errs = append(errs, fmt.Errorf("provider %s needs %s set to a token that can create repositories", p.name, p.tokenEnv))
			}
			// The token goes in every request, so never over plain HTTP to a remote host.
			if !secureAPI(p.api) {
				errs = append(errs, fmt.Errorf("provider %s: API URL %q (its api setting, or --github-api) must be https (http only for localhost)", p.name, p.api))
			}
		}
		specs = append(specs, p)
	}
	if len(specs) == 0 && len(errs) == 0 {
		errs = append(errs, errors.New("at least one --provider is needed"))
	}
	return specs, errors.Join(errs...)
}

// hasKind is whether any provider is of kind.
func hasKind(specs []providerSpec, kind string) bool {
	return slices.ContainsFunc(specs, func(p providerSpec) bool { return p.kind == kind })
}

// buildProviders makes the providers; the first is the default. Client
// providers record their download links in deliveries.
func (o *serveOptions) buildProviders(specs []providerSpec, deliveries delivery.Store) (map[string]gitprovider.Provider, string) {
	out := map[string]gitprovider.Provider{}
	for _, p := range specs {
		switch p.kind {
		case "client":
			out[p.name] = delivery.Client{Store: deliveries, PublicURL: o.publicURL, TTL: o.deliveryTTL, MaxUnexpired: o.maxDeliveries}
		case "github":
			out[p.name] = gitprovider.GitHub{BaseURL: p.api, Token: os.Getenv(p.tokenEnv), Org: p.org}
		case "local":
			out[p.name] = gitprovider.Local{Root: o.outDir, Roots: o.localRoots}
		}
	}
	return out, specs[0].name
}

// secureAPI reports whether a token may be sent to api: https, or plain
// http only to this machine.
func secureAPI(api string) bool {
	u, err := url.Parse(api)
	return err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http" && safehttp.IsLoopback(u.Hostname()))
}
