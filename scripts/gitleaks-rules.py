#!/usr/bin/env python3
"""Convert gitleaks' default rules (TOML) to the JSON that internal/templatise
embeds, so the feanor binary needs no TOML parser. Dev-only: run it with
`make secret-rules` to move to another gitleaks release.

Usage: gitleaks-rules.py VERSION GITLEAKS_TOML OUT_JSON
"""
import json
import sys
import tomllib


def allowlist(a):
    out = {
        "condition": a.get("condition", "OR").upper(),
        "regexTarget": a.get("regexTarget", "secret"),
        "paths": a.get("paths", []),
        "regexes": a.get("regexes", []),
        "stopwords": [w.lower() for w in a.get("stopwords", [])],
    }
    unknown = set(a) - {"description", "condition", "regexTarget", "paths", "regexes", "stopwords"}
    if unknown:
        sys.exit(f"allowlist uses {sorted(unknown)}, which templatise doesn't implement")
    return out


def main():
    version, src, dst = sys.argv[1:]
    with open(src, "rb") as f:
        cfg = tomllib.load(f)
    # A key this script doesn't know (a plural [[allowlists]], extend) would
    # otherwise be dropped silently, changing what the rules catch.
    unknown = set(cfg) - {"title", "minVersion", "allowlist", "rules"}
    if unknown:
        sys.exit(f"config uses {sorted(unknown)}, which templatise doesn't implement")
    rules = []
    for r in cfg["rules"]:
        unknown = set(r) - {"id", "description", "regex", "path", "entropy", "keywords", "secretGroup", "allowlists"}
        if unknown:
            sys.exit(f"rule {r['id']} uses {sorted(unknown)}, which templatise doesn't implement")
        rules.append({
            "id": r["id"],
            "description": r["description"],
            "regex": r.get("regex", ""),
            "path": r.get("path", ""),
            "entropy": r.get("entropy", 0),
            "keywords": [k.lower() for k in r.get("keywords", [])],
            "secretGroup": r.get("secretGroup", 0),
            "allowlists": [allowlist(a) for a in r.get("allowlists", [])],
        })
    out = {
        "source": f"https://github.com/gitleaks/gitleaks/blob/{version}/config/gitleaks.toml",
        "license": "MIT, see gitleaks.LICENSE",
        "version": version,
        "allowlist": allowlist(cfg.get("allowlist", {})),
        "rules": rules,
    }
    with open(dst, "w") as f:
        json.dump(out, f, indent=1, sort_keys=True, ensure_ascii=False)
        f.write("\n")


if __name__ == "__main__":
    main()
