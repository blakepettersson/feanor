# Design summary

Full design doc: https://claude.ai/artifact/2CEsNUgWmCnB56NQzjuHbh (written before the build; where it and this summary or AGENTS.md disagree, the later ones reflect what was built). Later designs: [Template packages in the database](https://claude.ai/artifact/JBJoVRcirGyY3WJvD5Wt5t) and the [discovery spec](https://claude.ai/artifact/7nQmSPbk3Jzi41KBmEeUhC).

## Thesis

Existing IDPs (Backstage, Port, Cortex, OpsLevel) are portals built for humans with MCP bolted on. Feanor inverts that: the MCP server is the product, and any UI is a thin client of the same tools.

## v1 scope

v1 does two jobs: create a project from a standard template (preview, confirm, create, register), and list the projects in the organisation (those Feanor created, plus existing repositories found by discovery).

| Next | Later |
| --- | --- |
| Drift and upgrades (`propose_upgrade`) | Operational actions (restart, scale, provision databases) |
| MCP Apps UI and the tasks extension | Approvals and a policy engine (lean: Cedar + CEL) |
| Auth: an OAuth-backed principal | Scorecards and campaigns; incidents, on-call, cloud resources |

Distribution: open source, installed by each organisation on its own cluster (plain manifests in `deploy/k8s` today; a Helm chart later). Feanor never calls the Kubernetes API: configuration is files. Primary user: the developer starting a project.

## Principles

1. MCP is the product API.
2. Derive, don't declare: facts come from systems of record, each with provenance.
3. Intent-level tools, not CRUD.
4. Preview before create: a preview is stored, so any replica can create it within the hour.
5. Package everything reusable as signed OCI artifacts. Postgres holds what the system observes or records, plus the list of template packages to serve (the packages themselves stay in OCI). A server keeps only their manifests and digests in memory, and reads their files from its disk cache for each preview and create, checked against their digests.
6. Templates are versioned products: every project records the template version it came from.
7. Degrade gracefully: every rich UI also returns useful text and structured content.
8. Text from templates and repositories is data, not instructions: it reaches agents cleaned of invisible characters, bounded and labelled as written by others, and creating a project asks the user directly (MCP elicitation) when their client can, so an agent steered by that text can't confirm for them.

## Build plan

The order and status live in AGENTS.md ("Next steps"):

1. OCI template source and the package list in Postgres: done (on-request serving of recorded digests and lazy non-default versions are next).
2. GitHub polish: branch protection, team permissions, a GitHub App token.
3. Discovery: claims, their resolution and the GitHub connector: done. A curator agent comes later.
4. Drift and upgrades.
5. MCP Apps UI and the tasks extension.
6. Auth, before anything is exposed beyond a trusted network.
